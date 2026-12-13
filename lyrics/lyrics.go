package lyrics

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bjarneo/cliamp/internal/httpclient"
)

// ErrNotFound is returned when no lyrics could be found from any source.
var ErrNotFound = errors.New("no lyrics found")

// Word represents a single word or syllable timing within a Line.
type Word struct {
	Start time.Duration
	End   time.Duration
	Text  string
}

// Line represents a single timestamped lyrical line.
type Line struct {
	Start time.Duration
	End   time.Duration
	Text  string
	Words []Word
}

// httpClient is reused across all lyrics API calls.
var httpClient = httpclient.NewAPI(10 * time.Second)

// The base URLs of the LRCLIB and NetEase APIs. Tests point them at a local
// server.
var (
	lrclibBaseURL  = "https://lrclib.net"
	neteaseBaseURL = "https://music.163.com"
)

// sourceTimeout limits each Source that Lookup calls.
const sourceTimeout = 10 * time.Second

// maxResponseBody limits API responses to 2 MB.
const maxResponseBody = 2 << 20

type lrcResponse struct {
	TrackName    string  `json:"trackName"`
	ArtistName   string  `json:"artistName"`
	AlbumName    string  `json:"albumName"`
	Duration     float64 `json:"duration"`
	SyncedLyrics string  `json:"syncedLyrics"`
	PlainLyrics  string  `json:"plainLyrics"`
}

type ncmSearchResponse struct {
	Result struct {
		Songs []struct {
			Id int `json:"id"`
		} `json:"songs"`
	} `json:"result"`
}

type ncmLyricResponse struct {
	Lrc struct {
		Lyric string `json:"lyric"`
	} `json:"lrc"`
}

// lrcTimeRegex matches one leading [mm:ss], [mm:ss.xx] or [mm:ss.xxx] tag.
var lrcTimeRegex = regexp.MustCompile(`^\[(\d{2,}):(\d{2})(?:\.(\d{1,3}))?\]`)

// cleanQuery strips noise from a search query: bracketed text like "[Official Video]",
// parenthesized text like "(Lyric Video)", and common video/audio label suffixes.
//
// The label words are only stripped when they form a genuine trailing label
// (after a dash, or as an "official video/audio" / "lyric(s) video" phrase),
// never as a bare substring. Otherwise legitimate titles like "Videotape",
// "Audioslave", or "Video Games" would be erased.
var noiseRegex = regexp.MustCompile(`(?i)(?:` +
	`\[.*?\]` + // [Official Video]
	`|\(.*?\)` + // (Lyric Video)
	`|\s*-\s*(?:official|lyric|audio|video).*` + // - Official Video
	`|\s+official(?:\s+music)?\s+(?:video|audio).*` + // Official Music Video
	`|\s+lyrics?\s+video.*` + // Lyric Video / Lyrics Video
	`)`)

func cleanQuery(str string) string {
	s := noiseRegex.ReplaceAllString(str, "")
	return strings.TrimSpace(s)
}

// Source finds the lyrics of one track in one place, such as the API of the
// provider that owns the track. It returns ErrNotFound when it has none.
type Source func(ctx context.Context) ([]Line, error)

// Lookup returns the lyrics of a track. It tries the embedded lyrics first,
// then each source in order, then LRCLIB and NetEase with artist and title.
// A source that fails is skipped. When no step finds lyrics, Lookup returns
// the last LRCLIB or NetEase error, so a network failure does not read as
// ErrNotFound. When both answer that they have none, it returns ErrNotFound.
func Lookup(ctx context.Context, embedded, artist, title string, sources ...Source) ([]Line, error) {
	return LookupWithDuration(ctx, embedded, artist, title, 0, sources...)
}

// LookupWithDuration behaves like Lookup, but also uses the playing track's
// duration and raw title qualifiers (such as "(Official Video)", "(Remix)",
// "(Live)") to pick the best-synced LRCLIB candidate instead of blindly taking
// the first search result.
func LookupWithDuration(ctx context.Context, embedded, artist, title string, duration time.Duration, sources ...Source) ([]Line, error) {
	return LookupForTrack(ctx, embedded, artist, title, "", duration, sources...)
}

