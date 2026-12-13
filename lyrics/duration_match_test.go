package lyrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSelectBestLRCLIBPrefersDurationAndOfficialVideo(t *testing.T) {
	results := []lrcResponse{
		{
			TrackName:    "Calvin Harris - My Way",
			ArtistName:   "Calvin Harris",
			Duration:     245,
			SyncedLyrics: "[00:00.24] Why wait to say? At least I did it my way\n[00:04.14] Lie awake",
		},
		{
			TrackName:    "My Way",
			ArtistName:   "Calvin Harris",
			Duration:     219,
			SyncedLyrics: "[00:00.10] Why wait to say\n[00:04.00] Lie awake",
		},
		{
			TrackName:    "Calvin Harris - My Way (Official Video)",
			ArtistName:   "Calvin Harris",
			Duration:     245,
			SyncedLyrics: "[00:16.60] Why wait to say\n[00:20.40] Lie awake",
		},
	}

	got := selectBestLRCLIB(results, trackMatchHint{
		rawArtist:   "Calvin Harris",
		rawTitle:    "Calvin Harris - My Way (Official Video)",
		cleanArtist: "Calvin Harris",
		cleanTitle:  "My Way",
		duration:    245 * time.Second,
	})
	if len(got) == 0 {
		t.Fatal("expected synced lines")
	}
	if got[0].Start != 16600*time.Millisecond {
		t.Fatalf("first line start = %v, want 16.6s (Official Video match)", got[0].Start)
	}
}

func TestSelectBestLRCLIBPrefersStudioDurationWhenNotVideo(t *testing.T) {
	results := []lrcResponse{
		{
			TrackName:    "Calvin Harris - My Way (Official Video)",
			ArtistName:   "Calvin Harris",
			Duration:     245,
			SyncedLyrics: "[00:16.60] Why wait to say\n[00:20.40] Lie awake",
		},
		{
			TrackName:    "My Way",
			ArtistName:   "Calvin Harris",
			Duration:     219,
			SyncedLyrics: "[00:00.10] Why wait to say\n[00:04.00] Lie awake",
		},
	}

	got := selectBestLRCLIB(results, trackMatchHint{
		rawArtist:   "Calvin Harris",
		rawTitle:    "My Way",
		cleanArtist: "Calvin Harris",
		cleanTitle:  "My Way",
		duration:    219 * time.Second,
	})
	if len(got) == 0 {
		t.Fatal("expected synced lines")
	}
	if got[0].Start != 100*time.Millisecond {
		t.Fatalf("first line start = %v, want 0.1s (studio version match)", got[0].Start)
	}
}

