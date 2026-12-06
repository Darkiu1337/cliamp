package resolve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/bjarneo/cliamp/internal/ytdlbin"
	"github.com/bjarneo/cliamp/internal/ytdlcookies"
	"github.com/bjarneo/cliamp/playlist"
)

// ytdlPlaylistFeedEntry holds JSON fields for a single playlist item returned
// by yt-dlp --flat-playlist on a feed/playlist URL.
type ytdlPlaylistFeedEntry struct {
	ID         string `json:"id"`
	URL        string `json:"url"`
	WebpageURL string `json:"webpage_url"`
	Title      string `json:"title"`
	Channel    string `json:"channel"`
	Uploader   string `json:"uploader"`
	Type       string `json:"_type"`
}

// YouTubePlaylistResult holds a YouTube playlist found via search.
type YouTubePlaylistResult struct {
	ID      string
	Title   string
	Channel string
	URL     string
}

func parseYTDLPlaylistSearch(r io.Reader) ([]YouTubePlaylistResult, error) {
	var results []YouTubePlaylistResult
	seen := make(map[string]bool)

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, scannerInitBufSize), scannerMaxLineSize)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var entry ytdlPlaylistFeedEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}

		id := strings.TrimSpace(entry.ID)
		rawURL := strings.TrimSpace(entry.WebpageURL)
		if rawURL == "" {
			rawURL = strings.TrimSpace(entry.URL)
		}
		if id == "" && rawURL != "" {
			if u, err := url.Parse(rawURL); err == nil && u.Query().Get("list") != "" {
				id = u.Query().Get("list")
			}
		}
		if strings.HasPrefix(id, "VL") && len(id) > 2 {
			id = strings.TrimPrefix(id, "VL")
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		title := strings.TrimSpace(entry.Title)
		if title == "" {
			title = id
		}
		channel := strings.TrimSpace(entry.Channel)
		if channel == "" {
			channel = strings.TrimSpace(entry.Uploader)
		}
		if rawURL == "" {
			rawURL = "https://www.youtube.com/playlist?list=" + id
		}

		results = append(results, YouTubePlaylistResult{
			ID:      id,
			Title:   title,
			Channel: channel,
			URL:     rawURL,
		})
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("parse playlist search: %w", err)
	}
	return results, nil
}

// SearchYouTubePlaylistsContext searches YouTube for playlists matching query
// using yt-dlp against YouTube's playlist-filtered search URL.
func SearchYouTubePlaylistsContext(ctx context.Context, query string, limit int, browser string) ([]YouTubePlaylistResult, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 10
	}
	if _, err := ytdlbin.LookPath(); err != nil {
		return nil, ytdlbin.NotFoundErrorWithAdvice(err, "see https://github.com/yt-dlp/yt-dlp#installation")
	}

	// sp=EgIQAw%253D%253D filters YouTube search results to playlists only.
	searchURL := "https://www.youtube.com/results?search_query=" + url.QueryEscape(q) + "&sp=EgIQAw%253D%253D"

	args := []string{
		"--flat-playlist",
		"-j",
		"--playlist-end", fmt.Sprintf("%d", limit),
		"--socket-timeout", "15",
	}
	if b := strings.TrimSpace(browser); b != "" {
		args = append(args, "--cookies-from-browser", b)
	} else {
		cookieArgs, cleanup, err := ytdlcookies.Args(searchURL)
		defer cleanup()
		if err == nil {
			args = append(args, cookieArgs...)
		}
	}
	args = append(args, "--", searchURL)

	cmd := ytdlbin.CommandContext(ctx, args...)
	cmd.WaitDelay = 3 * time.Second
	stderr := cappedBuffer{limit: maxYTDLStderrBytes}
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("yt-dlp: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("yt-dlp: %w", err)
	}
	pls, parseErr := parseYTDLPlaylistSearch(stdout)
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if len(pls) > 0 {
			return pls, nil
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("yt-dlp: %s", msg)
		}
		return nil, fmt.Errorf("yt-dlp: %w", err)
	}
	if parseErr != nil {
		return nil, fmt.Errorf("yt-dlp: %w", parseErr)
	}
	return pls, nil
}

// parseYTDLPlaylistFeed parses newline-delimited JSON output from yt-dlp into
// a slice of playlist.PlaylistInfo entries.
func parseYTDLPlaylistFeed(r io.Reader) ([]playlist.PlaylistInfo, error) {
	var playlists []playlist.PlaylistInfo
	seen := make(map[string]bool)

	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, scannerInitBufSize), scannerMaxLineSize)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}

		var entry ytdlPlaylistFeedEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}

		id := strings.TrimSpace(entry.ID)
		if id == "" {
			for _, uStr := range []string{entry.WebpageURL, entry.URL} {
				if uStr == "" {
					continue
				}
				if u, err := url.Parse(uStr); err == nil && u.Query().Get("list") != "" {
					id = u.Query().Get("list")
					break
				}
				if !strings.HasPrefix(uStr, "http://") && !strings.HasPrefix(uStr, "https://") {
					id = uStr
					break
				}
			}
		}

		// YouTube feed responses often prepend "VL" ("View List") to playlist IDs (e.g. VLPL..., VLLM, VLLL).
		if strings.HasPrefix(id, "VL") && len(id) > 2 {
			id = strings.TrimPrefix(id, "VL")
		}

		if id == "" || seen[id] {
			continue
		}
		seen[id] = true

		title := strings.TrimSpace(entry.Title)
		if title == "" {
			title = id
		}

		playlists = append(playlists, playlist.PlaylistInfo{
			ID:   id,
			Name: title,
		})
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("parse playlist feed: %w", err)
	}
	return playlists, nil
}

// FetchUserPlaylists invokes yt-dlp to scrape user playlists from
// https://www.youtube.com/feed/playlists using the specified browser session.
// If browser is empty, the cookie source configured for YouTube is used.
func FetchUserPlaylists(browser string) ([]playlist.PlaylistInfo, error) {
	if _, err := ytdlbin.LookPath(); err != nil {
		return nil, ytdlbin.NotFoundErrorWithAdvice(err, "see https://github.com/yt-dlp/yt-dlp#installation")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	args := []string{"--flat-playlist", "-j", "--socket-timeout", "15"}
	if b := strings.TrimSpace(browser); b != "" {
		args = append(args, "--cookies-from-browser", b)
	} else {
		cookieArgs, cleanup, err := ytdlcookies.Args("https://www.youtube.com/feed/playlists")
		defer cleanup()
		if err != nil {
			return nil, fmt.Errorf("yt-dlp: %w", err)
		}
		args = append(args, cookieArgs...)
	}
	args = append(args, "--", "https://www.youtube.com/feed/playlists")

	cmd := ytdlbin.CommandContext(ctx, args...)
	cmd.WaitDelay = 3 * time.Second
	stderr := cappedBuffer{limit: maxYTDLStderrBytes}
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("yt-dlp: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("yt-dlp: %w", err)
	}
	pls, parseErr := parseYTDLPlaylistFeed(stdout)
	_, _ = io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("yt-dlp: timed out fetching playlists (30s)")
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("yt-dlp: %s", msg)
		}
		return nil, fmt.Errorf("yt-dlp: %w", err)
	}
	if parseErr != nil {
		return nil, fmt.Errorf("yt-dlp: %w", parseErr)
	}
	return pls, nil
}
