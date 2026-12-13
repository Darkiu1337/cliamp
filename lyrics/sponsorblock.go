package lyrics

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bjarneo/cliamp/internal/httpclient"
)

const defaultSponsorBlockBaseURL = "https://sponsor.ajay.app"

// sponsorBlockBaseURL is the SponsorBlock API base URL. Tests may override it.
var sponsorBlockBaseURL = defaultSponsorBlockBaseURL

var youtubeVideoIDRegex = regexp.MustCompile(`(?i)(?:youtube\.com/watch\?(?:[^#]*&)?v=|youtu\.be/)([A-Za-z0-9_-]{11})(?:[&#?]|$)`)

type offtopicSegment struct {
	Start time.Duration
	End   time.Duration
}

type sponsorBlockItem struct {
	Category string    `json:"category"`
	Segment  []float64 `json:"segment"`
}

func extractYouTubeVideoID(rawPath string) string {
	m := youtubeVideoIDRegex.FindStringSubmatch(strings.TrimSpace(rawPath))
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// fetchSponsorBlockOfftopic fetches SponsorBlock "music_offtopic" segments
// (non-music intros, mid-video skits/breaks, and outros) for a YouTube video.
func fetchSponsorBlockOfftopic(ctx context.Context, videoID string) ([]offtopicSegment, error) {
	if videoID == "" || sponsorBlockBaseURL == "" {
		return nil, ErrNotFound
	}
	// Keep offline unit tests that mock lrclibBaseURL hermetic unless they also
	// explicitly point sponsorBlockBaseURL at a local test server.
	if lrclibBaseURL != defaultLRCLIBBaseURL && sponsorBlockBaseURL == defaultSponsorBlockBaseURL {
		return nil, ErrNotFound
	}

	subCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	q := url.Values{}
	q.Set("videoID", videoID)
	q.Set("categories", `["music_offtopic"]`)
	reqURL := sponsorBlockBaseURL + "/api/skipSegments?" + q.Encode()

	req, err := http.NewRequestWithContext(subCtx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", httpclient.UserAgent)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sponsorblock: %s", resp.Status)
	}

	var items []sponsorBlockItem
	if err := httpclient.ReadJSON(resp.Body, maxResponseBody, &items); err != nil {
		return nil, err
	}

	segs := make([]offtopicSegment, 0, len(items))
	for _, it := range items {
		if len(it.Segment) < 2 || it.Segment[1] <= it.Segment[0] {
			continue
		}
		segs = append(segs, offtopicSegment{
			Start: time.Duration(it.Segment[0] * float64(time.Second)),
			End:   time.Duration(it.Segment[1] * float64(time.Second)),
		})
	}
	if len(segs) == 0 {
		return nil, ErrNotFound
	}
	return mergeOfftopicSegments(segs), nil
}

func mergeOfftopicSegments(segs []offtopicSegment) []offtopicSegment {
	if len(segs) <= 1 {
		return segs
	}
	slices.SortFunc(segs, func(a, b offtopicSegment) int {
		if a.Start < b.Start {
			return -1
		}
		if a.Start > b.Start {
			return 1
		}
		if a.End < b.End {
			return -1
		}
		if a.End > b.End {
			return 1
		}
		return 0
	})
	merged := []offtopicSegment{segs[0]}
	for _, s := range segs[1:] {
		last := &merged[len(merged)-1]
		if s.Start <= last.End {
			if s.End > last.End {
				last.End = s.End
			}
			continue
		}
		merged = append(merged, s)
	}
	return merged
}

// applyMidSongBreaks shifts studio-master lyric timestamps across non-music
// breaks/skits inserted inside a music video. Segments must be sorted in
// ascending video-time order.
func applyMidSongBreaks(lines []Line, segments []offtopicSegment) []Line {
	if len(lines) == 0 || len(segments) == 0 {
		return lines
	}
	out := make([]Line, len(lines))
	for i, l := range lines {
		nl := l
		if len(l.Words) > 0 {
			nl.Words = append([]Word(nil), l.Words...)
		}
		out[i] = nl
	}

	for _, seg := range segments {
		dur := seg.End - seg.Start
		if dur <= 0 {
			continue
		}
		for i := range out {
			l := &out[i]
			if l.Start >= seg.Start {
				l.Start += dur
				if l.End > 0 {
					l.End += dur
				}
				for j := range l.Words {
					l.Words[j].Start += dur
					if l.Words[j].End > 0 {
						l.Words[j].End += dur
					}
				}
			} else if l.End > seg.Start {
				l.End += dur
				for j := range l.Words {
					if l.Words[j].Start >= seg.Start {
						l.Words[j].Start += dur
						if l.Words[j].End > 0 {
							l.Words[j].End += dur
						}
					} else if l.Words[j].End > seg.Start {
						l.Words[j].End += dur
					}
				}
			}
		}
	}
	return out
}
