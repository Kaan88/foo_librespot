package spotifyx

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	librespot "github.com/devgianlu/go-librespot"
	playlist4pb "github.com/devgianlu/go-librespot/proto/spotify/playlist4"
	"github.com/devgianlu/go-librespot/spclient"
	"google.golang.org/protobuf/proto"

	"foo_librespot/bridge/internal/spotifyuri"
)

const (
	// maxPlaylistNameBytes bounds a new playlist name.
	maxPlaylistNameBytes = 1000
	// maxPlaylistRemovals bounds one playlist_remove request.
	maxPlaylistRemovals = 500
)

// PlaylistItemRef is one item to remove from a playlist: the track URI the
// client saw at that position.
type PlaylistItemRef struct {
	URI   string
	Index int
}

// PlaylistCreateResult is the outcome of PlaylistCreate.
type PlaylistCreateResult struct {
	// Playlist is the new item (set when a playlist was created).
	Playlist Item
	// Revision is the new playlist's revision (hex).
	Revision string
	// Requests is set for a dry run (the create request; the rootlist entry can
	// only be built once Spotify assigned the playlist id).
	Requests []*PlaylistRequest
}

// playlistName validates and trims a playlist name.
func playlistName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", badInputf("name must not be empty")
	}
	if len(name) > maxPlaylistNameBytes {
		return "", badInputf("name must be at most %d bytes", maxPlaylistNameBytes)
	}
	return name, nil
}

// playlistRef parses a playlist URI and returns its base62 id.
func playlistRef(raw string) (librespot.SpotifyId, string, error) {
	ref, err := spotifyuri.Parse(raw)
	if err != nil {
		return librespot.SpotifyId{}, "", badInputf("%v", err)
	}
	if ref.Kind != spotifyuri.KindPlaylist {
		return librespot.SpotifyId{}, "", badInputf("%q is not a playlist", raw)
	}
	id, err := librespot.SpotifyIdFromUri(ref.URI)
	if err != nil {
		return librespot.SpotifyId{}, "", badInputf("%v", err)
	}
	return *id, ref.ID, nil
}

// playlistItemRefs validates the items of a playlist_remove request.
func playlistItemRefs(raw []PlaylistItemRef) ([]PlaylistItemRef, error) {
	if len(raw) == 0 {
		return nil, badInputf("items must not be empty")
	}
	if len(raw) > maxPlaylistRemovals {
		return nil, badInputf("at most %d items per request", maxPlaylistRemovals)
	}
	out := make([]PlaylistItemRef, len(raw))
	seen := make(map[int]bool, len(raw))
	for i, item := range raw {
		ref, err := spotifyuri.Parse(item.URI)
		if err != nil || ref.Kind != spotifyuri.KindTrack {
			return nil, badInputf("%q is not a track", item.URI)
		}
		if item.Index < 0 {
			return nil, badInputf("items[%d].index must not be negative", i)
		}
		if seen[item.Index] {
			return nil, badInputf("items[%d].index %d is given twice", i, item.Index)
		}
		seen[item.Index] = true
		out[i] = PlaylistItemRef{URI: ref.URI, Index: item.Index}
	}
	return out, nil
}

