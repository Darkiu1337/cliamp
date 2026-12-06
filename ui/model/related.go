package model

import (
	"context"
	"net/url"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/bjarneo/cliamp/playlist"
	"github.com/bjarneo/cliamp/provider"
	"github.com/bjarneo/cliamp/resolve"
)

const (
	manualRelatedCount   = 12
	autoplayRelatedCount = 10
	relatedLookupTimeout = 30 * time.Second
)

type relatedTracksLoadedMsg struct {
	tracks        []playlist.Track
	seedTitle     string
	err           error
	gen           uint64
	manual        bool
	playWhenReady bool
}

// relaterFor returns the provider.Relater capable of finding songs similar to
// track, checking registered providers first and falling back to YouTubeRelater.
func (m *Model) relaterFor(track playlist.Track) provider.Relater {
	for _, e := range m.providers {
		if r, ok := e.Provider.(provider.Relater); ok && r.CanRelate(track) {
			return r
		}
	}
	var yt resolve.YouTubeRelater
	if yt.CanRelate(track) {
		return yt
	}
	return nil
}

// addSimilarTracks fetches songs related to the selected (or currently playing)
// track and appends them to the playlist.
func (m *Model) addSimilarTracks() tea.Cmd {
	if m.relatedInFlight {
		m.status.Activity("Já buscando músicas parecidas...", statusTTLShort)
		return nil
	}

	var seed playlist.Track
	var rel provider.Relater
	if m.focus == focusPlaylist && m.plCursor >= 0 && m.plCursor < m.playlist.Len() {
		if t, ok := m.playlist.Track(m.plCursor); ok {
			if r := m.relaterFor(t); r != nil {
				seed, rel = t, r
			}
		}
	}
	if rel == nil {
		if cur, idx := m.currentPlaybackTrack(); idx >= 0 {
			if r := m.relaterFor(cur); r != nil {
				seed, rel = cur, r
			}
		}
	}
	if rel == nil {
		m.status.Warning("Nenhuma música do YouTube/Spotify selecionada para buscar parecidas.", statusTTLDefault)
		return nil
	}

	m.relatedInFlight = true
	gen := nextRequest(&m.requests.related)
	m.status.Activityf(statusTTLLong, "Buscando músicas parecidas com %s...", seed.DisplayName())
	return fetchRelatedTracksCmd(rel, seed, manualRelatedCount, gen, true, false)
}

// toggleAutoplay toggles YouTube Music-style automatic addition of similar
// songs when reaching the end of the queue.
func (m *Model) toggleAutoplay() tea.Cmd {
	m.autoplay = !m.autoplay
	if !m.autoplay {
		nextRequest(&m.requests.related)
		m.relatedInFlight = false
		m.status.Show("Autoplay: DESLIGADO", statusTTLDefault)
		return nil
	}
	m.status.Success("Autoplay: LIGADO (adiciona músicas parecidas automaticamente)", statusTTLDefault)
	if cur, idx := m.currentPlaybackTrack(); idx >= 0 {
		return m.maybeAutoplaySimilar(cur, false)
	}
	return nil
}

// maybeAutoplaySimilar triggers a background fetch of similar songs when
// Autoplay is enabled and the queue has no upcoming track after the current one.
func (m *Model) maybeAutoplaySimilar(seed playlist.Track, playWhenReady bool) tea.Cmd {
	if !m.autoplay || m.relatedInFlight {
		return nil
	}
	if !playWhenReady && m.playlist.HasNext() {
		return nil
	}
	rel := m.relaterFor(seed)
	if rel == nil {
		return nil
	}
	m.relatedInFlight = true
	gen := nextRequest(&m.requests.related)
	if playWhenReady {
		m.status.Activityf(statusTTLLong, "Autoplay: buscando músicas parecidas...")
	}
	return fetchRelatedTracksCmd(rel, seed, autoplayRelatedCount, gen, false, playWhenReady)
}

func fetchRelatedTracksCmd(rel provider.Relater, seed playlist.Track, n int, gen uint64, manual, playWhenReady bool) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), relatedLookupTimeout)
		defer cancel()
		tracks, err := rel.RelatedTracks(ctx, seed, n)
		return relatedTracksLoadedMsg{
			tracks:        tracks,
			seedTitle:     seed.DisplayName(),
			err:           err,
			gen:           gen,
			manual:        manual,
			playWhenReady: playWhenReady,
		}
	}
}

func (m *Model) handleRelatedTracksLoaded(msg relatedTracksLoadedMsg) tea.Cmd {
	if msg.gen != m.requests.related {
		return nil
	}
	m.relatedInFlight = false
	if msg.err != nil {
		if msg.manual || msg.playWhenReady {
			m.status.Errorf(statusTTLDefault, "Falha ao buscar músicas parecidas: %s", msg.err)
		}
		return nil
	}

	fresh := dedupeRelatedTracks(m.playlist.Tracks(), msg.tracks)
	if len(fresh) == 0 {
		if msg.manual {
			m.status.Warning("Nenhuma nova música parecida encontrada.", statusTTLDefault)
		}
		return nil
	}

	firstIdx := m.appendTracks(fresh...)
	if msg.manual {
		m.status.Successf(statusTTLMedium, "Adicionadas %d músicas parecidas", len(fresh))
	} else {
		m.status.Showf(statusTTLMedium, "Autoplay: adicionadas %d músicas parecidas", len(fresh))
	}

	if msg.playWhenReady && m.idleForNewTrack() {
		m.playlist.SetIndex(firstIdx)
		m.plCursor = firstIdx
		m.adjustScroll()
		return m.playCurrentTrack()
	}
	return m.rearmStalePreload()
}

func dedupeRelatedTracks(existing, incoming []playlist.Track) []playlist.Track {
	seen := make(map[string]struct{}, len(existing)+len(incoming))
	for _, t := range existing {
		seen[relatedTrackKey(t.Path)] = struct{}{}
	}
	out := make([]playlist.Track, 0, len(incoming))
	for _, t := range incoming {
		key := relatedTrackKey(t.Path)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, t)
	}
	return out
}

// relatedTrackKey normalizes YouTube/YouTube Music URLs to their video ID so
// www.youtube.com and music.youtube.com links to the same song deduplicate.
func relatedTrackKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if playlist.IsYouTubeURL(raw) || playlist.IsYouTubeMusicURL(raw) {
		if u, err := url.Parse(raw); err == nil {
			if v := u.Query().Get("v"); len(v) == 11 {
				return "yt:" + v
			}
			segs := strings.Split(strings.Trim(u.Path, "/"), "/")
			if strings.EqualFold(strings.TrimPrefix(u.Hostname(), "www."), "youtu.be") && len(segs) > 0 && len(segs[0]) == 11 {
				return "yt:" + segs[0]
			}
		}
	}
	return raw
}
