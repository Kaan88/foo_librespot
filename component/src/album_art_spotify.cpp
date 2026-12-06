#include "stdafx.h"

#include "component_helpers.h"
#include "playback_rules.h"

#include "bridge/process.h"

#include <SDK/album_art.h>
#include <SDK/album_art_helpers.h>
#include <SDK/console.h>
#include <SDK/http_client.h>

#include <algorithm>
#include <chrono>
#include <filesystem>
#include <fstream>
#include <list>
#include <memory>
#include <mutex>
#include <unordered_map>
#include <vector>

namespace {

long long now_ms() {
	return std::chrono::duration_cast<std::chrono::milliseconds>(
		std::chrono::steady_clock::now().time_since_epoch()).count();
}

// One console line per kind of failure and minute; the rest is counted. A big
// playlist without network used to print one line per row.
void print_failure(const char* kind, const char* what) {
	static flp::rate_limiter limiter(60 * 1000);
	unsigned suppressed = 0;
	if (!limiter.allow(kind, now_ms(), suppressed)) return;
	pfc::string_formatter text;
	text << "foo_librespot: " << kind << " failed: " << what;
	if (suppressed > 0) text << " (" << suppressed << " similar messages suppressed)";
	console::print(text);
}

// Starts the bridge without the console line ensure_bridge_started prints:
// failures here go through print_failure.
void start_bridge(abort_callback& aborter) {
	flp::init_bridge_paths();
	flp::bridge_process::instance().ensure_running(flp::make_cancel(aborter));
}

namespace fs = std::filesystem;

// On-disk side of the art cache, so a fresh foobar2000 session doesn't fetch
// every cover again. Below <cache>\art:
//   <fnv64 of URL>.img  one downloaded image; its write time = last use
//   index.tsv           "t<TAB>track path<TAB>cover URL<TAB>artist URI" and
//                       "a<TAB>artist URI<TAB>image URL" lines, appended
// Spotify image URLs name immutable content, so entries never go stale; the
// folder is only pruned for size and age, once per session.
class art_disk {
public:
	static constexpr unsigned long long kMaxBytes = 256ull * 1024 * 1024;  // prune above...
	static constexpr unsigned long long kPruneTo = 192ull * 1024 * 1024;   // ...down to this
	static constexpr auto kMaxAge = std::chrono::hours(24 * 180);          // unused 180 days
	static constexpr uintmax_t kMaxIndexBytes = 16u * 1024u * 1024u;

	explicit art_disk(fs::path dir) : m_dir(std::move(dir)) {}

	bool usable() const { return !m_dir.empty(); }

	fs::path image_path(const std::string& url) const {
		unsigned long long hash = 14695981039346656037ull;
		for (const unsigned char c : url) { hash ^= c; hash *= 1099511628211ull; }
		wchar_t name[32];
		swprintf_s(name, L"%016llx.img", hash);
		return m_dir / name;
	}

	album_art_data_ptr read_image(const std::string& url) const {
		if (!usable()) return album_art_data_ptr();
		const fs::path file = image_path(url);
		HANDLE h = CreateFileW(file.c_str(), GENERIC_READ | FILE_WRITE_ATTRIBUTES, FILE_SHARE_READ,
			nullptr, OPEN_EXISTING, FILE_ATTRIBUTE_NORMAL, nullptr);
		if (h == INVALID_HANDLE_VALUE) return album_art_data_ptr();
		album_art_data_ptr result;
		LARGE_INTEGER size{};
		if (GetFileSizeEx(h, &size) && size.QuadPart > 0 && size.QuadPart < 32ll * 1024 * 1024) {
			std::vector<unsigned char> bytes(static_cast<size_t>(size.QuadPart));
			DWORD got = 0;
			if (ReadFile(h, bytes.data(), static_cast<DWORD>(bytes.size()), &got, nullptr) &&
				got == bytes.size()) {
				result = album_art_data_impl::g_create(bytes.data(), bytes.size());
				// Mark as used, so pruning removes the least recently used first.
				FILETIME now;
				GetSystemTimeAsFileTime(&now);
				SetFileTime(h, nullptr, nullptr, &now);
			}
		}
		CloseHandle(h);
		return result;
	}

	void write_image(const std::string& url, const void* data, size_t size) const {
		if (!usable()) return;
		std::error_code ec;
		fs::create_directories(m_dir, ec);
		const fs::path file = image_path(url);
		fs::path temp = file;
		temp += L".tmp";
		HANDLE h = CreateFileW(temp.c_str(), GENERIC_WRITE, 0, nullptr, CREATE_ALWAYS,
			FILE_ATTRIBUTE_NORMAL, nullptr);
		if (h == INVALID_HANDLE_VALUE) return;
		DWORD written = 0;
		const bool ok = WriteFile(h, data, static_cast<DWORD>(size), &written, nullptr) &&
			written == size;
		CloseHandle(h);
		if (!ok || !MoveFileExW(temp.c_str(), file.c_str(), MOVEFILE_REPLACE_EXISTING)) {
			DeleteFileW(temp.c_str());
		}
	}