// LookupForTrack behaves like LookupWithDuration, and also uses trackPath (e.g.
// a YouTube URL) to detect non-music video intros and mid-song skits via
// SponsorBlock when the video duration differs from the studio master.
func LookupForTrack(ctx context.Context, embedded, artist, title, trackPath string, duration time.Duration, sources ...Source) ([]Line, error) {
	if lines := ParseEmbedded(embedded); len(lines) > 0 {
		return lines, nil
	}
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sourceCtx, cancel := context.WithTimeout(ctx, sourceTimeout)
		lines, err := source(sourceCtx)
		cancel()
		if err == nil && len(lines) > 0 {
			return lines, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return fetch(ctx, artist, title, trackPath, duration)
}

// fetch requests lyrics for the given artist and title.
// It tries LyricsPlus first, then LRCLIB, then NetEase Cloud Music.
//
// For YouTube/SoundCloud tracks where Artist is the uploader and Title
// contains "Artist - Song", the title is split to build a better query.
func fetch(ctx context.Context, artist, title, trackPath string, duration time.Duration) ([]Line, error) {
	if artist == "" && title == "" {
		return nil, ErrNotFound
	}
	rawTitle := strings.TrimSpace(title)
	rawArtist := strings.TrimSpace(artist)

	// YouTube titles often embed the real artist: "Artist - Song (Official Video)".
	// If the title contains " - ", prefer that split over the uploader name.
	if a, t, ok := strings.Cut(title, " - "); ok {
		a = cleanQuery(strings.TrimSpace(a))
		t = cleanQuery(strings.TrimSpace(t))
		if a != "" && t != "" {
			artist = a
			title = t
		}
	}

	cleanArtist := cleanQuery(artist)
	cleanTitle := cleanQuery(title)
	query := strings.TrimSpace(cleanArtist + " " + cleanTitle)
	if query == "" {
		query = strings.TrimSpace(artist + " " + title)
	}

	meta := trackMatchHint{
		rawArtist:   rawArtist,
		rawTitle:    rawTitle,
		cleanArtist: cleanArtist,
		cleanTitle:  cleanTitle,
		trackPath:   trackPath,
		duration:    duration,
	}

	var lastErr error

	// 1. Prefer studio-grade word/line-synced lyrics from LyricsPlus (Apple Music /
	// Musixmatch). When the playing YouTube track has a noticeably different
	// duration than the studio master (e.g. an Official Music Video with an
	// intro or mid-song skit), align the timestamps using LRCLIB's exact-duration
	// match and SponsorBlock's music_offtopic segments.
	wantTags := extractVersionTags(meta.rawTitle)
	tempoAltered := wantTags["slowed"] || wantTags["sped up"] || wantTags["nightcore"]
	lpLines, masterDur, lpErr := fetchLyricsPlus(ctx, meta)
	if lpErr == nil && len(lpLines) > 0 {
		durDiff := 0.0
		if meta.duration > 0 && masterDur > 0 {
			durDiff = math.Abs(meta.duration.Seconds() - masterDur.Seconds())
		}
		if tempoAltered && durDiff >= 4.0 {
			// Tempo-altered tracks (slowed/sped up/nightcore) cannot simply be
			// shifted from the studio master; let LRCLIB try matching them first.
			lpLines = nil
		} else if durDiff >= 4.0 {
			introApplied := false
			if refLines, refErr := fetchLRCLIBExactDuration(ctx, query, meta, 4.0); refErr == nil && len(refLines) > 0 {
				if offset, ok := computeAlignmentOffset(lpLines, refLines); ok && math.Abs(offset.Seconds()) >= 1.5 && math.Abs(offset.Seconds()) <= durDiff+8.0 {
					lpLines = shiftLines(lpLines, offset)
					introApplied = true
				}
			}
			// Check SponsorBlock music_offtopic segments for YouTube videos that
			// are longer than the studio master (mid-video skits/breaks, plus
			// intro fallback when LRCLIB had no exact-duration video match).
			if videoID := extractYouTubeVideoID(meta.trackPath); videoID != "" && meta.duration > masterDur+3*time.Second {
				if segs, sbErr := fetchSponsorBlockOfftopic(ctx, videoID); sbErr == nil && len(segs) > 0 {
					var midBreaks []offtopicSegment
					for _, seg := range segs {
						segDur := seg.End - seg.Start
						if !introApplied && seg.Start <= 2500*time.Millisecond && segDur >= 4*time.Second && segDur.Seconds() <= durDiff+8.0 {
							lpLines = shiftLines(lpLines, segDur)
							introApplied = true
							continue
						}
						if seg.Start >= 8*time.Second && seg.End <= meta.duration-6*time.Second && segDur >= 2*time.Second {
							midBreaks = append(midBreaks, seg)
						}
					}
					if len(midBreaks) > 0 {
						lpLines = applyMidSongBreaks(lpLines, midBreaks)
					}
				}
			}
		}
		if len(lpLines) > 0 {
			return lpLines, nil
		}
	}
	if lpErr != nil && !errors.Is(lpErr, ErrNotFound) {
		lastErr = lpErr
	}

	lines, err := fetchLRCLIBWithHint(ctx, query, meta)
	if err == nil && len(lines) > 0 {
		return lines, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		lastErr = err
	}

	lines, err = fetchNetEase(ctx, query)
	if err == nil && len(lines) > 0 {
		return lines, nil
	}
	if err != nil && !errors.Is(err, ErrNotFound) {
		lastErr = err
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNotFound
}

type trackMatchHint struct {
	rawArtist   string
	rawTitle    string
	cleanArtist string
	cleanTitle  string
	trackPath   string
	duration    time.Duration
}

var (
	videoTagRegex   = regexp.MustCompile(`(?i)\b(?:official\s+(?:music\s+)?video|music\s+video|official\s+mv|mv)\b`)
	versionTagRegex = regexp.MustCompile(`(?i)\b(live|remix|acoustic|slowed|sped\s*up|nightcore|radio\s*edit|extended|instrumental|karaoke)\b`)
)

func extractVersionTags(s string) map[string]bool {
	out := make(map[string]bool)
	if videoTagRegex.MatchString(s) {
		out["video"] = true
	}
	for _, m := range versionTagRegex.FindAllStringSubmatch(s, -1) {
		if len(m) > 1 {
			out[strings.ToLower(strings.Join(strings.Fields(m[1]), " "))] = true
		}
	}
	return out
}

func selectBestLRCLIB(results []lrcResponse, hint trackMatchHint) []Line {
	type candidate struct {
		resp  lrcResponse
		lines []Line
		score float64
	}

	targetDur := hint.duration.Seconds()
	wantTags := extractVersionTags(hint.rawTitle)
	wantVideo := wantTags["video"]
	rawTitleLower := strings.ToLower(strings.TrimSpace(hint.rawTitle))
	cleanTitleLower := strings.ToLower(strings.TrimSpace(hint.cleanTitle))
	cleanArtistLower := strings.ToLower(strings.TrimSpace(hint.cleanArtist))

	var synced []candidate
	minSyncedDur := math.MaxFloat64
	for _, r := range results {
		if r.SyncedLyrics == "" {
			continue
		}
		lines := parseLRC(r.SyncedLyrics)
		if len(lines) == 0 {
			continue
		}
		if r.Duration > 0 && r.Duration < minSyncedDur {
			minSyncedDur = r.Duration
		}
		synced = append(synced, candidate{resp: r, lines: lines})
	}

	if len(synced) > 0 {
		// Detect when a video track is noticeably longer than its studio counterpart
		// (e.g. a 15-30s music video intro). In that case, a candidate with the
		// video's duration whose lyrics still start at 00:00.xx is usually a bad
		// studio-LRC reupload, whereas one with a real intro offset matches the video.
		likelyHasVideoIntro := wantVideo && targetDur > 0 && minSyncedDur < math.MaxFloat64 && (targetDur-minSyncedDur) >= 8.0

		bestIdx := 0
		bestScore := -1e9
		for i := range synced {
			c := &synced[i]
			r := c.resp
			score := 0.0

			// 1. Duration accuracy (most important signal for timestamp alignment).
			if targetDur > 0 && r.Duration > 0 {
				diff := math.Abs(r.Duration - targetDur)
				switch {
				case diff <= 1.5:
					score += 100
				case diff <= 3.0:
					score += 75
				case diff <= 6.0:
					score += 40
				case diff <= 12.0:
					score += 10
				default:
					score -= math.Min(80, diff*2)
				}
			}

			// 2. Version tag agreement (Official Video, Live, Remix, Slowed, etc.).
			candTags := extractVersionTags(r.TrackName)
			if wantVideo {
				if candTags["video"] {
					score += 45
				}
			} else if candTags["video"] && targetDur > 0 && r.Duration > 0 && math.Abs(r.Duration-targetDur) > 4 {
				score -= 25
			}
			for tag := range wantTags {
				if tag == "video" {
					continue
				}
				if candTags[tag] {
					score += 35
				} else {
					score -= 20
				}
			}
			for tag := range candTags {
				if tag == "video" {
					continue
				}
				if !wantTags[tag] {
					score -= 25
				}
			}

			// 3. Intro sanity check for longer music videos.
			if likelyHasVideoIntro {
				firstStart := c.lines[0].Start.Seconds()
				if firstStart >= 4.0 {
					score += 25
				} else if firstStart < 1.5 {
					score -= 30
				}
			}

			// 4. Title & artist text match.
			rTrackLower := strings.ToLower(strings.TrimSpace(r.TrackName))
			rCleanTitle := strings.ToLower(cleanQuery(r.TrackName))
			rCleanArtist := strings.ToLower(cleanQuery(r.ArtistName))
			if rawTitleLower != "" && rTrackLower == rawTitleLower {
				score += 20
			}
			if cleanTitleLower != "" && (rCleanTitle == cleanTitleLower || strings.Contains(rCleanTitle, cleanTitleLower)) {
				score += 15
			}
			if cleanArtistLower != "" && (rCleanArtist == cleanArtistLower || strings.Contains(rCleanArtist, cleanArtistLower) || strings.Contains(cleanArtistLower, rCleanArtist)) {
				score += 15
			}

			c.score = score
			if score > bestScore {
				bestScore = score
				bestIdx = i
			}
		}
		return synced[bestIdx].lines
	}

	// Fall back to the first result with non-empty plain lyrics.
	for _, r := range results {
		if strings.TrimSpace(r.PlainLyrics) == "" {
			continue
		}
		var lines []Line
		for raw := range strings.SplitSeq(r.PlainLyrics, "\n") {
			lines = append(lines, Line{Start: 0, Text: strings.TrimSpace(raw)})
		}
		return lines
	}
	return nil
}

// maxLRCFileSize limits how much of an .lrc file LRCFile reads.
const maxLRCFileSize = 1 << 20

// LRCFile returns a Source that reads the lyrics of the local audio file at
// audioPath from the .lrc file next to it with the same base name, such as
// song.lrc for song.mp3. The file may hold timestamped LRC lines or plain
// text. The Source returns ErrNotFound when there is no such file.
func LRCFile(audioPath string) Source {
	return func(context.Context) ([]Line, error) {
		base := strings.TrimSuffix(audioPath, filepath.Ext(audioPath))
		for _, ext := range []string{".lrc", ".LRC"} {
			data, err := readLRCFile(base + ext)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if lines := ParseEmbedded(withoutIDTags(string(data))); len(lines) > 0 {
				return lines, nil
			}
		}
		return nil, ErrNotFound
	}
}

// lrcIDTagRegex matches an LRC ID tag line such as [ar:Artist] or
// [offset:+250]. A time tag starts with a digit, so it does not match.
var lrcIDTagRegex = regexp.MustCompile(`^\[[A-Za-z#]+:[^\]]*\]$`)

// withoutIDTags drops the ID tag lines of an LRC file, which are not lyrics.
// parseLRC skips them anyway, but plain text would show them as lines.
func withoutIDTags(data string) string {
	var b strings.Builder
	for line := range strings.SplitSeq(data, "\n") {
		if lrcIDTagRegex.MatchString(strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))) {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// readLRCFile reads up to maxLRCFileSize bytes of the regular file at path.
// Anything else at path, such as a directory or a FIFO, reads as missing.
// O_NONBLOCK keeps the open of a FIFO without a writer from blocking.
func readLRCFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	return io.ReadAll(io.LimitReader(f, maxLRCFileSize))
}

// ParseEmbedded converts lyrics read from local file tags into display lines.
// Timestamped LRC data remains synced; plain text is returned as scrollable
// lines at timestamp 0.
func ParseEmbedded(data string) []Line {
	data = strings.TrimSpace(data)
	if data == "" {
		return nil
	}
	lines := parseLRC(data)
	if len(lines) > 0 {
		return lines
	}
	for raw := range strings.SplitSeq(data, "\n") {
		lines = append(lines, Line{Start: 0, Text: strings.TrimSpace(raw)})
	}
	return lines
}

func fetchLRCLIB(ctx context.Context, query string) ([]Line, error) {
	return fetchLRCLIBWithHint(ctx, query, trackMatchHint{})
}

func fetchLRCLIBWithHint(ctx context.Context, query string, hint trackMatchHint) ([]Line, error) {
	results, err := searchLRCLIB(ctx, query)
	if err != nil {
		return nil, err
	}
	if lines := selectBestLRCLIB(results, hint); len(lines) > 0 {
		return lines, nil
	}
	return nil, ErrNotFound
}

// fetchLRCLIBExactDuration returns synced lyrics only when LRCLIB has a
// candidate whose duration matches hint.duration within toleranceSecs.
func fetchLRCLIBExactDuration(ctx context.Context, query string, hint trackMatchHint, toleranceSecs float64) ([]Line, error) {
	results, err := searchLRCLIB(ctx, query)
	if err != nil {
		return nil, err
	}
	target := hint.duration.Seconds()
	var filtered []lrcResponse
	for _, r := range results {
		if r.SyncedLyrics == "" || r.Duration <= 0 {
			continue
		}
		if math.Abs(r.Duration-target) <= toleranceSecs {
			filtered = append(filtered, r)
		}
	}
	if len(filtered) == 0 {
		return nil, ErrNotFound
	}
	// Treat any candidate whose track is noticeably longer than its studio master
	// as potentially having a video intro even if "(Official Video)" is omitted
	// from the YouTube title (e.g. "Calvin Harris - Blame ft. John Newman").
	adjustedHint := hint
	if !extractVersionTags(hint.rawTitle)["video"] {
		adjustedHint.rawTitle = hint.rawTitle + " (Official Video)"
	}
	// Include one short reference duration so intro-sanity detection works when
	// filtered only contains long video entries.
	if lines := selectBestLRCLIB(filtered, adjustedHint); len(lines) > 0 {
		// If multiple duration-matched entries exist and one has a real intro
		// (>= 4s) while the chosen one starts near 0s, prefer the intro-shifted one.
		if lines[0].Start < 2*time.Second {
			bestIntro := selectBestLRCLIBWithIntro(filtered, adjustedHint)
			if len(bestIntro) > 0 && bestIntro[0].Start >= 4*time.Second {
				return bestIntro, nil
			}
		}
		return lines, nil
	}
	return nil, ErrNotFound
}

func selectBestLRCLIBWithIntro(results []lrcResponse, hint trackMatchHint) []Line {
	var withIntro []lrcResponse
	for _, r := range results {
		parsed := parseLRC(r.SyncedLyrics)
		if len(parsed) > 0 && parsed[0].Start >= 4*time.Second {
			withIntro = append(withIntro, r)
		}
	}
	if len(withIntro) == 0 {
		return nil
	}
	return selectBestLRCLIB(withIntro, hint)
}

func searchLRCLIB(ctx context.Context, query string) ([]lrcResponse, error) {
	searchURL := lrclibBaseURL + "/api/search?q=" + url.QueryEscape(query)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, err
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("lrclib: %s", resp.Status)
	}

	var results []lrcResponse
	if err := httpclient.ReadJSON(resp.Body, maxResponseBody, &results); err != nil {
		return nil, err
	}
	if len(results) == 0 {
		return nil, ErrNotFound
	}
	return results, nil
}

func fetchNetEase(ctx context.Context, query string) ([]Line, error) {
	data := url.Values{}
	data.Set("s", query)
	data.Set("type", "1")
	data.Set("limit", "1")

	// /api/search/get/web answers with an opaque encrypted result string;
	// /api/search/get returns result.songs, which ReadJSON can decode.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, neteaseBaseURL+"/api/search/get", strings.NewReader(data.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", neteaseBaseURL)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("netease: %s", resp.Status)
	}

	var searchRes ncmSearchResponse
	if err := httpclient.ReadJSON(resp.Body, maxResponseBody, &searchRes); err != nil {
		// NetEase answers some searches with a result that is not a song
		// list, such as a string. That reply has no song for the query.
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	if len(searchRes.Result.Songs) == 0 {
		return nil, ErrNotFound
	}

	songID := searchRes.Result.Songs[0].Id
	lyricURL := fmt.Sprintf("%s/api/song/lyric?id=%d&lv=1&kv=1&tv=-1", neteaseBaseURL, songID)

	lreq, err := http.NewRequestWithContext(ctx, http.MethodGet, lyricURL, nil)
	if err != nil {
		return nil, err
	}
	lresp, err := httpClient.Do(lreq)
	if err != nil {
		return nil, err
	}
	defer lresp.Body.Close()

	if lresp.StatusCode != 200 {
		return nil, fmt.Errorf("netease: %s", lresp.Status)
	}

	var lyricRes ncmLyricResponse
	if err := httpclient.ReadJSON(lresp.Body, maxResponseBody, &lyricRes); err != nil {
		return nil, err
	}

	if lyricRes.Lrc.Lyric == "" {
		return nil, ErrNotFound
	}

	return parseLRC(lyricRes.Lrc.Lyric), nil
}

// parseLRC converts standard LRC string blocks into a slice of timestamped Lines.
// A line can carry several time tags ("[00:12.00][00:45.00]Chorus"); it is
// shown at each of them, and the result is sorted by time.
func parseLRC(data string) []Line {
	var lines []Line
	for raw := range strings.SplitSeq(data, "\n") {
		rest := strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
		var starts []time.Duration
		for {
			matches := lrcTimeRegex.FindStringSubmatch(rest)
			if matches == nil {
				break
			}
			mins, _ := strconv.Atoi(matches[1])
			secs, _ := strconv.Atoi(matches[2])
			start := time.Duration(mins)*time.Minute + time.Duration(secs)*time.Second
			if frac := matches[3]; frac != "" {
				// tenths, hundredths or milliseconds
				n, _ := strconv.Atoi(frac)
				for range 3 - len(frac) {
					n *= 10
				}
				start += time.Duration(n) * time.Millisecond
			}
			starts = append(starts, start)
			rest = rest[len(matches[0]):]
		}
		text := strings.TrimSpace(rest)
		for _, start := range starts {
			lines = append(lines, Line{Start: start, Text: text})
		}
	}
	slices.SortStableFunc(lines, func(a, b Line) int { return cmp.Compare(a.Start, b.Start) })
	return lines
}