func TestParseTotalDuration(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"3:50.614", 3*time.Minute + 50614*time.Millisecond},
		{"3:39.160", 3*time.Minute + 39160*time.Millisecond},
		{"04:05", 4*time.Minute + 5*time.Second},
		{"1:02:03.5", time.Hour + 2*time.Minute + 3500*time.Millisecond},
		{"200", 200 * time.Second},
		{"", 0},
	}
	for _, tc := range cases {
		got := parseTotalDuration(tc.in)
		if got != tc.want {
			t.Errorf("parseTotalDuration(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestComputeAlignmentOffsetAndShiftLines(t *testing.T) {
	apple := []Line{
		{
			Start: 260 * time.Millisecond,
			End:   3800 * time.Millisecond,
			Text:  "Why wait to say? At least I did it my way",
			Words: []Word{
				{Start: 260 * time.Millisecond, End: 600 * time.Millisecond, Text: "Why "},
				{Start: 600 * time.Millisecond, End: 1100 * time.Millisecond, Text: "wait "},
			},
		},
		{
			Start: 4140 * time.Millisecond,
			End:   7900 * time.Millisecond,
			Text:  "Lie awake, two-faced, but in my heart I understand",
		},
	}
	ref := []Line{
		{Start: 16470 * time.Millisecond, Text: "Why wait to say? At least I did it my way"},
		{Start: 20350 * time.Millisecond, Text: "Lie awake, two-faced, but in my heart I understand"},
	}

	offset, ok := computeAlignmentOffset(apple, ref)
	if !ok {
		t.Fatal("expected alignment offset")
	}
	want := 16210 * time.Millisecond
	if offset != want {
		t.Fatalf("offset = %v, want %v", offset, want)
	}

	shifted := shiftLines(apple, offset)
	if shifted[0].Start != 16470*time.Millisecond {
		t.Fatalf("shifted[0].Start = %v, want 16.47s", shifted[0].Start)
	}
	if shifted[0].End != 20010*time.Millisecond {
		t.Fatalf("shifted[0].End = %v, want 20.01s", shifted[0].End)
	}
	if len(shifted[0].Words) != 2 || shifted[0].Words[0].Start != 16470*time.Millisecond || shifted[0].Words[0].End != 16810*time.Millisecond {
		t.Fatalf("shifted words = %+v", shifted[0].Words)
	}
}

func TestFetchLyricsPlusWordSyncAndVideoAlignment(t *testing.T) {
	lpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"type": "Word",
			"metadata": {
				"source": "Apple",
				"title": "My Way",
				"artist": "Calvin Harris",
				"totalDuration": "3:39.160"
			},
			"lyrics": [
				{
					"time": 260,
					"duration": 3540,
					"text": "Why wait to say? At least I did it my way",
					"syllabus": [
						{"time": 260, "duration": 340, "text": "Why "},
						{"time": 600, "duration": 500, "text": "wait "}
					]
				},
				{
					"time": 4140,
					"duration": 3760,
					"text": "Lie awake, two-faced, but in my heart I understand",
					"syllabus": [
						{"time": 4140, "duration": 400, "text": "Lie "},
						{"time": 4540, "duration": 600, "text": "awake, "}
					]
				}
			]
		}`))
	}))
	defer lpSrv.Close()

	lrcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[
			{
				"trackName": "Calvin Harris - My Way (Official Video)",
				"artistName": "Calvin Harris",
				"duration": 245,
				"syncedLyrics": "[00:16.47] Why wait to say? At least I did it my way\n[00:20.35] Lie awake, two-faced, but in my heart I understand"
			}
		]`))
	}))
	defer lrcSrv.Close()

	oldLP, oldLRC := lyricsPlusBaseURL, lrclibBaseURL
	lyricsPlusBaseURL = lpSrv.URL
	lrclibBaseURL = lrcSrv.URL
	defer func() {
		lyricsPlusBaseURL = oldLP
		lrclibBaseURL = oldLRC
	}()

	lines, err := LookupWithDuration(context.Background(), "", "Calvin Harris", "Calvin Harris - My Way (Official Video)", 245*time.Second)
	if err != nil {
		t.Fatalf("LookupWithDuration error: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	if lines[0].Start != 16470*time.Millisecond {
		t.Fatalf("line[0].Start = %v, want 16.47s", lines[0].Start)
	}
	if len(lines[0].Words) != 2 || lines[0].Words[0].Start != 16470*time.Millisecond {
		t.Fatalf("line[0].Words = %+v", lines[0].Words)
	}
}

func TestComputeAlignmentOffsetMonotonicAcrossRepeatedChorus(t *testing.T) {
	apple := []Line{
		{Start: 742 * time.Millisecond, Text: "I feel so close to you right now, it's a force field"},
		{Start: 8218 * time.Millisecond, Text: "I wear my heart upon my sleeve, like a big deal"},
		{Start: 15734 * time.Millisecond, Text: "Your love pours down on me, surrounds me like a waterfall"},
		{Start: 23258 * time.Millisecond, Text: "And there's no stopping us right now"},
		{Start: 75721 * time.Millisecond, Text: "I feel so close to you right now, it's a force field"},
		{Start: 83233 * time.Millisecond, Text: "I wear my heart upon my sleeve, like a big deal"},
	}
	ref := []Line{
		{Start: 42550 * time.Millisecond, Text: "I feel so close to you right now, it's a force field"},
		{Start: 49960 * time.Millisecond, Text: "I wear my heart upon my sleeve like a big deal"},
		{Start: 57400 * time.Millisecond, Text: "Your love pours down on me"},
		{Start: 60470 * time.Millisecond, Text: "Surrounds me like a waterfall"},
		{Start: 64830 * time.Millisecond, Text: "And there's no stopping us right now"},
		{Start: 117870 * time.Millisecond, Text: "I feel so close to you right now, it's a force field"},
		{Start: 125050 * time.Millisecond, Text: "I wear my heart upon my sleeve like a big deal"},
	}

	offset, ok := computeAlignmentOffset(apple, ref)
	if !ok {
		t.Fatal("expected monotonic alignment offset across repeated chorus")
	}
	if offset < 41*time.Second || offset > 42500*time.Millisecond {
		t.Fatalf("offset = %v, want ~41.8s", offset)
	}
}

