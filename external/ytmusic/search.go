package ytmusic

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bjarneo/cliamp/playlist"
	"github.com/bjarneo/cliamp/provider"
	"github.com/bjarneo/cliamp/resolve"
)

var (
	_ provider.Searcher         = (*YouTubeMusicProvider)(nil)
	_ provider.Searcher         = (*YouTubeProvider)(nil)
	_ provider.Searcher         = (*YouTubeAllProvider)(nil)
	_ provider.AlbumTrackLoader = (*YouTubeMusicProvider)(nil)
	_ provider.AlbumTrackLoader = (*YouTubeProvider)(nil)
	_ provider.AlbumTrackLoader = (*YouTubeAllProvider)(nil)
	_ provider.AlbumTrackLoader = (*CookieProvider)(nil)
)

const (
	defaultSearchTrackLimit    = 30
	defaultSearchPlaylistLimit = 10
	searchPlaylistExpandLimit  = 100
)

// searchYouTube fetches YouTube playlists and videos in parallel via yt-dlp.
// Playlists are returned first as expandable playlist placeholders, followed by
// individual tracks. If playlist search fails while tracks succeed, track
// results are still returned.
func searchYouTube(ctx context.Context, query string, limit int, browser string, isMusic bool) ([]playlist.Track, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultSearchTrackLimit
	}
	plLimit := min(defaultSearchPlaylistLimit, max(5, limit/3))

	var (
		wg        sync.WaitGroup
		tracks    []playlist.Track
		trackErr  error
		playlists []resolve.YouTubePlaylistResult
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		tracks, trackErr = resolve.ResolveYTDLBatchContext(ctx, fmt.Sprintf("ytsearch%d:%s", limit, q), 0, 0, browser)
	}()
	go func() {
		defer wg.Done()
		pls, err := resolve.SearchYouTubePlaylistsContext(ctx, q, plLimit, browser)
		if err == nil {
			playlists = pls
		}
	}()
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if trackErr != nil && len(playlists) == 0 {
		return nil, fmt.Errorf("ytmusic: search tracks: %w", trackErr)
	}

	out := make([]playlist.Track, 0, len(playlists)+len(tracks))
	for _, pl := range playlists {
		out = append(out, playlist.Track{
			Path:   formatPlaylistURL(pl.ID, isMusic),
			Title:  pl.Title,
			Artist: cleanChannelName(pl.Channel),
			ProviderMeta: map[string]string{
				playlist.MetaKind:    playlist.MetaKindPlaylist,
				playlist.MetaAlbumID: pl.ID,
			},
		})
	}
	for i := range tracks {
		if isMusic && strings.HasPrefix(tracks[i].Path, "https://www.youtube.com/watch?v=") {
			tracks[i].Path = "https://music.youtube.com/watch?v=" + strings.TrimPrefix(tracks[i].Path, "https://www.youtube.com/watch?v=")
		}
	}
	out = append(out, tracks...)
	return out, nil
}

// expandYouTubePlaylist resolves tracks for a YouTube/YouTube Music playlist ID
// returned by search.
func expandYouTubePlaylist(playlistID, browser string, isMusic bool) ([]playlist.Track, error) {
	id := strings.TrimSpace(playlistID)
	if id == "" {
		return nil, fmt.Errorf("ytmusic: empty playlist id")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	target := formatPlaylistURL(id, isMusic)
	tracks, _, err := resolve.ResolveYTDLBatchPageContext(ctx, target, 0, searchPlaylistExpandLimit, browser)
	if err != nil {
		return nil, fmt.Errorf("ytmusic: load playlist tracks: %w", err)
	}
	return tracks, nil
}

// SearchTracks implements provider.Searcher for YouTubeMusicProvider.
func (p *YouTubeMusicProvider) SearchTracks(ctx context.Context, query string, limit int) ([]playlist.Track, error) {
	return searchYouTube(ctx, query, limit, "", true)
}

// AlbumTracks implements provider.AlbumTrackLoader for YouTubeMusicProvider so
// playlist placeholders from SearchTracks expand into their tracks.
func (p *YouTubeMusicProvider) AlbumTracks(playlistID string) ([]playlist.Track, error) {
	return expandYouTubePlaylist(playlistID, "", true)
}

// SearchTracks implements provider.Searcher for YouTubeProvider.
func (p *YouTubeProvider) SearchTracks(ctx context.Context, query string, limit int) ([]playlist.Track, error) {
	return searchYouTube(ctx, query, limit, "", false)
}

// AlbumTracks implements provider.AlbumTrackLoader for YouTubeProvider.
func (p *YouTubeProvider) AlbumTracks(playlistID string) ([]playlist.Track, error) {
	return expandYouTubePlaylist(playlistID, "", false)
}

// SearchTracks implements provider.Searcher for YouTubeAllProvider.
func (p *YouTubeAllProvider) SearchTracks(ctx context.Context, query string, limit int) ([]playlist.Track, error) {
	return searchYouTube(ctx, query, limit, "", true)
}

// AlbumTracks implements provider.AlbumTrackLoader for YouTubeAllProvider.
func (p *YouTubeAllProvider) AlbumTracks(playlistID string) ([]playlist.Track, error) {
	return expandYouTubePlaylist(playlistID, "", true)
}

// AlbumTracks implements provider.AlbumTrackLoader for CookieProvider.
func (p *CookieProvider) AlbumTracks(playlistID string) ([]playlist.Track, error) {
	return expandYouTubePlaylist(playlistID, p.base.browser, p.kind == KindMusic)
}