	// Calls on_track / on_artist for each index line. Returns the line count.
	template <typename Track, typename Artist>
	size_t load_index(Track on_track, Artist on_artist) const {
		if (!usable()) return 0;
		std::ifstream in(m_dir / L"index.tsv", std::ios::binary);
		size_t lines = 0;
		std::string line;
		while (std::getline(in, line)) {
			++lines;
			if (!line.empty() && line.back() == '\r') line.pop_back();
			std::vector<std::string> parts;
			size_t start = 0;
			for (;;) {
				const size_t tab = line.find('\t', start);
				parts.push_back(line.substr(start, tab == std::string::npos ? std::string::npos : tab - start));
				if (tab == std::string::npos) break;
				start = tab + 1;
			}
			if (parts.size() == 4 && parts[0] == "t" && !parts[1].empty()) on_track(parts[1], parts[2], parts[3]);
			else if (parts.size() == 3 && parts[0] == "a" && !parts[1].empty()) on_artist(parts[1], parts[2]);
		}
		return lines;
	}

	void append_index(const std::string& line) const {
		if (!usable() || line.find('\n') != std::string::npos || line.find('\r') != std::string::npos) return;
		std::error_code ec;
		fs::create_directories(m_dir, ec);
		std::ofstream out(m_dir / L"index.tsv", std::ios::binary | std::ios::app);
		out << line << '\n';
	}

	void rewrite_index(const std::vector<std::string>& lines) const {
		if (!usable()) return;
		const fs::path file = m_dir / L"index.tsv";
		fs::path temp = file;
		temp += L".tmp";
		{
			std::ofstream out(temp, std::ios::binary | std::ios::trunc);
			for (const std::string& line : lines) out << line << '\n';
			if (!out) return;
		}
		if (!MoveFileExW(temp.c_str(), file.c_str(), MOVEFILE_REPLACE_EXISTING)) DeleteFileW(temp.c_str());
	}

	uintmax_t index_bytes() const {
		std::error_code ec;
		const uintmax_t size = fs::file_size(m_dir / L"index.tsv", ec);
		return ec ? 0 : size;
	}

	// Deletes images unused for kMaxAge, then the least recently used ones
	// while the folder is above kMaxBytes, down to kPruneTo.
	void prune() const {
		if (!usable()) return;
		struct entry { fs::path path; fs::file_time_type used; uintmax_t size; };
		std::vector<entry> images;
		unsigned long long total = 0;
		const auto cutoff = fs::file_time_type::clock::now() - kMaxAge;
		std::error_code ec;
		for (fs::directory_iterator it(m_dir, ec); !ec && it != fs::directory_iterator(); it.increment(ec)) {
			std::error_code fileError;
			if (!it->is_regular_file(fileError)) continue;
			const fs::path& path = it->path();
			if (path.extension() == L".tmp") { fs::remove(path, fileError); continue; }
			if (path.extension() != L".img") continue;
			const uintmax_t size = it->file_size(fileError);
			const auto used = it->last_write_time(fileError);
			if (fileError) continue;
			if (used < cutoff) { fs::remove(path, fileError); continue; }
			images.push_back({path, used, size});
			total += size;
		}
		if (total <= kMaxBytes) return;
		std::sort(images.begin(), images.end(),
			[](const entry& a, const entry& b) { return a.used < b.used; });
		for (const entry& image : images) {
			if (total <= kPruneTo) break;
			std::error_code removeError;
			if (fs::remove(image.path, removeError)) total -= image.size;
		}
	}

private:
	fs::path m_dir;
};

// Shared by all extractor instances (every playlist row opens its own): the
// downloaded images by URL, what each track's cover and artist are, and the
// artists' image URLs. Function-local statics, so nothing is built during
// DLL load; album_art_data_ptr is created on first use only. Backed by
// art_disk, loaded on first use.
class art_cache {
public:
	static art_cache& get() {
		static art_cache cache;
		return cache;
	}

	struct track_art {
		std::string cover_url;
		std::string artist_uri;
	};

	bool find_track(const std::string& path, track_art& out) {
		std::lock_guard<std::mutex> lock(m_mutex);
		load_locked();
		const auto it = m_tracks.find(path);
		if (it == m_tracks.end()) return false;
		out = it->second;
		return true;
	}

