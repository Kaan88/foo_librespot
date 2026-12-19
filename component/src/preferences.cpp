#include "stdafx.h"

#include "component_helpers.h"
#include "config.h"
#include "resource.h"

#include "bridge/json.h"
#include "bridge/process.h"
#include "liked_cache.h"

#include <SDK/coreDarkMode.h>
#include <SDK/popup_message.h>

#include <algorithm>
#include <atomic>
#include <cctype>
#include <mutex>
#include <cstdio>
#include <chrono>
#include <future>
#include <thread>
#include <memory>
#include <string>
#include <vector>

namespace {

const GUID guid_preferences_page = { 0x1d0f4a6c, 0x77b1, 0x4a5e, { 0x8e, 0x0e, 0x6c, 0x59, 0x2a, 0xd3, 0x7e, 0x41 } };

// Lets the status worker post its result without touching a destroyed page.
struct status_state {
	std::atomic<HWND> target{ nullptr };
	std::atomic<uint64_t> generation{ 0 };
	// Bumped by every cache action, so an older one's text (a slow size
	// measurement) does not overwrite a newer one's.
	std::atomic<uint64_t> cache_generation{ 0 };
};

// Cache sizes are handed over one at a time, and one that a newer Apply (of
// any preferences page, also one opened later) replaced before its turn is
// skipped: the bridge and the next spawn end up with the size saved last.
std::mutex g_cache_apply_mutex;

// One login helper at a time (any preferences page): each decides from its
// own probe whether the bridge must restart, which two at once get wrong.
std::atomic<bool> g_login_open{ false };

// Reads `path` whole (at most 1 MiB). False on failure; `busy` then says it
// was a sharing or lock violation (another program holds the file for a
// moment), worth trying again.
bool read_whole_file(const std::wstring& path, std::string& text, bool& busy) {
	busy = false;
	text.clear();
	const HANDLE file = CreateFileW(path.c_str(), GENERIC_READ,
		FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE, nullptr, OPEN_EXISTING,
		FILE_ATTRIBUTE_NORMAL, nullptr);
	if (file == INVALID_HANDLE_VALUE) {
		const DWORD code = GetLastError();
		busy = code == ERROR_SHARING_VIOLATION || code == ERROR_LOCK_VIOLATION;
		return false;
	}
	bool ok = true;
	char chunk[4096];
	for (;;) {
		DWORD got = 0;
		if (!ReadFile(file, chunk, sizeof(chunk), &got, nullptr)) {
			const DWORD code = GetLastError();
			busy = code == ERROR_SHARING_VIOLATION || code == ERROR_LOCK_VIOLATION;
			ok = false;
			break;
		}
		if (got == 0) break; // end of file
		text.append(chunk, got);
		if (text.size() > (1u << 20)) { // not a login file
			ok = false;
			break;
		}
	}
	CloseHandle(file);
	return ok;
}

// The "username" of the stored login (%APPDATA%\foo_librespot\credentials.json)
// read now; empty if it cannot be read. A file another program holds for a
// moment (a scanner) is tried again for up to a second.
std::string read_saved_username_now() {
	wchar_t buffer[MAX_PATH * 2] = {};
	const DWORD length = GetEnvironmentVariableW(L"APPDATA", buffer,
		static_cast<DWORD>(sizeof(buffer) / sizeof(buffer[0])));
	if (length == 0 || length >= sizeof(buffer) / sizeof(buffer[0])) return std::string();
	const std::wstring path = std::wstring(buffer, length) + L"\\foo_librespot\\credentials.json";
	std::string text;
	bool read = false;
	for (int attempt = 0; attempt < 10 && !read; ++attempt) {
		if (attempt > 0) Sleep(100);
		bool busy = false;
		read = read_whole_file(path, text, busy);
		if (!read && !busy) return std::string();
	}
	if (!read) return std::string();
	flp::json::value parsed;
	std::string error;
	if (!flp::json::parse(text, parsed, error)) return std::string();
	return parsed.get_string("username");
}

// read_saved_username_now on a thread of its own, waited for at most 2 s: a
// stalled network profile folder must not hold the login task (foobar2000
// waits for its tasks when it quits). False if unknown.
bool read_saved_username(std::string& out) {
	auto result = std::make_shared<std::promise<std::string>>();
	std::future<std::string> answer = result->get_future();
	std::thread([result] { result->set_value(read_saved_username_now()); }).detach();
	if (answer.wait_for(std::chrono::seconds(2)) != std::future_status::ready) return false;
	out = answer.get();
	return !out.empty();
}

bool same_account(const std::string& a, const std::string& b) {
	return a.size() == b.size() && std::equal(a.begin(), a.end(), b.begin(), [](char x, char y) {
		return std::tolower(static_cast<unsigned char>(x)) == std::tolower(static_cast<unsigned char>(y));
	});
}
std::atomic<uint64_t> g_cache_apply_generation{ 0 };

// Plain Win32 preferences page; no ATL/WTL dependency.
class preferences_instance : public preferences_page_instance {
public:
	preferences_instance(HWND parent, preferences_page_callback::ptr callback)
		: m_callback(callback) {
		flp::init_bridge_paths();
		m_wnd = CreateDialogParamW(core_api::get_my_instance(),
			MAKEINTRESOURCEW(IDD_PREFERENCES), parent, &preferences_instance::dialog_proc,
			reinterpret_cast<LPARAM>(this));
		if (m_wnd == nullptr) {
			throw exception_win32(GetLastError());
		}
		m_status->target = m_wnd;
	}

