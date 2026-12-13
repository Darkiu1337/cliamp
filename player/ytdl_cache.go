package player

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bjarneo/cliamp/applog"
)

const (
	ytdlMediaCacheLimit    = 64
	ytdlDiskCacheMaxFiles  = 16
	ytdlDiskCacheMaxBytes  = 120 * 1024 * 1024 // 120 MiB
	ytdlDiskCacheMaxTrack  = 30 * 1024 * 1024  // 30 MiB per track
	ytdlDiskCacheMaxLength = 20 * time.Minute
	ytdlDownloadTimeout    = 90 * time.Second
	ytdlRangeChunkBytes    = 1024 * 1024 // 1 MiB Range chunks avoid YouTube single-GET throttling
)

type resolveCall struct {
	done  chan struct{}
	media *ytdlMedia
	err   error
}

// ytdlCache maintains a two-tier cache for finite YouTube / YouTube Music tracks:
//  1. An in-memory LRU of resolved direct media URLs (*ytdlMedia) with singleflight
//     deduplication, eliminating repeated yt-dlp startups.
//  2. A bounded on-disk LRU of downloaded audio files so Next / Previous / Replay
//     transitions and seeks start in tens of milliseconds with zero network wait.
type ytdlCache struct {
	mu           sync.Mutex
	dir          string
	maxFiles     int
	maxBytes     int64
	media        map[string]*ytdlMedia
	mediaOrder   []string
	inFlight     map[string]*resolveCall
	downloading  map[string]bool
	resolveFn    func(context.Context, string) (*ytdlMedia, error)
	httpClient   *http.Client
	warmCancel   context.CancelFunc
	warmGen      uint64
	closed       bool
	bgWG         sync.WaitGroup
	bgCtx        context.Context
	bgCancel     context.CancelFunc
}

func defaultYTDLCacheDir() string {
	if base, err := os.UserCacheDir(); err == nil && base != "" {
		return filepath.Join(base, "cliamp", "audio")
	}
	return filepath.Join(os.TempDir(), "cliamp-audio-cache")
}

func newYTDLCache(dir string) *ytdlCache {
	if dir == "" {
		dir = defaultYTDLCacheDir()
	}
	_ = os.MkdirAll(dir, 0o700)
	cleanupStaleTempFiles(dir)
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &ytdlCache{
		dir:         dir,
		maxFiles:    ytdlDiskCacheMaxFiles,
		maxBytes:    ytdlDiskCacheMaxBytes,
		media:       make(map[string]*ytdlMedia),
		inFlight:    make(map[string]*resolveCall),
		downloading: make(map[string]bool),
		resolveFn:   resolveYTDLMedia,
		httpClient: &http.Client{
			Timeout: ytdlDownloadTimeout,
			Transport: &http.Transport{
				DialContext: (&net.Dialer{
					Timeout:       10 * time.Second,
					KeepAlive:     30 * time.Second,
					FallbackDelay: 50 * time.Millisecond,
				}).DialContext,
				MaxIdleConns:        8,
				IdleConnTimeout:     60 * time.Second,
				TLSHandshakeTimeout: 10 * time.Second,
			},
		},
		bgCtx:    bgCtx,
		bgCancel: bgCancel,
	}
}

func cleanupStaleTempFiles(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") || strings.Contains(entry.Name(), ".tmp.") {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

func (c *ytdlCache) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	if c.warmCancel != nil {
		c.warmCancel()
		c.warmCancel = nil
	}
	cancel := c.bgCancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.bgWG.Wait()
}

func cacheKeyForURL(pageURL string) string {
	sum := sha256.Sum256([]byte(pageURL))
	return hex.EncodeToString(sum[:12])
}

func (c *ytdlCache) filePathFor(pageURL string) string {
	return filepath.Join(c.dir, cacheKeyForURL(pageURL)+".audio")
}

// lookupFile returns the cached local audio file path for pageURL if present
// and non-empty, refreshing its modification time for LRU eviction.
func (c *ytdlCache) lookupFile(pageURL string) (string, bool) {
	if c == nil || c.dir == "" || pageURL == "" {
		return "", false
	}
	p := c.filePathFor(pageURL)
	info, err := os.Stat(p)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return "", false
	}
	now := time.Now()
	_ = os.Chtimes(p, now, now)
	return p, true
}

func (c *ytdlCache) removeFile(pageURL string) {
	if c == nil || c.dir == "" || pageURL == "" {
		return
	}
	_ = os.Remove(c.filePathFor(pageURL))
}

func (c *ytdlCache) getMedia(pageURL string) *ytdlMedia {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.media[pageURL]
	if !ok {
		return nil
	}
	if !m.usable(time.Now()) {
		delete(c.media, pageURL)
		return nil
	}
	c.touchMediaOrderLocked(pageURL)
	return m
}

