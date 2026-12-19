// The Liked Songs set behind %spotify_liked% (a metadb_display_field_provider).
//
// The set is read from the bridge (`liked`) on a worker thread the first time
// a field asks for it, again 10 minutes later, right after the Spotify library
// was read and after a logout; save/unsave update it at once. Whenever it
// changes, the affected tracks get metadb_io::dispatch_refresh on the main
// thread, so playlists redraw. All functions are thread-safe.

#pragma once

#include <string>
#include <vector>

namespace flp {

// The account epoch: bumped by liked_cache_clear (a logout, a login). Capture
// it before an account-specific request and pass it back with its result.
unsigned liked_cache_account();

// Throws std::runtime_error when the account changed since `account` was
// captured. Called by a worker right before an account-specific write (after
// the bridge was started: a login restarts it with the new account).
void require_account(unsigned account);

// Records the outcome of a save (true) or unsave (false) of `uris`, made
// under `account` (liked_cache_account() when the request started): ignored
// if the account changed meanwhile.
void liked_cache_note(const std::vector<std::string>& uris, bool saved, unsigned account);

// Reads the set again soon (after a library read, a login).
void liked_cache_refresh_async();

// Forgets the set and starts a new account epoch (logout, login); the
// refresh after the next login fills it again.
void liked_cache_clear();

} // namespace flp