	void put_track(const std::string& path, const track_art& art) {
		std::lock_guard<std::mutex> lock(m_mutex);
		load_locked();
		if (m_tracks.size() >= kMaxTracks) m_tracks.clear();
		m_tracks[path] = art;
		// A lookup that found nothing stays in memory only; next session retries it.
		if (art.cover_url.empty() && art.artist_uri.empty()) return;
		m_disk.append_index("t\t" + path + "\t" + art.cover_url + "\t" + art.artist_uri);
	}

	// Empty string cached = the artist has no image.
	bool find_artist(const std::string& uri, std::string& url) {
		std::lock_guard<std::mutex> lock(m_mutex);
		load_locked();
		const auto it = m_artists.find(uri);
		if (it == m_artists.end()) return false;
		url = it->second;
		return true;
	}

	void put_artist(const std::string& uri, const std::string& url) {
		std::lock_guard<std::mutex> lock(m_mutex);
		load_locked();
		if (m_artists.size() >= kMaxArtists) m_artists.clear();
		m_artists[uri] = url;
		m_disk.append_index("a\t" + uri + "\t" + url);
	}

	album_art_data_ptr find_image(const std::string& url) {
		{
			std::lock_guard<std::mutex> lock(m_mutex);
			load_locked();
			const auto it = m_images.find(url);
			if (it != m_images.end()) {
				m_lru.splice(m_lru.begin(), m_lru, it->second.position);
				return it->second.data;
			}
		}
		// Disk read outside the lock; other rows keep going meanwhile.
		album_art_data_ptr data = m_disk.read_image(url);
		if (data.is_valid()) remember_image(url, data);
		return data;
	}

	void put_image(const std::string& url, const album_art_data_ptr& data) {
		m_disk.write_image(url, data->get_ptr(), data->get_size());
		remember_image(url, data);
	}

	void remember_image(const std::string& url, const album_art_data_ptr& data) {
		std::lock_guard<std::mutex> lock(m_mutex);
		if (m_images.count(url) != 0) return;
		m_lru.push_front(url);
		m_images[url] = image{data, m_lru.begin()};
		m_bytes += data->get_size();
		while (!m_lru.empty() && (m_images.size() > kMaxImages || m_bytes > kMaxBytes)) {
			const auto victim = m_images.find(m_lru.back());
			m_bytes -= victim->second.data->get_size();
			m_images.erase(victim);
			m_lru.pop_back();
		}
	}

	// A URL that failed is not retried for a while.
	bool recently_failed(const std::string& url) {
		std::lock_guard<std::mutex> lock(m_mutex);
		const auto it = m_failed.find(url);
		return it != m_failed.end() && now_ms() - it->second < kRetryMs;
	}

	void put_failed(const std::string& url) {
		std::lock_guard<std::mutex> lock(m_mutex);
		if (m_failed.size() >= kMaxTracks) m_failed.clear();
		m_failed[url] = now_ms();
	}

private:
	art_cache() : m_disk(disk_dir()) {}

	static fs::path disk_dir() {
		const std::string base = flp::default_cache_dir();
		if (base.empty()) return fs::path();
		return fs::path(flp::wide_from_utf8(base)) / L"art";
	}

	// First use in a session: read the index, compact it if it has grown well
	// past what it describes, and prune the images.
	void load_locked() {
		if (m_loaded) return;
		m_loaded = true;
		try {
			const size_t lines = m_disk.load_index(
				[this](const std::string& path, const std::string& cover, const std::string& artist) {
					if (m_tracks.size() < kMaxTracks || m_tracks.count(path) != 0) m_tracks[path] = {cover, artist};
				},
				[this](const std::string& uri, const std::string& url) {
					if (m_artists.size() < kMaxArtists || m_artists.count(uri) != 0) m_artists[uri] = url;
				});
			const size_t entries = m_tracks.size() + m_artists.size();
			if (lines > entries + entries / 2 + 1000 || m_disk.index_bytes() > art_disk::kMaxIndexBytes) {
				if (m_disk.index_bytes() > art_disk::kMaxIndexBytes) { m_tracks.clear(); m_artists.clear(); }
				std::vector<std::string> out;
				out.reserve(m_tracks.size() + m_artists.size());
				for (const auto& [path, art] : m_tracks) out.push_back("t\t" + path + "\t" + art.cover_url + "\t" + art.artist_uri);
				for (const auto& [uri, url] : m_artists) out.push_back("a\t" + uri + "\t" + url);
				m_disk.rewrite_index(out);
			}
			m_disk.prune();
		} catch (const std::exception& error) {
			print_failure("album art cache", error.what());
		}
	}

	static constexpr size_t kMaxImages = 96;
	static constexpr size_t kMaxBytes = 48u * 1024u * 1024u;
	static constexpr size_t kMaxTracks = 50000;
	static constexpr size_t kMaxArtists = 10000;

	art_disk m_disk;
	bool m_loaded = false;
	static constexpr long long kRetryMs = 5 * 60 * 1000;