	~preferences_instance() {
		if (m_wnd != nullptr && IsWindow(m_wnd)) DestroyWindow(m_wnd);
	}

	t_uint32 get_state() override {
		// Tells foobar2000 this page follows its dark mode (see on_init).
		t_uint32 state = preferences_state::dark_mode_supported;
		if (selected_bitrate() != flp::effective_bitrate_kbps()) state |= preferences_state::changed;
		if (selected_interval() != flp::effective_sync_interval_minutes()) {
			state |= preferences_state::changed;
		}
		if (selected_cache_mb() != flp::effective_cache_mb()) state |= preferences_state::changed;
		if (selected_report_plays() != flp::cfg_report_plays.get()) state |= preferences_state::changed;
		if (effective_prefix_text() != flp::effective_playlist_prefix()) {
			state |= preferences_state::changed;
		}
		return state;
	}

	HWND get_wnd() override { return m_wnd; }

	void apply() override {
		flp::cfg_bitrate_kbps.set(selected_bitrate());
		flp::cfg_sync_interval_minutes.set(selected_interval());
		apply_cache_selection();
		flp::cfg_report_plays = selected_report_plays();
		std::string prefix = effective_prefix_text();
		flp::cfg_playlist_prefix.set(prefix.c_str());
		SetDlgItemTextW(m_wnd, IDC_PREFIX, flp::wide_from_utf8(prefix).c_str());
		refresh_status();
		m_callback->on_state_changed();
	}

	void reset() override {
		set_bitrate_selection(flp::kDefaultBitrateKbps);
		set_interval_selection(flp::kDefaultSyncIntervalMinutes);
		set_cache_selection(flp::kDefaultCacheMb);
		CheckDlgButton(m_wnd, IDC_REPORT_PLAYS, BST_CHECKED);
		SetDlgItemTextW(m_wnd, IDC_PREFIX, flp::wide_from_utf8(flp::kDefaultPlaylistPrefix).c_str());
		m_callback->on_state_changed();
	}

private:
	static INT_PTR CALLBACK dialog_proc(HWND wnd, UINT message, WPARAM wparam, LPARAM lparam) {
		if (message == WM_INITDIALOG) {
			auto* self = reinterpret_cast<preferences_instance*>(lparam);
			SetWindowLongPtrW(wnd, GWLP_USERDATA, lparam);
			self->m_wnd = wnd;
			self->on_init();
			return TRUE;
		}
		auto* self = reinterpret_cast<preferences_instance*>(
			GetWindowLongPtrW(wnd, GWLP_USERDATA));
		if (self != nullptr) return self->on_message(wnd, message, wparam, lparam);
		return FALSE;
	}

