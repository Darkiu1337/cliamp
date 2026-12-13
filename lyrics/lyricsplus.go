package lyrics

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bjarneo/cliamp/internal/httpclient"
)

const defaultLRCLIBBaseURL = "https://lrclib.net"

// lyricsPlusBaseURL is the LyricsPlus (Apple Music / Musixmatch word-synced)
// API endpoint. Tests may point it at a local httptest server or clear it.
var lyricsPlusBaseURL = "https://lyricsplus.binimum.org"

type lyricsPlusResponse struct {
	Type     string `json:"type"`
	Metadata struct {
		Source        string `json:"source"`
		Title         string `json:"title"`
		Artist        string `json:"artist"`
		TotalDuration string `json:"totalDuration"`
	} `json:"metadata"`
	Lyrics []struct {
		Time     int64  `json:"time"`
		Duration int64  `json:"duration"`
		Text     string `json:"text"`
		Syllabus []struct {
			Time     int64  `json:"time"`
			Duration int64  `json:"duration"`
			Text     string `json:"text"`
		} `json:"syllabus"`
	} `json:"lyrics"`
}

func parseTotalDuration(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	// Formats: "3:50.614", "03:50", or bare seconds "230.6".
	parts := strings.Split(raw, ":")
	switch len(parts) {
	case 1:
		secs, err := strconv.ParseFloat(parts[0], 64)
		if err != nil || secs <= 0 {
			return 0
		}
		return time.Duration(secs * float64(time.Second))
	case 2:
		mins, err1 := strconv.Atoi(parts[0])
		secs, err2 := strconv.ParseFloat(parts[1], 64)
		if err1 != nil || err2 != nil || mins < 0 || secs < 0 {
			return 0
		}
		return time.Duration(mins)*time.Minute + time.Duration(secs*float64(time.Second))
	case 3:
		hrs, err1 := strconv.Atoi(parts[0])
		mins, err2 := strconv.Atoi(parts[1])
		secs, err3 := strconv.ParseFloat(parts[2], 64)
		if err1 != nil || err2 != nil || err3 != nil || hrs < 0 || mins < 0 || secs < 0 {
			return 0
		}
		return time.Duration(hrs)*time.Hour + time.Duration(mins)*time.Minute + time.Duration(secs*float64(time.Second))
	default:
		return 0
	}
}

func normalizeCompare(s string) string {
	s = strings.ToLower(cleanQuery(s))
	var b strings.Builder
	lastSpace := true
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func tokensOverlap(a, b string) bool {
	na := normalizeCompare(a)
	nb := normalizeCompare(b)
	if na == "" || nb == "" {
		return true
	}
	if strings.Contains(na, nb) || strings.Contains(nb, na) {
		return true
	}
	ta := strings.Fields(na)
	tb := strings.Fields(nb)
	set := make(map[string]bool, len(tb))
	for _, w := range tb {
		if len(w) >= 2 {
			set[w] = true
		}
	}
	matched := 0
	total := 0
	for _, w := range ta {
		if len(w) < 2 {
			continue
		}
		total++
		if set[w] {
			matched++
		}
	}
	if total == 0 {
		return true
	}
	return float64(matched)/float64(total) >= 0.5
}

// fetchLyricsPlus fetches studio-grade (Apple Music / Musixmatch word-synced)
// lyrics and returns the lines along with the master track's duration.
func fetchLyricsPlus(ctx context.Context, hint trackMatchHint) ([]Line, time.Duration, error) {
	if lyricsPlusBaseURL == "" {
		return nil, 0, ErrNotFound
	}
	// Keep offline unit tests that mock lrclibBaseURL hermetic unless they also
	// explicitly point lyricsPlusBaseURL at a local test server.
	if lrclibBaseURL != defaultLRCLIBBaseURL && strings.HasPrefix(lyricsPlusBaseURL, "https://lyricsplus.") {
		return nil, 0, ErrNotFound
	}

	title := strings.TrimSpace(hint.cleanTitle)
	artist := strings.TrimSpace(hint.cleanArtist)
	if title == "" {
		return nil, 0, ErrNotFound
	}

	q := url.Values{}
	q.Set("title", title)
	if artist != "" {
		q.Set("artist", artist)
	}
	if hint.duration > 0 {
		q.Set("duration", strconv.Itoa(int(math.Round(hint.duration.Seconds()))))
	}
	q.Set("source", "apple,lyricsplus,musixmatch-word,musixmatch,spotify")

	reqURL := lyricsPlusBaseURL + "/v2/lyrics/get?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, 0, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("lyricsplus: %s", resp.Status)
	}

	var payload lyricsPlusResponse
	if err := httpclient.ReadJSON(resp.Body, maxResponseBody, &payload); err != nil {
		return nil, 0, err
	}
	if len(payload.Lyrics) == 0 {
		return nil, 0, ErrNotFound
	}

	// Guard against unrelated fuzzy matches when metadata is returned.
	if payload.Metadata.Title != "" && !tokensOverlap(title, payload.Metadata.Title) {
		return nil, 0, ErrNotFound
	}
	if artist != "" && payload.Metadata.Artist != "" && !tokensOverlap(artist, payload.Metadata.Artist) {
		return nil, 0, ErrNotFound
	}

	lines := make([]Line, 0, len(payload.Lyrics))
	for _, entry := range payload.Lyrics {
		text := strings.TrimSpace(entry.Text)
		if text == "" {
			continue
		}
		start := time.Duration(entry.Time) * time.Millisecond
		var end time.Duration
		if entry.Duration > 0 {
			end = start + time.Duration(entry.Duration)*time.Millisecond
		}
		var words []Word
		if len(entry.Syllabus) > 0 {
			words = make([]Word, 0, len(entry.Syllabus))
			for _, s := range entry.Syllabus {
				if s.Text == "" {
					continue
				}
				ws := time.Duration(s.Time) * time.Millisecond
				we := ws
				if s.Duration > 0 {
					we = ws + time.Duration(s.Duration)*time.Millisecond
				}
				words = append(words, Word{
					Start: ws,
					End:   we,
					Text:  s.Text,
				})
			}
		}
		lines = append(lines, Line{
			Start: start,
			End:   end,
			Text:  text,
			Words: words,
		})
	}
	if len(lines) == 0 {
		return nil, 0, ErrNotFound
	}
	masterDur := parseTotalDuration(payload.Metadata.TotalDuration)
	return lines, masterDur, nil
}