func (c *ytdlCache) putMedia(pageURL string, m *ytdlMedia) {
	if m == nil || !m.usable(time.Now()) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.media[pageURL] = m
	c.touchMediaOrderLocked(pageURL)
	for len(c.mediaOrder) > ytdlMediaCacheLimit {
		evict := c.mediaOrder[0]
		c.mediaOrder = c.mediaOrder[1:]
		delete(c.media, evict)
	}
}

func (c *ytdlCache) invalidateMedia(pageURL string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.media, pageURL)
}

func (c *ytdlCache) touchMediaOrderLocked(key string) {
	for i, existing := range c.mediaOrder {
		if existing == key {
			c.mediaOrder = append(c.mediaOrder[:i], c.mediaOrder[i+1:]...)
			break
		}
	}
	c.mediaOrder = append(c.mediaOrder, key)
}

// resolve returns a usable *ytdlMedia for pageURL from the in-memory LRU cache,
// deduplicating concurrent resolves with singleflight.
func (c *ytdlCache) resolve(ctx context.Context, pageURL string) (*ytdlMedia, error) {
	if m := c.getMedia(pageURL); m != nil {
		return m, nil
	}

	c.mu.Lock()
	if call, ok := c.inFlight[pageURL]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			if call.media != nil && call.media.usable(time.Now()) {
				return call.media, nil
			}
			return call.media, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &resolveCall{done: make(chan struct{})}
	c.inFlight[pageURL] = call
	resolveFn := c.resolveFn
	c.mu.Unlock()

	// Run resolve on a detached timeout context bounded by ytdlPipeTimeout so
	// cancelling a low-priority warmer does not abort a foreground Play sharing
	// this singleflight call, and vice versa.
	go func() {
		resCtx, cancel := context.WithTimeout(c.bgCtx, ytdlPipeTimeout)
		defer cancel()
		media, err := resolveFn(resCtx, pageURL)
		if err == nil && media != nil {
			c.putMedia(pageURL, media)
		}
		call.media = media
		call.err = err
		c.mu.Lock()
		delete(c.inFlight, pageURL)
		c.mu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		return call.media, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func isCacheableMedia(m *ytdlMedia) bool {
	if m == nil || m.url == "" {
		return false
	}
	lower := strings.ToLower(m.url)
	if strings.Contains(lower, ".m3u8") || strings.Contains(lower, "/manifest/") {
		return false
	}
	dur := m.length
	if dur <= 0 {
		dur = m.duration
	}
	if dur <= 0 || dur > ytdlDiskCacheMaxLength {
		return false
	}
	return true
}

// cacheAsync downloads media into the on-disk LRU cache in the background so
// replaying or stepping back to pageURL is instant.
func (c *ytdlCache) cacheAsync(pageURL string, media *ytdlMedia) {
	if c == nil || !isCacheableMedia(media) {
		return
	}
	if _, ok := c.lookupFile(pageURL); ok {
		return
	}
	c.mu.Lock()
	if c.closed || c.downloading[pageURL] {
		c.mu.Unlock()
		return
	}
	c.downloading[pageURL] = true
	c.bgWG.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.bgWG.Done()
		defer func() {
			c.mu.Lock()
			delete(c.downloading, pageURL)
			c.mu.Unlock()
		}()
		if err := c.downloadFile(c.bgCtx, pageURL, media); err != nil {
			applog.Debug("ytdl cache download %s: %v", pageURL, err)
		}
	}()
}

// Warm proactively resolves and caches neighbor tracks (Next, Next+1, Prev)
// one at a time in a single low-priority background worker. Calling Warm again
// replaces any queued warm targets so rapid skipping never wastes bandwidth.
func (c *ytdlCache) Warm(urls []string) {
	if c == nil || len(urls) == 0 {
		return
	}
	filtered := make([]string, 0, len(urls))
	seen := make(map[string]bool, len(urls))
	for _, u := range urls {
		if u == "" || seen[u] || !directSeekPage(u) {
			continue
		}
		seen[u] = true
		filtered = append(filtered, u)
	}
	if len(filtered) == 0 {
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if c.warmCancel != nil {
		c.warmCancel()
	}
	c.warmGen++
	ctx, cancel := context.WithCancel(c.bgCtx)
	c.warmCancel = cancel
	c.bgWG.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.bgWG.Done()
		defer cancel()
		for _, pageURL := range filtered {
			if ctx.Err() != nil {
				return
			}
			if _, ok := c.lookupFile(pageURL); ok {
				continue
			}
			media, err := c.resolve(ctx, pageURL)
			if ctx.Err() != nil {
				return
			}
			if err != nil || !isCacheableMedia(media) {
				continue
			}
			c.mu.Lock()
			alreadyDownloading := c.downloading[pageURL]
			if !alreadyDownloading && !c.closed {
				c.downloading[pageURL] = true
			}
			c.mu.Unlock()
			if alreadyDownloading {
				continue
			}
			dlErr := c.downloadFile(ctx, pageURL, media)
			c.mu.Lock()
			delete(c.downloading, pageURL)
			c.mu.Unlock()
			if dlErr != nil && ctx.Err() == nil {
				applog.Debug("ytdl warm download %s: %v", pageURL, dlErr)
			}
		}
	}()
}

func applyMediaHeaders(req *http.Request, media *ytdlMedia) {
	if media.userAgent != "" {
		req.Header.Set("User-Agent", media.userAgent)
	}
	for line := range strings.SplitSeq(media.headers, "\r\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k != "" && !strings.EqualFold(k, "Host") && !strings.EqualFold(k, "Accept-Encoding") && !strings.EqualFold(k, "Range") {
			req.Header.Set(k, v)
		}
	}
}