func TestComputeAlignmentOffsetPrefixOnlyOnSplitLines(t *testing.T) {
	apple := []Line{
		{Start: 17095 * time.Millisecond, Text: "'Cause you're a sky"},
		{Start: 19031 * time.Millisecond, Text: "'Cause you're a sky full of stars"},
		{Start: 24824 * time.Millisecond, Text: "I'm gonna give you my heart"},
		{Start: 32524 * time.Millisecond, Text: "'Cause you're a sky"},
	}
	ref := []Line{
		{Start: 16600 * time.Millisecond, Text: "'Cause you're a sky, 'cause you're a sky full of stars"},
		{Start: 24830 * time.Millisecond, Text: "I'm gonna give you my heart"},
		{Start: 32570 * time.Millisecond, Text: "'Cause you're a sky, 'cause you're a sky full of stars"},
	}

	offset, ok := computeAlignmentOffset(apple, ref)
	if !ok {
		t.Fatal("expected offset")
	}
	if offset < -time.Second || offset > time.Second {
		t.Fatalf("offset = %v, want ~0s (within deadband)", offset)
	}
}

func TestExtractYouTubeVideoID(t *testing.T) {
	cases := map[string]string{
		"https://music.youtube.com/watch?v=AVRZXmg_iFE":                "AVRZXmg_iFE",
		"https://www.youtube.com/watch?list=PL123&v=b4Bj7Zb-YD4&t=12s": "b4Bj7Zb-YD4",
		"https://youtu.be/dGghkjpNCQ8?si=abc":                          "dGghkjpNCQ8",
		"/home/user/music/song.mp3":                                    "",
	}
	for in, want := range cases {
		if got := extractYouTubeVideoID(in); got != want {
			t.Errorf("extractYouTubeVideoID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLookupForTrackAppliesSponsorBlockMidSongBreak(t *testing.T) {
	lpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{
			"type": "Line",
			"metadata": {
				"source": "Apple",
				"title": "on & on",
				"artist": "piri & tommy",
				"totalDuration": "2:19.760"
			},
			"lyrics": [
				{"time": 11494, "duration": 2380, "text": "Big night, lost my weed but the beat goes"},
				{"time": 97233, "duration": 11015, "text": "On, on, on, on, on, on, on, on"},
				{"time": 110829, "duration": 2328, "text": "Big night, lost my weed but the beat goes"},
				{"time": 121794, "duration": 2774, "text": "Good vibes seem to be in the air now"}
			]
		}`))
	}))
	defer lpSrv.Close()

	lrcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`))
	}))
	defer lrcSrv.Close()

	sbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[
			{"category": "music_offtopic", "segment": [99.6, 105.9]},
			{"category": "music_offtopic", "segment": [143.103, 159.021]}
		]`))
	}))
	defer sbSrv.Close()

	oldLP, oldLRC, oldSB := lyricsPlusBaseURL, lrclibBaseURL, sponsorBlockBaseURL
	lyricsPlusBaseURL = lpSrv.URL
	lrclibBaseURL = lrcSrv.URL
	sponsorBlockBaseURL = sbSrv.URL
	defer func() {
		lyricsPlusBaseURL = oldLP
		lrclibBaseURL = oldLRC
		sponsorBlockBaseURL = oldSB
	}()

	lines, err := LookupForTrack(
		context.Background(),
		"",
		"piri & tommy",
		"piri & tommy - on & on (official video)",
		"https://music.youtube.com/watch?v=AVRZXmg_iFE",
		159*time.Second,
	)
	if err != nil {
		t.Fatalf("LookupForTrack error: %v", err)
	}
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4", len(lines))
	}
	// Line 0 (before break) must be untouched.
	if lines[0].Start != 11494*time.Millisecond {
		t.Fatalf("lines[0].Start = %v, want 11.494s", lines[0].Start)
	}
	// Line 1 (straddling 99.6s) keeps Start=97.233s and extends End by +6.3s.
	if lines[1].Start != 97233*time.Millisecond {
		t.Fatalf("lines[1].Start = %v, want 97.233s", lines[1].Start)
	}
	if lines[1].End != (108248+6300)*time.Millisecond {
		t.Fatalf("lines[1].End = %v, want 114.548s", lines[1].End)
	}
	// Lines 2 & 3 (after 99.6s break) must shift forward by +6.3s (not by the outro!).
	if lines[2].Start != (110829+6300)*time.Millisecond {
		t.Fatalf("lines[2].Start = %v, want 117.129s", lines[2].Start)
	}
	if lines[3].Start != (121794+6300)*time.Millisecond {
		t.Fatalf("lines[3].Start = %v, want 128.094s", lines[3].Start)
	}
}
