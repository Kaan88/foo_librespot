#include "stdafx.h"

#include "component_helpers.h"
#include "liked_cache.h"
#include "resource.h"
#include "spotify_playlists.h"

#include "bridge/process.h"

#include <SDK/coreDarkMode.h>
#include <SDK/popup_message.h>
#include <SDK/core_api.h>
#include <SDK/menu.h>
#include <SDK/metadb.h>
#include <SDK/playlist.h>
#include <SDK/threaded_process.h>

#include <set>
#include <string>
#include <vector>

namespace {

const GUID guid_add_link_command = { 0x8b3b6f0a, 0x51d2, 0x4e77, { 0xa0, 0x4c, 0x6c, 0x1f, 0x2d, 0xc4, 0x9b, 0x33 } };

constexpr char kNotLoggedInMessage[] =
	"Spotify: not logged in \xE2\x80\x94 Preferences > Tools > Spotify";

// Plain Win32 dialog: a multiline edit plus OK/Cancel.
class add_link_dialog {
public:
	std::string text;

private:
	fb2k::CCoreDarkModeHooks m_dark;

public:
	INT_PTR run(HWND parent) {
		return DialogBoxParamW(core_api::get_my_instance(), MAKEINTRESOURCEW(IDD_ADD_LINK),
			parent, &add_link_dialog::dialog_proc, reinterpret_cast<LPARAM>(this));
	}

private:
	static INT_PTR CALLBACK dialog_proc(HWND wnd, UINT message, WPARAM wparam, LPARAM lparam) {
		if (message == WM_INITDIALOG) {
			auto* self = reinterpret_cast<add_link_dialog*>(lparam);
			SetWindowLongPtrW(wnd, GWLP_USERDATA, lparam);
			self->m_dark.AddDialogWithControls(wnd);
			SetDlgItemTextW(wnd, IDC_HINT,
				L"Paste Spotify URIs (spotify:track:..., spotify:album:..., spotify:playlist:...)\n"
				L"or open.spotify.com links, one per line:");
			SetDlgItemTextW(wnd, IDC_LINKS, L"");
			SetFocus(GetDlgItem(wnd, IDC_LINKS));
			return FALSE;
		}

		auto* self = reinterpret_cast<add_link_dialog*>(GetWindowLongPtrW(wnd, GWLP_USERDATA));
		if (self == nullptr) return FALSE;

		if (message == WM_COMMAND) {
			switch (LOWORD(wparam)) {
			case IDOK: {
				HWND edit = GetDlgItem(wnd, IDC_LINKS);
				const int length = GetWindowTextLengthW(edit);
				if (length <= 0) {
					EndDialog(wnd, IDCANCEL);
					return TRUE;
				}
				std::wstring wide(static_cast<size_t>(length) + 1, L'\0');
				GetWindowTextW(edit, wide.data(), length + 1);
				wide.resize(static_cast<size_t>(length));
				self->text = flp::utf8_from_wide(wide);
				EndDialog(wnd, IDOK);
				return TRUE;
			}
			case IDCANCEL:
				EndDialog(wnd, IDCANCEL);
				return TRUE;
			default:
				break;
			}
		}
		return FALSE;
	}
};

std::string trim(const std::string& value) {
	size_t begin = 0;
	size_t end = value.size();
	while (begin < end && (value[begin] == ' ' || value[begin] == '\t' || value[begin] == '\r')) {
		++begin;
	}
	while (end > begin && (value[end - 1] == ' ' || value[end - 1] == '\t' || value[end - 1] == '\r')) {
		--end;
	}
	std::string out = value.substr(begin, end - begin);
	if (out.size() >= 2) {
		const char first = out.front();
		const char last = out.back();
		if ((first == '"' && last == '"') || (first == '\'' && last == '\'')) {
			out = out.substr(1, out.size() - 2);
		}
	}
	return out;
}

// Length of the UTF-8 character at `pos` if it is one Go's unicode.IsSpace
// accepts (what the bridge's strings.TrimSpace removes), else 0.
size_t space_length_at(const std::string& s, size_t pos) {
	const unsigned char c = static_cast<unsigned char>(s[pos]);
	if (c == ' ' || (c >= '\t' && c <= '\r')) return 1;
	const auto at = [&](size_t i) { return pos + i < s.size() ? static_cast<unsigned char>(s[pos + i]) : 0u; };
	if (c == 0xC2 && (at(1) == 0x85 || at(1) == 0xA0)) return 2; // U+0085, U+00A0
	if (c == 0xE1 && at(1) == 0x9A && at(2) == 0x80) return 3;    // U+1680
	if (c == 0xE2 && at(1) == 0x80 &&
		((at(2) >= 0x80 && at(2) <= 0x8A) || at(2) == 0xA8 || at(2) == 0xA9 || at(2) == 0xAF)) return 3; // U+2000-200A, 2028, 2029, 202F
	if (c == 0xE2 && at(1) == 0x81 && at(2) == 0x9F) return 3;    // U+205F
	if (c == 0xE3 && at(1) == 0x80 && at(2) == 0x80) return 3;    // U+3000
	return 0;
}

// The link as the bridge reads it (strings.TrimSpace): the Liked Songs owner
// check must look at the same text.
std::string trim_like_bridge(const std::string& value) {
	size_t begin = 0;
	for (size_t n; begin < value.size() && (n = space_length_at(value, begin)) != 0;) begin += n;
	size_t end = value.size();
	while (end > begin) {
		size_t n = 0;
		for (size_t len = 1; len <= 3 && len <= end - begin; ++len) {
			if (space_length_at(value, end - len) == len) {
				n = len;
				break;
			}
		}
		if (n == 0) break;
		end -= n;
	}
	return value.substr(begin, end - begin);
}

// The popup lists one line per link, so the "Spotify: " label the helpers
// add would repeat on every line.
std::string without_label(std::string message) {
	const std::string label = "Spotify: ";
	if (message.compare(0, label.size(), label) == 0) message.erase(0, label.size());
	return message;
}

std::vector<std::string> split_lines(const std::string& text) {
	std::vector<std::string> lines;
	std::string current;
	for (const char c : text) {
		if (c == '\n') {
			const std::string line = trim(current);
			if (!line.empty()) lines.push_back(line);
			current.clear();
		} else {
			current.push_back(c);
		}
	}
	const std::string line = trim(current);
	if (!line.empty()) lines.push_back(line);
	return lines;
}

// Returns false when the active playlist refused the tracks (locked).
bool insert_into_active_playlist(const std::vector<flp::track_info>& tracks) {
	metadb_handle_list handles;
	metadb_hint_list_v3::ptr hints = metadb_hint_list_v3::create();
	std::set<std::string> seen;

	for (const flp::track_info& track : tracks) {
		const std::string path = flp::track_path(track);
		if (path.empty() || !seen.insert(path).second) continue;

		metadb_handle_ptr handle = metadb::get()->handle_create(path.c_str(), 0);
		handles.add_item(handle);

		file_info_impl info;
		flp::fill_file_info(track, info);
		hints->add_hint_forced(handle, info, t_filestats(), false);
	}

	if (handles.get_count() == 0) return true;
	hints->on_done();

	playlist_manager::ptr manager = playlist_manager::get();
	t_size playlist = manager->get_active_playlist();
	if (playlist == pfc::infinite_size) {
		playlist = manager->create_playlist_autoname();
		manager->set_active_playlist(playlist);
	}
	const t_size base = manager->playlist_get_item_count(playlist);
	return manager->playlist_insert_items(playlist, base, handles, bit_array_true()) !=
		pfc::infinite_size;
}

// Resolves the links on a worker thread behind foobar2000's progress dialog
// (Abort stops the bridge request), then inserts on the main thread.
class resolve_links_process : public threaded_process_callback {
public:
	// Main thread: the account the links are read for (see
	// liked_cache_account).
	explicit resolve_links_process(std::vector<std::string> inputs)
		: m_inputs(std::move(inputs)), m_account(flp::liked_cache_account()) {}

