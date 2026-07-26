package visitorlogger

import (
	"context"
	"database/sql"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Chocola-X/GopherInk/core/plugin"
)

// ipLocation is a resolved geolocation for a single IP.
type ipLocation struct {
	IP      string
	Country string
	Region  string
	City    string
}

// The IP database is a plain SQLite file placed in the plugin data directory,
// opened read-only through the core SQLite driver. It is intentionally NOT
// bundled into the binary, so it can be swapped or updated independently.
//
// Expected schema (a single table resolves everything):
//
//	CREATE TABLE ip_ranges (
//	    start_ip INTEGER NOT NULL,  -- inclusive, IPv4 as uint32, IPv6 high 64 bits
//	    end_ip   INTEGER NOT NULL,  -- inclusive
//	    version  INTEGER NOT NULL,  -- 4 or 6
//	    country  TEXT,
//	    region   TEXT,
//	    city     TEXT
//	);
//	CREATE INDEX idx_ip_ranges_lookup ON ip_ranges (version, end_ip);
//
// A row matches when version = <4|6> AND start_ip <= key AND key <= end_ip.
// The key encoding must match ipSortKey below:
//   - IPv4: the 32-bit integer form of the address (0 .. 4294967295).
//   - IPv6: the high 64 bits of the address, then shifted into signed range by
//     subtracting 2^63, so ordinary signed-integer comparison stays monotonic.
//     This is country/region/city granularity, which is all this plugin needs.
//
// Databases that ship a different layout can be adapted by editing
// geoLookupQuery and ipSortKey; the rest of the plugin only depends on
// ipLocation.
const geoLookupQuery = `SELECT COALESCE(country,''), COALESCE(region,''), COALESCE(city,'') ` +
	`FROM ip_ranges WHERE version = ? AND start_ip <= ? AND end_ip >= ? ` +
	`ORDER BY end_ip ASC LIMIT 1`

// geoDB caches an opened read-only handle to the IP database keyed by path, so
// the file is not reopened for every panel load. A missing file is remembered as
// a nil handle to avoid repeated stat calls.
type geoDBHandle struct {
	db      *sql.DB
	modTime time.Time
	missing bool
}

var (
	geoDBMu    sync.Mutex
	geoDBCache = map[string]*geoDBHandle{}
)

// geoDatabasePath resolves the configured IP database file inside the plugin
// data directory. It returns ("", nil) when geolocation is disabled (blank file).
func geoDatabasePath(rt *plugin.Runtime, ctx context.Context, file string) (string, error) {
	file = trimmed(file)
	if file == "" {
		return "", nil
	}
	// Guard against path traversal: only a bare filename is allowed.
	if strings.ContainsAny(file, `/\`) || file == "." || file == ".." {
		return "", nil
	}
	if rt == nil || rt.PluginDataDir == nil {
		return "", nil
	}
	// PluginDataDir resolves the owner from the runtime in context. Ensure it is
	// present even when called outside a dispatched hook/route (for example from
	// AdminNotices), where the incoming context may not carry it.
	dir, err := rt.PluginDataDir(plugin.ContextWithRuntime(ctx, rt))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, file), nil
}

// geoDatabaseAvailable reports whether the configured IP database file exists.
func geoDatabaseAvailable(rt *plugin.Runtime, file string) bool {
	path, err := geoDatabasePath(rt, context.Background(), file)
	if err != nil || path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// openGeoDB returns a cached read-only handle to the IP database, reopening it
// when the file's modification time changes (so a swapped database is picked up
// without a restart). Returns nil when the file is absent or geolocation is off.
func openGeoDB(ctx context.Context, rt *plugin.Runtime, file string) *sql.DB {
	path, err := geoDatabasePath(rt, ctx, file)
	if err != nil || path == "" {
		return nil
	}
	info, statErr := os.Stat(path)
	if statErr != nil || info.IsDir() {
		return nil
	}

	geoDBMu.Lock()
	defer geoDBMu.Unlock()
	if handle, ok := geoDBCache[path]; ok {
		if !handle.missing && handle.db != nil && handle.modTime.Equal(info.ModTime()) {
			return handle.db
		}
		if handle.db != nil {
			_ = handle.db.Close()
		}
		delete(geoDBCache, path)
	}
	// Read-only, immutable open: the plugin never writes to the IP database.
	db, err := sql.Open("sqlite3", "file:"+path+"?mode=ro&immutable=1")
	if err != nil {
		geoDBCache[path] = &geoDBHandle{missing: true}
		return nil
	}
	db.SetMaxOpenConns(1)
	geoDBCache[path] = &geoDBHandle{db: db, modTime: info.ModTime()}
	return db
}

// resolveUnresolved looks up locations for every uncached IP visible in the
// window and caches each result (including empty ones, so a miss is not retried
// on every panel load). This is the cached-lazy strategy: each unique IP hits
// the IP database at most once, no matter how many visits it made.
func resolveUnresolved(ctx context.Context, rt *plugin.Runtime, file string, since int64) {
	ips, err := distinctUnresolvedIPs(ctx, rt, since, 2000)
	if err != nil || len(ips) == 0 {
		return
	}
	db := openGeoDB(ctx, rt, file)
	for _, ip := range ips {
		loc := ipLocation{IP: ip}
		if db != nil {
			if resolved, ok := lookupIP(ctx, db, ip); ok {
				loc.Country, loc.Region, loc.City = resolved.Country, resolved.Region, resolved.City
			}
		}
		// Cache even a blank result to stop repeated lookups; a later cache
		// refresh (or new database) re-resolves it.
		_ = upsertGeo(ctx, rt, loc)
	}
}

// lookupIP queries the IP database for a single address. It returns ok=false
// when no range matches, so the caller can still cache a blank entry.
func lookupIP(ctx context.Context, db *sql.DB, ip string) (ipLocation, bool) {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return ipLocation{}, false
	}
	version, key, ok := ipSortKey(parsed)
	if !ok {
		return ipLocation{}, false
	}
	var loc ipLocation
	err := db.QueryRowContext(ctx, geoLookupQuery, version, key, key).
		Scan(&loc.Country, &loc.Region, &loc.City)
	if err != nil {
		return ipLocation{}, false
	}
	loc.IP = ip
	if loc.Country == "" && loc.Region == "" && loc.City == "" {
		return loc, false
	}
	return loc, true
}

// ipSortKey converts an IP to (version, signed-64-bit key) for range comparison.
// IPv4 uses the 32-bit integer value; IPv6 uses the high 64 bits, offset into
// signed range so ordinary integer comparison stays monotonic.
func ipSortKey(ip net.IP) (version int, key int64, ok bool) {
	if v4 := ip.To4(); v4 != nil {
		u := uint32(v4[0])<<24 | uint32(v4[1])<<16 | uint32(v4[2])<<8 | uint32(v4[3])
		return 4, int64(u), true
	}
	v6 := ip.To16()
	if v6 == nil {
		return 0, 0, false
	}
	var high uint64
	for i := 0; i < 8; i++ {
		high = high<<8 | uint64(v6[i])
	}
	// Shift the unsigned high half into signed int64 space so that ordering by
	// the stored key matches numeric address ordering.
	return 6, int64(high - 1<<63), true
}
