package player

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestYTDLCacheMediaLRUAndSingleflight(t *testing.T) {
	c := newYTDLCache(t.TempDir())
	defer c.Close()

	var calls atomic.Int32
	gate := make(chan struct{})
	c.resolveFn = func(ctx context.Context, pageURL string) (*ytdlMedia, error) {
		calls.Add(1)
		<-gate
		return &ytdlMedia{
			url:      "https://example.invalid/audio.webm",
			expires:  time.Now().Add(time.Hour),
			duration: 3 * time.Minute,
			length:   3 * time.Minute,
		}, nil
	}

	const trackURL = "https://music.youtube.com/watch?v=dQw4w9WgXcQ"
	errCh := make(chan error, 2)
	for range 2 {
		go func() {
			m, err := c.resolve(context.Background(), trackURL)
			if err == nil && m == nil {
				t.Errorf("expected non-nil media")
			}
			errCh <- err
		}()
	}
	time.Sleep(25 * time.Millisecond)
	close(gate)

	for range 2 {
		if err := <-errCh; err != nil {
			t.Fatalf("resolve() error = %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("resolveFn calls = %d, want 1 (singleflight)", got)
	}

	// Second call hits memory LRU without calling resolveFn again.
	if m, err := c.resolve(context.Background(), trackURL); err != nil || m == nil {
		t.Fatalf("cached resolve() = (%v, %v), want cached media", m, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("resolveFn calls after cache hit = %d, want 1", got)
	}
}

func TestYTDLCacheDiskDownloadAndEviction(t *testing.T) {
	dir := t.TempDir()
	c := newYTDLCache(dir)
	c.maxFiles = 2
	defer c.Close()

	payload := []byte("fake-opus-audio-payload-1234567890")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	urls := []string{
		"https://music.youtube.com/watch?v=aaaaaaaaaaa",
		"https://music.youtube.com/watch?v=bbbbbbbbbbb",
		"https://music.youtube.com/watch?v=ccccccccccc",
	}
	media := &ytdlMedia{
		url:      srv.URL + "/audio",
		expires:  time.Now().Add(time.Hour),
		duration: 2 * time.Minute,
		length:   2 * time.Minute,
	}

	for i, u := range urls {
		if err := c.downloadFile(context.Background(), u, media); err != nil {
			t.Fatalf("downloadFile(%d) error = %v", i, err)
		}
		// Ensure distinct mtimes for deterministic LRU ordering.
		p := c.filePathFor(u)
		ts := time.Now().Add(time.Duration(i-5) * time.Second)
		_ = os.Chtimes(p, ts, ts)
	}

	// Eviction keeps at most maxFiles=2; oldest (urls[0]) should be evicted.
	c.evictDisk()
	if _, ok := c.lookupFile(urls[0]); ok {
		t.Fatalf("expected oldest entry %s to be evicted", urls[0])
	}
	if _, ok := c.lookupFile(urls[1]); !ok {
		t.Fatalf("expected %s to remain cached", urls[1])
	}
	if _, ok := c.lookupFile(urls[2]); !ok {
		t.Fatalf("expected %s to remain cached", urls[2])
	}
}