	void run(threaded_process_status& status, abort_callback& abort) override {
		flp::cancel_token cancel;
		cancel.is_aborting = [&abort] { return abort.is_aborting() || flp::app_is_quitting(); };

		try {
			flp::ensure_bridge_started(abort);
		} catch (const exception_aborted&) {
			throw;
		} catch (const std::exception& error) {
			m_fatal = error.what();
			return;
		}

		const auto describe = [](const std::exception& error) {
			return without_label(flp::user_error_message(error));
		};

		for (size_t i = 0; i < m_inputs.size(); ++i) {
			const std::string& input = m_inputs[i];
			abort.check();
			status.set_item(input.c_str());
			status.set_progress(i, m_inputs.size());
			try {
				flp::bridge_client client;
				const flp::resolve_result resolved = client.resolve_context(input, cancel);
				// A spotify:user:<name>:collection link: the bridge reads the
				// logged-in account's Liked Songs, whoever <name> is. Liked
				// Songs are taken only for a link that is this account's
				// collection URI, as the bridge read it.
				const std::string target = trim_like_bridge(input);
				std::string owner = flp::liked_songs_owner_error(target, resolved.context);
				// (A Liked Songs link without a context in the reply is
				// refused by the owner check itself.)
				const bool liked = resolved.has_context && flp::is_liked_songs_uri(resolved.context.uri);
				if (owner.empty() && liked && !flp::is_liked_songs_uri(target)) {
					owner = "could not check whose Liked Songs this link names";
				}
				if (!owner.empty()) {
					m_failures += input + ": " + without_label(owner) + "\n";
					console::print("foo_librespot: not added: ", input.c_str(), ": ", owner.c_str());
					continue;
				}
				if (liked) m_hasLiked = true;
				m_resolved.insert(m_resolved.end(), resolved.tracks.begin(), resolved.tracks.end());
			} catch (const flp::cancelled&) {
				throw exception_aborted();
			} catch (const flp::bridge_error& error) {
				if (error.code == "not_logged_in") {
					m_fatal = kNotLoggedInMessage;
					return;
				}
				m_failures += input + ": " + describe(error) + "\n";
				console::print("foo_librespot: resolve failed for ", input.c_str(), ": ", error.what());
			} catch (const std::exception& error) {
				m_failures += input + ": " + describe(error) + "\n";
				console::print("foo_librespot: resolve failed for ", input.c_str(), ": ", error.what());
			}
		}
		status.set_progress(m_inputs.size(), m_inputs.size());
	}