// tracksMD5 is the hex MD5 of a track list, every URI followed by a newline:
// what a client sends as tracks_md5 to say which copy its positions are in.
func tracksMD5(uris []string) string {
	h := md5.New()
	for _, uri := range uris {
		_, _ = h.Write([]byte(uri))
		_, _ = h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// countTracks counts uri among the entries at positions tracks.
func countTracks(contents []string, tracks []int, uri string) int {
	n := 0
	for _, i := range tracks {
		if contents[i] == uri {
			n++
		}
	}
	return n
}

// validateRemoval checks every item against the playlist's current contents
// and returns the positions to remove, highest first. copyMD5 is the
// tracks_md5 of the client's copy (playlist_remove_checked); nil for
// playlist_remove.
//   - nil (playlist_remove, as in v0.4.2): index is a position in the
//     playlist; an item not there is taken where its URI appears exactly
//     once.
//   - set: it must be the MD5 of the playlist's spotify:track: entries. The
//     copy then holds exactly those (it leaves out what it cannot play, such
//     as episodes), and index is a position among them; the URI must be
//     there. A copy that differs is refused as a whole: its positions say
//     nothing, and even a URI now in the playlist once may be the occurrence
//     the user meant to keep (the selected one may be gone already). A URI
//     that is there more than once also needs copyRev, the revision the copy
//     was synced at, to be currentRev: entries can move (an episode between
//     two copies of a track) without changing the order of the tracks.
//
// Anything else is refused rather than remove the wrong track.
func validateRemoval(contents []string, items []PlaylistItemRef, copyMD5, copyRev *string, currentRev string) ([]int, error) {
	positions := make(map[string][]int)
	var tracks []int // positions of the spotify:track: entries
	trackURIs := make([]string, 0, len(contents))
	for i, uri := range contents {
		positions[uri] = append(positions[uri], i)
		if strings.HasPrefix(uri, "spotify:track:") {
			tracks = append(tracks, i)
			trackURIs = append(trackURIs, uri)
		}
	}
	if copyMD5 != nil && !strings.EqualFold(*copyMD5, tracksMD5(trackURIs)) {
		return nil, badInputf("the playlist changed on Spotify since it was synced; sync it and try again")
	}
	current := copyMD5 != nil
	sameRevision := copyRev != nil && *copyRev != "" && strings.EqualFold(*copyRev, currentRev)
	taken := make(map[int]bool, len(items))
	indices := make([]int, 0, len(items))
	for _, item := range items {
		idx := -1
		switch {
		case current:
			if item.Index >= len(tracks) || contents[tracks[item.Index]] != item.URI {
				return nil, badInputf("%q is not at index %d of the playlist's tracks; the playlist changed",
					item.URI, item.Index)
			}
			if !sameRevision && countTracks(contents, tracks, item.URI) > 1 {
				return nil, badInputf("%q is in the playlist more than once and the playlist changed on Spotify since it was synced; sync it and try again",
					item.URI)
			}
			idx = tracks[item.Index]
		case item.Index < len(contents) && contents[item.Index] == item.URI:
			idx = item.Index
		case len(positions[item.URI]) == 1:
			idx = positions[item.URI][0]
		case len(positions[item.URI]) == 0:
			return nil, badInputf("%q is not in the playlist any more", item.URI)
		default:
			return nil, badInputf("%q is in the playlist %d times and not at index %d; the playlist changed",
				item.URI, len(positions[item.URI]), item.Index)
		}
		if taken[idx] {
			return nil, badInputf("%q at index %d is given twice", item.URI, idx)
		}
		taken[idx] = true
		indices = append(indices, idx)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(indices)))
	return indices, nil
}

// buildPlaylistCreate builds POST /playlist/v2/playlist carrying the name.
func buildPlaylistCreate(name, username string, now time.Time) (*PlaylistRequest, error) {
	msg := &playlist4pb.ListUpdateRequest{
		Attributes: &playlist4pb.ListAttributes{Name: proto.String(name)},
		Info: &playlist4pb.ChangeInfo{
			User:      proto.String(username),
			Timestamp: proto.Int64(now.UnixMilli()),
		},
	}
	return previewMessage("POST", "/playlist/v2/playlist", msg, "the playlist creation")
}

// parseCreateListReply reads the new playlist's URI and revision.
func parseCreateListReply(body []byte) (string, []byte, error) {
	var reply playlist4pb.CreateListReply
	if err := proto.Unmarshal(body, &reply); err != nil {
		return "", nil, fmt.Errorf("decoding the new playlist: %w", err)
	}
	ref, err := spotifyuri.Parse(reply.GetUri())
	if err != nil || ref.Kind != spotifyuri.KindPlaylist {
		return "", nil, fmt.Errorf("Spotify answered a playlist creation with %q", reply.GetUri())
	}
	return ref.URI, reply.GetRevision(), nil
}

// buildPlaylistRename builds a change that renames a playlist, based on
// revision.
func buildPlaylistRename(playlistID, username, name string, revision []byte, now time.Time) (*PlaylistRequest, error) {
	msg := &playlist4pb.ListChanges{
		BaseRevision: revision,
		Deltas: []*playlist4pb.Delta{{
			Ops: []*playlist4pb.Op{{
				Kind: playlist4pb.Op_UPDATE_LIST_ATTRIBUTES.Enum(),
				UpdateListAttributes: &playlist4pb.UpdateListAttributes{
					NewAttributes: &playlist4pb.ListAttributesPartialState{
						Values: &playlist4pb.ListAttributes{Name: proto.String(name)},
					},
				},
			}},
			Info: &playlist4pb.ChangeInfo{
				User:      proto.String(username),
				Timestamp: proto.Int64(now.UnixMilli()),
			},
		}},
	}
	return previewMessage("POST", "/playlist/v2/playlist/"+playlistID+"/changes", msg, "the playlist change")
}

// buildPlaylistRemove builds a change that removes the items at indices (the
// caller validated them against the current contents), based on revision.
func buildPlaylistRemove(playlistID, username string, revision []byte, indices []int, now time.Time) (*PlaylistRequest, error) {
	msg := &playlist4pb.ListChanges{
		BaseRevision: revision,
		Deltas: []*playlist4pb.Delta{{
			Ops: removeByIndexOps(indices),
			Info: &playlist4pb.ChangeInfo{
				User:      proto.String(username),
				Timestamp: proto.Int64(now.UnixMilli()),
			},
		}},
	}
	return previewMessage("POST", "/playlist/v2/playlist/"+playlistID+"/changes", msg, "the playlist change")
}

// appliedCreate is a created playlist before its URI is known.
const appliedCreate = "the playlist was created"

// PlaylistCreate creates an empty playlist and adds it to the top of the
// library. With dryRun it only returns the create request.
func (m *Manager) PlaylistCreate(ctx context.Context, rawName string, dryRun bool) (*PlaylistCreateResult, error) {
	name, err := playlistName(rawName)
	if err != nil {
		return nil, err
	}

	var result *PlaylistCreateResult
	err = m.Do(ctx, func(env *Env) error {
		sp := env.Session.Spclient()
		username := env.Username

		req, err := buildPlaylistCreate(name, username, time.Now())
		if err != nil {
			return err
		}
		if dryRun {
			result = &PlaylistCreateResult{Requests: []*PlaylistRequest{req}}
			return nil
		}

		resp, err := sendOnce(ctx, sp, req, nil)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusOK {
			// Spotify accepted the creation: whatever fails from here on
			// (reading the reply included) must not be retried, or the
			// playlist would be created twice.
			m.noteApplied(ctx, appliedCreate)
		}
		data, readErr := readBodyErr(resp)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return writeFailure("the playlist creation", resp.StatusCode, data)
		}
		if readErr != nil {
			return &finalError{fmt.Errorf("reading Spotify's reply failed: %w", readErr)}
		}
		uri, revision, err := parseCreateListReply(data)
		if err != nil {
			return &finalError{fmt.Errorf("Spotify's reply could not be read: %w", err)}
		}
		// Named in a partial failure: the library may not show it.
		refineApplied(ctx, appliedCreate, "the playlist "+uri+" was created")

		// A new playlist belongs at the top of the library. Spotify may have
		// added it already; then there is nothing to do.
		if _, err := m.rootlistChange(ctx, env, username, false, "the playlist was added to the library",
			func(rl *playlist4pb.SelectedListContent) ([]*playlist4pb.Op, error) {
				if rootlistIndex(rl, uri) >= 0 {
					return nil, nil
				}
				return []*playlist4pb.Op{rootlistAddOp([]string{uri})}, nil
			}); err != nil {
			return &finalError{fmt.Errorf("adding playlist %s to the library failed: %w", uri, err)}
		}

		item := playlistItem(uri, name, username, "", 0, itemRevision(revision))
		editable := true
		item.Editable = &editable
		result = &PlaylistCreateResult{
			Playlist: item,
			Revision: hex.EncodeToString(revision),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !dryRun {
		m.invalidateLibrary()
	}
	return result, nil
}

// PlaylistRename changes a playlist's name.
func (m *Manager) PlaylistRename(ctx context.Context, playlist, rawName string, dryRun bool) (*PlaylistChangeResult, error) {
	id, base62, err := playlistRef(playlist)
	if err != nil {
		return nil, err
	}
	name, err := playlistName(rawName)
	if err != nil {
		return nil, err
	}

	var result *PlaylistChangeResult
	err = m.Do(ctx, func(env *Env) error {
		sp := env.Session.Spclient()
		username := env.Username

		for attempt := 0; ; attempt++ {
			revision, err := readRevision(ctx, sp, id)
			if err != nil {
				return err
			}
			req, err := buildPlaylistRename(base62, username, name, revision, time.Now())
			if err != nil {
				return err
			}
			if dryRun {
				result = &PlaylistChangeResult{Revision: hex.EncodeToString(revision), Request: req}
				return nil
			}

			resp, err := sendOnce(ctx, sp, req, nil)
			if err != nil {
				return err
			}
			if resp.StatusCode == http.StatusOK {
				// The change is applied: a failure from here on (reading
				// the reply included) must not make the manager send it
				// again.
				m.noteApplied(ctx, "the playlist was renamed")
			}
			data := readBody(resp)
			_ = resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusOK:
				newRev, err := readRevision(ctx, sp, id)
				if err != nil {
					return &finalError{fmt.Errorf("reading the new revision failed: %w", err)}
				}
				result = &PlaylistChangeResult{Revision: hex.EncodeToString(newRev)}
				return nil
			case resp.StatusCode == http.StatusConflict && attempt == 0:
				continue
			default:
				return writeFailure("the playlist change", resp.StatusCode, data)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if !dryRun {
		m.invalidateLibrary()
	}
	return result, nil
}

// PlaylistDelete removes a playlist from the user's library (Spotify has no
// delete; the playlist itself stays, unfollowed).
func (m *Manager) PlaylistDelete(ctx context.Context, playlist string, dryRun bool) (*PlaylistChangeResult, error) {
	_, base62, err := playlistRef(playlist)
	if err != nil {
		return nil, err
	}
	uri := "spotify:playlist:" + base62

	var result *PlaylistChangeResult
	err = m.Do(ctx, func(env *Env) error {
		req, err := m.rootlistChange(ctx, env, env.Username, dryRun, "the playlist was removed from the library",
			func(rl *playlist4pb.SelectedListContent) ([]*playlist4pb.Op, error) {
				idx := rootlistIndex(rl, uri)
				if idx < 0 {
					return nil, nil
				}
				return removeByIndexOps([]int{idx}), nil
			})
		if err != nil {
			return err
		}
		result = &PlaylistChangeResult{Request: req}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !dryRun {
		m.invalidateLibrary()
	}
	return result, nil
}

// PlaylistRemove removes items from a playlist, checked by validateRemoval
// against the current contents (copyMD5: the client copy's tracks_md5 for
// playlist_remove_checked, nil for playlist_remove; copyRev: the revision it
// was synced at, if known): a changed playlist
// answers bad_request instead of removing a different track. A 409 is retried
// once with the fresh contents.
func (m *Manager) PlaylistRemove(ctx context.Context, playlist string, rawItems []PlaylistItemRef, copyMD5, copyRev *string, dryRun bool) (*PlaylistChangeResult, error) {
	id, base62, err := playlistRef(playlist)
	if err != nil {
		return nil, err
	}
	items, err := playlistItemRefs(rawItems)
	if err != nil {
		return nil, err
	}

	var result *PlaylistChangeResult
	err = m.Do(ctx, func(env *Env) error {
		sp := env.Session.Spclient()
		username := env.Username

		for attempt := 0; ; attempt++ {
			revision, contents, err := sp.PlaylistContents(ctx, id)
			if err != nil {
				if errors.Is(err, spclient.ErrPlaylistConflict) && attempt == 0 {
					continue
				}
				return playlistError("reading the playlist", err)
			}
			indices, err := validateRemoval(contents, items, copyMD5, copyRev, hex.EncodeToString(revision))
			if err != nil {
				return err
			}
			req, err := buildPlaylistRemove(base62, username, revision, indices, time.Now())
			if err != nil {
				return err
			}
			if dryRun {
				result = &PlaylistChangeResult{Revision: hex.EncodeToString(revision), Request: req}
				return nil
			}

			resp, err := sendOnce(ctx, sp, req, nil)
			if err != nil {
				return err
			}
			if resp.StatusCode == http.StatusOK {
				// The change is applied: a failure from here on (reading
				// the reply included) must not make the manager send it
				// again.
				m.noteApplied(ctx, "the tracks were removed from the playlist")
			}
			data := readBody(resp)
			_ = resp.Body.Close()
			switch {
			case resp.StatusCode == http.StatusOK:
				newRev, err := readRevision(ctx, sp, id)
				if err != nil {
					return &finalError{fmt.Errorf("reading the new revision failed: %w", err)}
				}
				result = &PlaylistChangeResult{Revision: hex.EncodeToString(newRev)}
				return nil
			case resp.StatusCode == http.StatusConflict && attempt == 0:
				continue
			default:
				return writeFailure("the playlist change", resp.StatusCode, data)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if !dryRun {
		m.invalidateLibrary()
	}
	return result, nil
}
