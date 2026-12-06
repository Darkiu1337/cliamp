package model

import (
	"context"
	"testing"

	"github.com/bjarneo/cliamp/playlist"
	"github.com/bjarneo/cliamp/provider"
)

type stubRelaterProvider struct {
	tracks []playlist.Track
}

func (s *stubRelaterProvider) Name() string                                { return "StubRelater" }
func (s *stubRelaterProvider) Playlists() ([]playlist.PlaylistInfo, error) { return nil, nil }
func (s *stubRelaterProvider) Tracks(string) ([]playlist.Track, error)     { return nil, nil }
func (s *stubRelaterProvider) CanRelate(t playlist.Track) bool {
	return playlist.IsYouTubeURL(t.Path) || playlist.IsYouTubeMusicURL(t.Path)
}
func (s *stubRelaterProvider) RelatedTracks(_ context.Context, _ playlist.Track, n int) ([]playlist.Track, error) {
	if len(s.tracks) > n {
		return s.tracks[:n], nil
	}
	return s.tracks, nil
}

func TestDedupeRelatedTracksNormalizesYouTubeIDs(t *testing.T) {
	existing := []playlist.Track{
		{Path: "https://music.youtube.com/watch?v=dQw4w9WgXcQ", Title: "Song A"},
	}
	incoming := []playlist.Track{
		{Path: "https://www.youtube.com/watch?v=dQw4w9WgXcQ", Title: "Song A dup"},
		{Path: "https://youtu.be/dQw4w9WgXcQ", Title: "Song A dup 2"},
		{Path: "https://music.youtube.com/watch?v=abcdefghijk", Title: "Song B"},
		{Path: "https://www.youtube.com/watch?v=abcdefghijk", Title: "Song B dup"},
	}
	got := dedupeRelatedTracks(existing, incoming)
	if len(got) != 1 || got[0].Title != "Song B" {
		t.Fatalf("dedupeRelatedTracks() = %+v, want only Song B", got)
	}
}

func TestAddSimilarTracksAndAutoplay(t *testing.T) {
	rel := &stubRelaterProvider{
		tracks: []playlist.Track{
			{Path: "https://music.youtube.com/watch?v=11111111111", Title: "Similar 1"},
			{Path: "https://music.youtube.com/watch?v=22222222222", Title: "Similar 2"},
		},
	}
	m := newHeadlessModel(t, &headlessEngine{}, []provider.Entry{{Key: "ytmusic", Name: rel.Name(), Provider: rel}},
		playlist.Track{Path: "https://music.youtube.com/watch?v=dQw4w9WgXcQ", Title: "Seed"},
	)
	m.playlist.SetIndex(0)
	m.plCursor = 0
	m.focus = focusPlaylist

	cmd := m.addSimilarTracks()
	if cmd == nil {
		t.Fatal("addSimilarTracks() returned nil cmd")
	}
	msg := cmd()
	m.handleRelatedTracksLoaded(msg.(relatedTracksLoadedMsg))
	if m.playlist.Len() != 3 {
		t.Fatalf("playlist.Len() = %d, want 3", m.playlist.Len())
	}

	// Autoplay is enabled by default; toggling turns it off then back on.
	if !m.autoplay {
		t.Fatal("autoplay = false by default, want true")
	}
	m.toggleAutoplay()
	if m.autoplay {
		t.Fatal("autoplay = true after first toggle, want false")
	}
	m.toggleAutoplay()
	if !m.autoplay {
		t.Fatal("autoplay = false after second toggle, want true")
	}
}

func TestSearchOverlaySectionPlaylists(t *testing.T) {
	pl := playlist.Track{
		Title: "Lofi Beats",
		ProviderMeta: map[string]string{
			playlist.MetaKind:    playlist.MetaKindPlaylist,
			playlist.MetaAlbumID: "PL12345",
		},
	}
	if !pl.IsPlaylist() || !pl.IsExpandable() || pl.AlbumID() != "PL12345" {
		t.Fatalf("playlist placeholder metadata not recognized: %+v", pl)
	}
	if got := searchOverlaySection(pl); got != "Playlists" {
		t.Fatalf("searchOverlaySection(playlist) = %q, want Playlists", got)
	}
}

func TestKeymapOpenStartsSearchWithAccentInsensitiveMatch(t *testing.T) {
	m := newHeadlessModel(t, &headlessEngine{}, nil)
	m.openKeymap()
	if !m.keymap.visible || !m.keymap.filtering {
		t.Fatalf("openKeymap() visible=%v filtering=%v, want true/true", m.keymap.visible, m.keymap.filtering)
	}
	m.keymap.filter = "musica"
	m.updateKeymapFilter()
	if m.keymapCount() == 0 {
		t.Fatal("updateKeymapFilter(\"musica\") returned 0 matches, want accent-insensitive match for \"música\"")
	}
}