	void on_done(ctx_t, bool aborted) override {
		if (aborted || flp::app_is_quitting()) return;
		// Liked Songs read for an account logged out meanwhile.
		if (m_fatal.empty() && m_hasLiked && m_account != flp::liked_cache_account()) {
			m_fatal = "The Spotify account changed meanwhile; nothing was added.";
		}
		if (!m_fatal.empty()) {
			popup_message::g_show(m_fatal.c_str(), "foo_librespot", popup_message::icon_error);
			return;
		}
		if (m_resolved.empty()) {
			const std::string message = m_failures.empty()
				? "No tracks found in the supplied link(s)."
				: ("Could not resolve the supplied link(s):\n" + m_failures);
			popup_message::g_show(message.c_str(), "foo_librespot", popup_message::icon_error);
			return;
		}

		try {
			if (!insert_into_active_playlist(m_resolved)) {
				const t_size active = playlist_manager::get()->get_active_playlist();
				const char* message = flp::is_sync_locked(active)
					? "The active playlist is synced with Spotify and cannot be edited.\n"
					  "Detach it from Spotify first, or switch to another playlist."
					: "The active playlist is locked.";
				popup_message::g_show(message, "foo_librespot", popup_message::icon_error);
				return;
			}
			console::print("foo_librespot: added ", pfc::format_int(m_resolved.size()).get_ptr(),
				" track(s) to the active playlist");
			if (!m_failures.empty()) {
				popup_message::g_show(("Some links could not be resolved:\n" + m_failures).c_str(),
					"foo_librespot", popup_message::icon_information);
			}
		} catch (const std::exception& error) {
			popup_message::g_show(error.what(), "foo_librespot", popup_message::icon_error);
		}
	}

private:
	std::vector<std::string> m_inputs;
	const unsigned m_account;
	bool m_hasLiked = false; // some link was Liked Songs
	std::vector<flp::track_info> m_resolved;
	std::string m_failures;
	std::string m_fatal; // shown instead of anything else (not logged in, no bridge)
};

class add_link_command : public mainmenu_commands {
public:
	t_uint32 get_command_count() override { return 1; }

	GUID get_command(t_uint32) override { return guid_add_link_command; }

	void get_name(t_uint32, pfc::string_base& out) override { out = "Add Spotify link..."; }

	bool get_description(t_uint32, pfc::string_base& out) override {
		out = "Add Spotify tracks, albums or playlists to the active playlist";
		return true;
	}

	GUID get_parent() override { return mainmenu_groups::file; }

	t_uint32 get_sort_priority() override { return mainmenu_commands::sort_priority_base; }

	void execute(t_uint32, service_ptr_t<service_base>) override {
		const HWND parent = core_api::get_main_window();

		add_link_dialog dialog;
		if (dialog.run(parent) != IDOK) return;

		std::vector<std::string> inputs = split_lines(dialog.text);
		if (inputs.empty()) return;

		// Modeless with a delayed dialog: quick links never flash a window, and
		// foobar2000 stays usable while a large playlist resolves.
		threaded_process::g_run_modeless(
			fb2k::service_new<resolve_links_process>(std::move(inputs)),
			threaded_process::flag_show_abort | threaded_process::flag_show_progress |
				threaded_process::flag_show_item | threaded_process::flag_show_delayed,
			parent, "Adding Spotify links");
	}
};

static service_factory_single_t<add_link_command> g_add_link_command_factory;

} // namespace