	void on_init() {
		m_status->target = m_wnd;
		// Hooks the dialog and every control (buttons, combo boxes, edit box,
		// group boxes) into foobar2000's own dark mode; follows the setting live.
		m_dark.AddDialogWithControls(m_wnd);
		SendDlgItemMessageW(m_wnd, IDC_BITRATE, CB_ADDSTRING, 0,
			reinterpret_cast<LPARAM>(L"96 kbps"));
		SendDlgItemMessageW(m_wnd, IDC_BITRATE, CB_ADDSTRING, 0,
			reinterpret_cast<LPARAM>(L"160 kbps"));
		SendDlgItemMessageW(m_wnd, IDC_BITRATE, CB_ADDSTRING, 0,
			reinterpret_cast<LPARAM>(L"320 kbps (default)"));
		set_bitrate_selection(flp::effective_bitrate_kbps());

		build_sync_choices();
		build_cache_choices();
		SetDlgItemTextW(m_wnd, IDC_PREFIX,
			flp::wide_from_utf8(flp::effective_playlist_prefix()).c_str());
		CheckDlgButton(m_wnd, IDC_REPORT_PLAYS,
			flp::cfg_report_plays.get() ? BST_CHECKED : BST_UNCHECKED);

		refresh_status();
		refresh_cache_info();
	}

	void build_sync_choices() {
		m_syncValues = { 0, 15, 30, 60, 120 };
		const int current = flp::effective_sync_interval_minutes();
		if (current > 0 && std::find(m_syncValues.begin(), m_syncValues.end(), current) ==
				m_syncValues.end()) {
			m_syncValues.push_back(current);
			std::sort(m_syncValues.begin(), m_syncValues.end());
		}

		for (const int minutes : m_syncValues) {
			std::wstring label;
			if (minutes == 0) {
				label = L"Off";
			} else if (minutes == 15) {
				label = L"Every 15 minutes";
			} else if (minutes == 30) {
				label = L"Every 30 minutes (default)";
			} else if (minutes == 60) {
				label = L"Every hour";
			} else if (minutes == 120) {
				label = L"Every 2 hours";
			} else {
				label = L"Every " + std::to_wstring(minutes) + L" minutes";
			}
			SendDlgItemMessageW(m_wnd, IDC_SYNC, CB_ADDSTRING, 0,
				reinterpret_cast<LPARAM>(label.c_str()));
		}
		set_interval_selection(current);
	}

	void build_cache_choices() {
		m_cacheValues = { 0, 256, 512, 1024, 2048, 5120, 10240 };
		const int current = flp::effective_cache_mb();
		if (std::find(m_cacheValues.begin(), m_cacheValues.end(), current) == m_cacheValues.end()) {
			m_cacheValues.push_back(current);
			std::sort(m_cacheValues.begin(), m_cacheValues.end());
		}
		for (const int mb : m_cacheValues) {
			std::wstring label;
			if (mb == 0) {
				label = L"Off";
			} else if (mb == flp::kDefaultCacheMb) {
				label = L"1 GB (default)";
			} else if (mb % 1024 == 0) {
				label = std::to_wstring(mb / 1024) + L" GB";
			} else {
				label = std::to_wstring(mb) + L" MB";
			}
			SendDlgItemMessageW(m_wnd, IDC_CACHE, CB_ADDSTRING, 0,
				reinterpret_cast<LPARAM>(label.c_str()));
		}
		set_cache_selection(current);
	}

	void set_cache_selection(int mb) {
		LRESULT index = 0;
		for (size_t i = 0; i < m_cacheValues.size(); ++i) {
			if (m_cacheValues[i] == mb) {
				index = static_cast<LRESULT>(i);
				break;
			}
		}
		SendDlgItemMessageW(m_wnd, IDC_CACHE, CB_SETCURSEL, static_cast<WPARAM>(index), 0);
	}

	int selected_cache_mb() const {
		const LRESULT index = SendDlgItemMessageW(m_wnd, IDC_CACHE, CB_GETCURSEL, 0, 0);
		if (index < 0 || static_cast<size_t>(index) >= m_cacheValues.size()) {
			return flp::kDefaultCacheMb;
		}
		return m_cacheValues[static_cast<size_t>(index)];
	}