	struct image {
		album_art_data_ptr data;
		std::list<std::string>::iterator position;
	};

	std::mutex m_mutex;
	std::unordered_map<std::string, track_art> m_tracks;
	std::unordered_map<std::string, std::string> m_artists;
	std::unordered_map<std::string, image> m_images;
	std::unordered_map<std::string, long long> m_failed;
	std::list<std::string> m_lru;
	size_t m_bytes = 0;
};

album_art_data_ptr download(const std::string& url, abort_callback& aborter) {
	art_cache& cache = art_cache::get();
	if (album_art_data_ptr cached = cache.find_image(url); cached.is_valid()) return cached;
	if (cache.recently_failed(url)) throw exception_album_art_not_found();

	try {
		http_request::ptr request = http_client::get()->create_request("GET");
		file::ptr reply = request->run(url.c_str(), aborter);

		std::vector<unsigned char> bytes;
		unsigned char buffer[64 * 1024];
		for (;;) {
			aborter.check();
			const size_t got = reply->read(buffer, sizeof(buffer), aborter);
			if (got == 0) break;
			bytes.insert(bytes.end(), buffer, buffer + got);
			if (bytes.size() > 32u * 1024u * 1024u) break; // sanity limit
		}
		if (bytes.empty()) throw exception_album_art_not_found();

		album_art_data_ptr data = album_art_data_impl::g_create(bytes.data(), bytes.size());
		cache.put_image(url, data);
		return data;
	} catch (const exception_aborted&) {
		throw;
	} catch (const exception_album_art_not_found&) {
		cache.put_failed(url);
		throw;
	} catch (const std::exception& error) {
		cache.put_failed(url);
		print_failure("album art download", error.what());
		throw exception_album_art_not_found();
	}
}

class album_art_instance_spotify : public album_art_extractor_instance {
public:
	explicit album_art_instance_spotify(art_cache::track_art art) : m_art(std::move(art)) {}

	album_art_data_ptr query(const GUID& what, abort_callback& aborter) override {
		if (what == album_art_ids::cover_front) {
			if (m_art.cover_url.empty()) throw exception_album_art_not_found();
			return download(m_art.cover_url, aborter);
		}
		if (what == album_art_ids::artist) {
			const std::string url = artist_image_url(aborter);
			if (url.empty()) throw exception_album_art_not_found();
			return download(url, aborter);
		}
		throw exception_album_art_not_found();
	}

private:
	// The first artist's picture, from the bridge's artist page (cached).
	std::string artist_image_url(abort_callback& aborter) {
		if (m_art.artist_uri.empty()) return std::string();
		art_cache& cache = art_cache::get();
		std::string url;
		if (cache.find_artist(m_art.artist_uri, url)) return url;
		try {
			start_bridge(aborter);
			const flp::artist_result artist =
				flp::bridge_client().artist(m_art.artist_uri, flp::make_cancel(aborter));
			url = artist.artist.image_url;
			cache.put_artist(m_art.artist_uri, url);
			return url;
		} catch (const flp::cancelled&) {
			throw exception_aborted();
		} catch (const exception_aborted&) {
			throw;
		} catch (const std::exception& error) {
			print_failure("artist picture lookup", error.what());
			return std::string();
		}
	}

	art_cache::track_art m_art;
};

class album_art_extractor_spotify : public album_art_extractor_v2 {
public:
	bool is_our_path(const char* p_path, const char* p_extension) override {
		(void)p_extension;
		return flp::is_spotify_track_path(p_path);
	}

	GUID get_guid() override { return flp::input_spotify_guid(); }

	album_art_extractor_instance_ptr open(file_ptr p_filehint, const char* p_path,
		abort_callback& aborter) override {
		(void)p_filehint;

		art_cache::track_art art;
		if (!art_cache::get().find_track(p_path, art)) {
			try {
				start_bridge(aborter);
				flp::bridge_client client;
				const std::vector<flp::track_info> tracks =
					client.info({p_path}, flp::make_cancel(aborter));
				if (!tracks.empty()) {
					art.cover_url = tracks.front().cover_url;
					if (!tracks.front().artist_uris.empty()) {
						art.artist_uri = tracks.front().artist_uris.front();
					}
				}
				art_cache::get().put_track(p_path, art);
			} catch (const flp::cancelled&) {
				throw exception_aborted();
			} catch (const exception_aborted&) {
				throw;
			} catch (const std::exception& error) {
				print_failure("album art lookup", error.what());
				throw exception_album_art_not_found();
			}
		}
		if (art.cover_url.empty() && art.artist_uri.empty()) throw exception_album_art_not_found();
		return fb2k::service_new<album_art_instance_spotify>(art);
	}
};

static service_factory_single_t<album_art_extractor_spotify> g_album_art_spotify_factory;

} // namespace