// shiftLines translates every line and word timestamp by offset.
func shiftLines(lines []Line, offset time.Duration) []Line {
	if offset == 0 {
		return lines
	}
	out := make([]Line, len(lines))
	for i, l := range lines {
		nl := l
		nl.Start = max(0, l.Start+offset)
		if l.End > 0 {
			nl.End = max(nl.Start, l.End+offset)
		}
		if len(l.Words) > 0 {
			nl.Words = make([]Word, len(l.Words))
			for j, w := range l.Words {
				nw := w
				nw.Start = max(0, w.Start+offset)
				if w.End > 0 {
					nw.End = max(nw.Start, w.End+offset)
				}
				nl.Words[j] = nw
			}
		}
		out[i] = nl
	}
	return out
}

// computeAlignmentOffset compares matching lines monotonically between
// studio-master lyrics (appleLines) and an exact-duration video LRC (refLines),
// returning the median timestamp shift (ref - apple) when a consistent shift
// exists. Only exact or prefix-aligned line matches are used so the second half
// of a split line never aligns against the start of a combined line.
func computeAlignmentOffset(appleLines, refLines []Line) (time.Duration, bool) {
	if len(appleLines) == 0 || len(refLines) == 0 {
		return 0, false
	}
	var deltas []time.Duration
	maxCheck := min(14, len(appleLines))
	refCursor := 0
	for i := 0; i < maxCheck && refCursor < len(refLines); i++ {
		na := normalizeCompare(appleLines[i].Text)
		if len(na) < 6 {
			continue
		}
		windowEnd := min(len(refLines), refCursor+6)
		for j := refCursor; j < windowEnd; j++ {
			nr := normalizeCompare(refLines[j].Text)
			if len(nr) < 6 {
				continue
			}
			if na == nr || strings.HasPrefix(na, nr) || strings.HasPrefix(nr, na) {
				deltas = append(deltas, refLines[j].Start-appleLines[i].Start)
				refCursor = j + 1
				break
			}
		}
	}
	if len(deltas) == 0 || (len(appleLines) >= 2 && len(deltas) < 2) {
		return 0, false
	}
	slices.Sort(deltas)
	median := deltas[len(deltas)/2]
	// Ensure the matched lines agree on a consistent shift rather than random noise.
	consistent := 0
	for _, d := range deltas {
		if math.Abs((d - median).Seconds()) <= 2.0 {
			consistent++
		}
	}
	if consistent*2 < len(deltas) {
		return 0, false
	}
	return median, true
}