	// Saves the cache size and hands it to the bridge: a running bridge applies
	// it live through the `config` op, a bridge started later gets --cache-mb.
	void apply_cache_selection() {
		const int mb = selected_cache_mb();
		flp::cfg_cache_mb.set(static_cast<t_uint32>(mb));
		const std::shared_ptr<status_state> state = m_status;
		const uint64_t generation = ++state->cache_generation;
		const uint64_t applyGeneration = ++g_cache_apply_generation;
		fb2k::splitTask([mb, state, generation, applyGeneration] {
			flp::config_result result;
			std::string error;
			bool bridgeFailed = false;
			bool failed = false;
			{
				std::lock_guard<std::mutex> lock(g_cache_apply_mutex);
				if (g_cache_apply_generation.load() != applyGeneration) return; // replaced
				failed = !flp::apply_cache_setting(mb, false, result, error, &bridgeFailed) && bridgeFailed;
			}
			if (flp::app_is_quitting()) return;
			// Shown after the change, so the size line cannot overtake it. A
			// running bridge that refused the size, is busy, or is still
			// working on it is said so instead of a size it may not have.
			const std::string text = "Cache size not applied yet: " + error;
			fb2k::inMainThread([state, generation, failed, text] {
				if (state->cache_generation.load() != generation) return;
				HWND target = state->target.load();
				if (target == nullptr || !IsWindow(target)) return;
				if (failed) {
					SetDlgItemTextW(target, IDC_CACHE_INFO, flp::wide_from_utf8(text).c_str());
					return;
				}
				auto* self = reinterpret_cast<preferences_instance*>(GetWindowLongPtrW(target, GWLP_USERDATA));
				if (self != nullptr) self->refresh_cache_info();
			});
		});
	}

	void on_clear_cache() {
		set_cache_info_text("Clearing the cache...");
		const std::shared_ptr<status_state> state = m_status;
		const uint64_t generation = ++state->cache_generation;
		fb2k::splitTask([state, generation] {
			flp::config_result result;
			std::string error;
			std::string text;
			const std::string dir = flp::default_cache_dir();
			// A running bridge clears through its own bookkeeping; with none
			// running (or an old one) the folder is emptied directly. A bridge
			// that failed or ran out of time may still be working on the
			// cache: its folder is left to it.
			bool bridgeFailed = false;
			bool done = flp::apply_cache_setting(-1, true, result, error, &bridgeFailed);
			if (!done && bridgeFailed) {
				text = "The cache was not fully cleared: " + error;
			} else {
				if (!done) {
					std::string folderError;
					done = flp::clear_cache_folder(dir, folderError);
					if (!done) error = folderError;
				}
				if (done) {
					text = "Cache cleared.";
				} else {
					// The folder's own text: files in use, or a folder that
					// cannot be used.
					text = "The cache was not fully cleared: " + error;
				}
			}
			fb2k::inMainThread([state, generation, text] {
				if (state->cache_generation.load() != generation) return;
				HWND target = state->target.load();
				if (target == nullptr || !IsWindow(target)) return;
				SetDlgItemTextW(target, IDC_CACHE_INFO, flp::wide_from_utf8(text).c_str());
			});
		});
	}

	void set_cache_info_text(const std::string& text) {
		if (m_wnd == nullptr) return;
		SetDlgItemTextW(m_wnd, IDC_CACHE_INFO, flp::wide_from_utf8(text).c_str());
	}

	void refresh_cache_info() {
		if (m_wnd == nullptr) return;
		const std::shared_ptr<status_state> state = m_status;
		const uint64_t generation = ++state->cache_generation;
		fb2k::splitTask([state, generation] {
			flp::config_result result;
			std::string error;
			long long bytes = 0;
			bool measured = true;
			if (flp::bridge_process::instance().pipe_reachable(0) &&
				flp::apply_cache_setting(-1, false, result, error)) {
				// A bridge that could not measure in time leaves the size out.
				bytes = result.cache_bytes;
				measured = result.has_cache_bytes;
			} else {
				bytes = flp::cache_folder_bytes(flp::default_cache_dir(), &measured);
			}
			std::string text = "Cache size not measured (the cache is busy or cannot be read)";
			if (measured) {
				char buffer[96];
				std::snprintf(buffer, sizeof(buffer), "%.1f MB cached", static_cast<double>(bytes) / (1024.0 * 1024.0));
				text = buffer;
			}
			fb2k::inMainThread([state, generation, text] {
				if (state->cache_generation.load() != generation) return;
				HWND target = state->target.load();
				if (target == nullptr || !IsWindow(target)) return;
				SetDlgItemTextW(target, IDC_CACHE_INFO, flp::wide_from_utf8(text).c_str());
			});
		});
	}