func parseContentRangeTotal(header string) int64 {
	// Format: "bytes 0-1048575/2831155"
	_, totalStr, ok := strings.Cut(header, "/")
	if !ok || totalStr == "*" {
		return -1
	}
	n, err := strconv.ParseInt(strings.TrimSpace(totalStr), 10, 64)
	if err != nil || n <= 0 {
		return -1
	}
	return n
}

func (c *ytdlCache) downloadFile(ctx context.Context, pageURL string, media *ytdlMedia) error {
	if _, ok := c.lookupFile(pageURL); ok {
		return nil
	}
	reqCtx, cancel := context.WithTimeout(ctx, ytdlDownloadTimeout)
	defer cancel()

	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	dst := c.filePathFor(pageURL)
	tmp, err := os.CreateTemp(c.dir, cacheKeyForURL(pageURL)+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	var offset int64
	var totalExpected int64 = -1

	for {
		end := offset + ytdlRangeChunkBytes - 1
		if totalExpected > 0 && end >= totalExpected {
			end = totalExpected - 1
		}
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, media.url, nil)
		if err != nil {
			return err
		}
		applyMediaHeaders(req, media)
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}

		if resp.StatusCode == http.StatusOK && offset == 0 {
			// Server ignored Range and sent the entire body at once.
			if resp.ContentLength > ytdlDiskCacheMaxTrack {
				resp.Body.Close()
				return fmt.Errorf("track too large (%d bytes)", resp.ContentLength)
			}
			written, copyErr := io.Copy(tmp, io.LimitReader(resp.Body, ytdlDiskCacheMaxTrack+1))
			resp.Body.Close()
			if copyErr != nil {
				return copyErr
			}
			if written == 0 || written > ytdlDiskCacheMaxTrack {
				return fmt.Errorf("invalid cached size (%d bytes)", written)
			}
			if resp.ContentLength > 0 && written != resp.ContentLength {
				return fmt.Errorf("truncated download (%d/%d bytes)", written, resp.ContentLength)
			}
			offset = written
			break
		}

		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && offset > 0 {
			resp.Body.Close()
			break
		}
		if resp.StatusCode != http.StatusPartialContent {
			status := resp.StatusCode
			resp.Body.Close()
			return fmt.Errorf("HTTP %d", status)
		}

		if totalExpected < 0 {
			if parsed := parseContentRangeTotal(resp.Header.Get("Content-Range")); parsed > 0 {
				if parsed > ytdlDiskCacheMaxTrack {
					resp.Body.Close()
					return fmt.Errorf("track too large (%d bytes)", parsed)
				}
				totalExpected = parsed
			}
		}

		written, copyErr := io.Copy(tmp, io.LimitReader(resp.Body, ytdlRangeChunkBytes+1))
		resp.Body.Close()
		if copyErr != nil {
			return copyErr
		}
		if written == 0 {
			break
		}
		offset += written
		if offset > ytdlDiskCacheMaxTrack {
			return fmt.Errorf("track exceeded cache limit (%d bytes)", offset)
		}
		if totalExpected > 0 && offset >= totalExpected {
			break
		}
		if written < ytdlRangeChunkBytes {
			break
		}
	}

	if offset == 0 {
		return fmt.Errorf("empty download")
	}
	if totalExpected > 0 && offset != totalExpected {
		return fmt.Errorf("truncated download (%d/%d bytes)", offset, totalExpected)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return err
	}
	success = true
	c.evictDisk()
	return nil
}

func (c *ytdlCache) evictDisk() {
	type cachedEntry struct {
		path    string
		size    int64
		modTime time.Time
	}
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	var files []cachedEntry
	var totalBytes int64
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".audio") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		files = append(files, cachedEntry{
			path:    filepath.Join(c.dir, entry.Name()),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
		totalBytes += info.Size()
	}
	if len(files) <= c.maxFiles && totalBytes <= c.maxBytes {
		return
	}
	// Oldest first.
	sort.Slice(files, func(i, j int) bool {
		return files[i].modTime.Before(files[j].modTime)
	})
	remaining := len(files)
	for _, f := range files {
		if remaining <= c.maxFiles && totalBytes <= c.maxBytes {
			break
		}
		if err := os.Remove(f.path); err == nil {
			remaining--
			totalBytes -= f.size
		}
	}
}