	INT_PTR on_message(HWND wnd, UINT message, WPARAM wparam, LPARAM) {
		switch (message) {
		case WM_COMMAND:
			switch (LOWORD(wparam)) {
			case IDC_LOGIN:
				if (HIWORD(wparam) == BN_CLICKED) on_login();
				return TRUE;
			case IDC_REFRESH:
				if (HIWORD(wparam) == BN_CLICKED) refresh_status();
				return TRUE;
			case IDC_LOGOUT:
				if (HIWORD(wparam) == BN_CLICKED) on_logout();
				return TRUE;
			case IDC_REPORT_PLAYS:
				if (HIWORD(wparam) == BN_CLICKED) m_callback->on_state_changed();
				return TRUE;
			case IDC_BITRATE:
				if (HIWORD(wparam) == CBN_SELCHANGE) m_callback->on_state_changed();
				return TRUE;
			case IDC_SYNC:
				if (HIWORD(wparam) == CBN_SELCHANGE) m_callback->on_state_changed();
				return TRUE;
			case IDC_CACHE:
				if (HIWORD(wparam) == CBN_SELCHANGE) m_callback->on_state_changed();
				return TRUE;
			case IDC_CACHE_CLEAR:
				if (HIWORD(wparam) == BN_CLICKED) on_clear_cache();
				return TRUE;
			case IDC_PREFIX:
				if (HIWORD(wparam) == EN_CHANGE) m_callback->on_state_changed();
				return TRUE;
			default:
				break;
			}
			break;
		case WM_NCDESTROY:
			SetWindowLongPtrW(wnd, GWLP_USERDATA, 0);
			++m_status->generation;
			m_status->target = nullptr;
			m_wnd = nullptr;
			break;
		default:
			break;
		}
		(void)wparam;
		return FALSE;
	}

	void on_login() {
		if (g_login_open.exchange(true)) {
			set_status_text("A login window is already open. Complete or close it first.");
			return;
		}
		std::string error;
		std::intptr_t process = 0;
		if (flp::bridge_process::instance().launch_login(error, &process)) {
			if (process == 0) g_login_open = false; // cannot tell when it ends
			++m_status->generation; // keep a pending status probe from overwriting this
			set_status_text("A login window was opened. Complete the Spotify login there; "
							"the status updates when it closes.");
			if (process != 0) {
				// The status refreshes by itself once the login window closes.
				const std::shared_ptr<status_state> state = m_status;
				fb2k::splitTask([state, process] {
					// Ends the "login open" state on every path out.
					struct login_closed {
						~login_closed() { g_login_open = false; }
					} closed;
					// The bridge as the login began, before it can be saved:
					// which process serves the pipe, and on which account.
					flp::bridge_status before;
					std::string beforeError;
					const bool beforeProbed = flp::bridge_process::instance().probe(before, beforeError, 800);
					bool exited = false;
					try {
						exited = flp::wait_process_exit(process, flp::app_cancel_token());
					} catch (...) {
					}
					unsigned long code = 1;
					const bool loggedIn = exited && flp::process_exit_code(process, code) && code == 0;
					flp::close_process_handle(process);
					if (!exited || flp::app_is_quitting()) return;
					// A running bridge that is logged in keeps that account
					// until it restarts. Asked now: one that was not logged in
					// reads the saved login for this status and answers with
					// it. Two decisions:
					// - The bridge is kept when it answers on the saved
					//   account and Spotify has not refused its login: it keeps
					//   playing, and uses the new login for its next session
					//   (since 0.4.3 it reads the saved login again before each
					//   one). Otherwise ours is restarted (the next request
					//   starts it again with the saved login) unless it picks
					//   the login up itself; one of another process is left
					//   alone.
					// - What was read for the account so far stays valid only
					//   when, besides, the same bridge process served the pipe
					//   as the login began and was then on that account or not
					//   logged in. Otherwise it is dropped first, so nothing
					//   started under the last account reaches the new one.
					bool keepBridge = false;
					bool keepAccount = false;
					bool picksItUp = false;
					bool probed = false;
					if (loggedIn) {
						std::string saved;
						const bool known = read_saved_username(saved);
						flp::bridge_status now;
						std::string probeError;
						probed = flp::bridge_process::instance().probe(now, probeError, 800);
						if (probed && !now.logged_in && now.state != "connecting") {
							// The bridge rereads the login file at most once a
							// second: asked again after that before it is taken
							// as logged out.
							Sleep(1100);
							if (flp::app_is_quitting()) return;
							probed = flp::bridge_process::instance().probe(now, probeError, 800);
						}
						// A refused login (rejected, or no Premium) has no
						// playback to keep; a restart uses the new one at once.
						const bool refused = now.last_error_code == "not_logged_in" ||
							now.last_error_code == "premium_required";
						const bool sameProcess = beforeProbed && before.pid != 0 && now.pid == before.pid;
						const bool sameBefore = !before.logged_in || same_account(before.username, saved);
						keepBridge = probed && now.logged_in && known && same_account(now.username, saved) &&
							!refused;
						keepAccount = keepBridge && sameProcess && sameBefore;
						picksItUp = probed && !now.logged_in && now.state != "connecting";
					}
					if (loggedIn && !keepAccount) {
						flp::liked_cache_clear();
					}
					if (loggedIn && !keepBridge && !picksItUp) {
						const auto stopped = flp::bridge_process::instance().stop_owned();
						if (stopped == flp::bridge_process::stop_result::failed) {
							console::print("foo_librespot: logged in, but the bridge could not be "
										   "restarted; it keeps the previous login until it restarts");
						} else if (stopped == flp::bridge_process::stop_result::not_ours && probed) {
							console::print("foo_librespot: logged in; the running bridge belongs to "
										   "another process and keeps its account until it restarts");
						}
						// And again: anything started on the old bridge while
						// it stopped.
						flp::liked_cache_clear();
					}
					flp::liked_cache_refresh_async();
					fb2k::inMainThread([state] {
						HWND target = state->target.load();
						if (target == nullptr || !IsWindow(target)) return;
						auto* self = reinterpret_cast<preferences_instance*>(
							GetWindowLongPtrW(target, GWLP_USERDATA));
						if (self != nullptr) self->refresh_status();
					});
				});
			}
		} else {
			g_login_open = false;
			set_status_text("Could not start the login helper: " + error);
			popup_message::g_show(error.c_str(), "Spotify", popup_message::icon_error);
		}
	}

	void on_logout() {
		const int answer = MessageBoxW(m_wnd,
			L"Log out of Spotify? The stored login is deleted; use Log in... to sign in again.",
			L"Spotify", MB_OKCANCEL | MB_ICONQUESTION);
		if (answer != IDOK) return;
		++m_status->generation;
		set_status_text("Logging out...");
		const std::shared_ptr<status_state> state = m_status;
		fb2k::splitTask([state] {
			std::string error;
			bool ended = false;
			const bool ok = flp::log_out_spotify(error, &ended);
			if (flp::app_is_quitting()) return;
			fb2k::inMainThread([state, ok, ended, error] {
				if (ok || ended) console::print("foo_librespot: logged out of Spotify");
				HWND target = state->target.load();
				if (target == nullptr || !IsWindow(target)) return;
				auto* self = reinterpret_cast<preferences_instance*>(
					GetWindowLongPtrW(target, GWLP_USERDATA));
				if (self == nullptr) return;
				if (ok) {
					self->refresh_status();
				} else if (ended) {
					// Logged out; only the stored file is left (its text
					// starts "logged out, but ...").
					std::string text = error;
					if (!text.empty() && text[0] >= 'a' && text[0] <= 'z') text[0] = static_cast<char>(text[0] - 'a' + 'A');
					self->set_status_text(text);
				} else {
					self->set_status_text("Logging out failed: " + error);
				}
			});
		});
	}

	bool selected_report_plays() const {
		return IsDlgButtonChecked(m_wnd, IDC_REPORT_PLAYS) == BST_CHECKED;
	}

	void set_status_text(const std::string& text) {
		if (m_wnd == nullptr) return;
		SetDlgItemTextW(m_wnd, IDC_STATUS, flp::wide_from_utf8(text).c_str());
	}

	void refresh_status() {
		if (m_wnd == nullptr) return;
		set_status_text("Checking the bridge...");

		const uint64_t generation = ++m_status->generation;
		const std::shared_ptr<status_state> state = m_status;
		fb2k::splitTask([state, generation] {
			flp::bridge_status status;
			std::string error;
			std::string text;
			if (!flp::bridge_process::instance().probe(status, error, 800)) {
				text = "Bridge not running. It starts automatically when a Spotify track is "
					   "played; use Log in... to sign in first.";
			} else if (!status.logged_in && status.state == "connecting") {
				// 0.4.3: the stored login is still being read.
				text = "Bridge running, reading the stored login... Click Refresh in a moment.";
			} else if (!status.logged_in) {
				const std::string version =
					status.version.empty() ? std::string() : " v" + status.version;
				text = "Bridge running" + version + " but not logged in. Click Log in... to "
					   "sign in.";
			} else {
				text = "Bridge running, logged in as " + status.username;
				if (!status.country.empty()) text += " (" + status.country + ")";
				if (status.state == "error") {
					text += ". Spotify is unavailable";
					text += status.last_error.empty() ? "." : ": " + status.last_error + ".";
				} else if (status.state == "connected") {
					text += ". Spotify connected";
				} else {
					text += ". Connecting to Spotify...";
				}
				if (!status.version.empty()) text += " Bridge v" + status.version + ".";
			}

			fb2k::inMainThread([state, generation, text] {
				if (state->generation.load() != generation) return;
				HWND target = state->target.load();
				if (target == nullptr || !IsWindow(target)) return;
				SetDlgItemTextW(target, IDC_STATUS, flp::wide_from_utf8(text).c_str());
			});
		});
	}

	void set_bitrate_selection(int kbps) {
		int index = 2;
		if (kbps == 96) index = 0;
		else if (kbps == 160) index = 1;
		SendDlgItemMessageW(m_wnd, IDC_BITRATE, CB_SETCURSEL, static_cast<WPARAM>(index), 0);
	}

	int selected_bitrate() const {
		const LRESULT index = SendDlgItemMessageW(m_wnd, IDC_BITRATE, CB_GETCURSEL, 0, 0);
		switch (index) {
		case 0: return 96;
		case 1: return 160;
		default: return 320;
		}
	}

	void set_interval_selection(int minutes) {
		LRESULT index = 0;
		for (size_t i = 0; i < m_syncValues.size(); ++i) {
			if (m_syncValues[i] == minutes) {
				index = static_cast<LRESULT>(i);
				break;
			}
		}
		SendDlgItemMessageW(m_wnd, IDC_SYNC, CB_SETCURSEL, static_cast<WPARAM>(index), 0);
	}

	int selected_interval() const {
		const LRESULT index = SendDlgItemMessageW(m_wnd, IDC_SYNC, CB_GETCURSEL, 0, 0);
		if (index < 0 || static_cast<size_t>(index) >= m_syncValues.size()) {
			return flp::kDefaultSyncIntervalMinutes;
		}
		return m_syncValues[static_cast<size_t>(index)];
	}

	std::string prefix_text() const {
		const int length = GetWindowTextLengthW(GetDlgItem(m_wnd, IDC_PREFIX));
		if (length <= 0) return std::string();
		std::wstring wide(static_cast<size_t>(length) + 1, L'\0');
		GetWindowTextW(GetDlgItem(m_wnd, IDC_PREFIX), wide.data(), length + 1);
		wide.resize(static_cast<size_t>(length));
		return flp::utf8_from_wide(wide);
	}

	std::string effective_prefix_text() const {
		const std::string prefix = prefix_text();
		return prefix.empty() ? std::string(flp::kDefaultPlaylistPrefix) : prefix;
	}

	preferences_page_callback::ptr m_callback;
	fb2k::CCoreDarkModeHooks m_dark;
	HWND m_wnd = nullptr;
	std::vector<int> m_syncValues;
	std::vector<int> m_cacheValues;
	std::shared_ptr<status_state> m_status = std::make_shared<status_state>();
};

class preferences_page_spotify : public preferences_page_v3 {
public:
	const char* get_name() override { return "Spotify"; }
	GUID get_guid() override { return guid_preferences_page; }
	GUID get_parent_guid() override { return preferences_page::guid_tools; }

	preferences_page_instance::ptr instantiate(fb2k::hwnd_t parent,
		preferences_page_callback::ptr callback) override {
		return fb2k::service_new<preferences_instance>(static_cast<HWND>(parent), callback);
	}
};

static preferences_page_factory_t<preferences_page_spotify> g_preferences_page_factory;

} // namespace
