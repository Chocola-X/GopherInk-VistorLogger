package visitorlogger

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/Chocola-X/GopherInk/core/plugin"
)

// visitRecord is a single logged visit joined with its cached location.
type visitRecord struct {
	ID        int64
	Created   int64
	IP        string
	Path      string
	Referer   string
	UserAgent string
	Bot       string
	Country   string
	Region    string
	City      string
}

// window is an inclusive time range for querying visits. A zero bound is open:
// Since <= 0 means "from the beginning" and Until <= 0 means "up to now".
type window struct {
	Since int64
	Until int64
}

// clause returns the "created" range predicate and its bound arguments. It always
// returns at least "1=1" so callers can append it unconditionally.
func (w window) clause() (string, []any) {
	var parts []string
	var args []any
	if w.Since > 0 {
		parts = append(parts, "created >= ?")
		args = append(args, w.Since)
	}
	if w.Until > 0 {
		parts = append(parts, "created <= ?")
		args = append(args, w.Until)
	}
	if len(parts) == 0 {
		return "1 = 1", nil
	}
	return strings.Join(parts, " AND "), args
}

// insertVisit stores one visit row. Geolocation is intentionally left out here;
// it is resolved lazily on the panel side and cached in the geo table.
func insertVisit(ctx context.Context, rt *plugin.Runtime, v visitRecord) error {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return err
	}
	table := rt.DatabaseTableName(visitTable)
	query := rt.RebindSQL(ctx, `INSERT INTO `+table+
		` (created, ip, path, referer, user_agent, bot) VALUES (?, ?, ?, ?, ?, ?)`)
	_, err = db.ExecContext(ctx, query, v.Created, v.IP, v.Path, v.Referer, v.UserAgent, v.Bot)
	return err
}

// deleteBefore removes visit rows created strictly before the cutoff timestamp
// and returns how many were deleted. A cutoff of zero or below is a no-op.
func deleteBefore(ctx context.Context, rt *plugin.Runtime, cutoff int64) (int64, error) {
	if cutoff <= 0 {
		return 0, nil
	}
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return 0, err
	}
	table := rt.DatabaseTableName(visitTable)
	res, err := db.ExecContext(ctx, rt.RebindSQL(ctx, `DELETE FROM `+table+` WHERE created < ?`), cutoff)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// applyAutoClean deletes records older than the configured age when the
// auto-clean option is enabled. It is best-effort: any error is ignored so a
// cleanup problem never blocks rendering the panel.
func applyAutoClean(ctx context.Context, rt *plugin.Runtime, cfg map[string]string) {
	if cfg["auto_clean"] != "1" {
		return
	}
	days := 0
	if n, err := strconv.Atoi(strings.TrimSpace(cfg["auto_clean_days"])); err == nil {
		days = n
	}
	if days <= 0 {
		return
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	_, _ = deleteBefore(ctx, rt, cutoff)
}

// summaryCounts holds the headline metrics shown on the panel.
type summaryCounts struct {
	Total     int64
	UniqueIPs int64
	Today     int64
	Bots      int64
}

func loadSummary(ctx context.Context, rt *plugin.Runtime, w window) (summaryCounts, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return summaryCounts{}, err
	}
	table := rt.DatabaseTableName(visitTable)
	where, args := w.clause()
	var out summaryCounts
	row := db.QueryRowContext(ctx, rt.RebindSQL(ctx,
		`SELECT COUNT(*), COUNT(DISTINCT ip), COALESCE(SUM(CASE WHEN bot <> '' THEN 1 ELSE 0 END), 0) FROM `+table+` WHERE `+where), args...)
	if err := row.Scan(&out.Total, &out.UniqueIPs, &out.Bots); err != nil {
		return summaryCounts{}, err
	}
	dayStart := time.Now().Truncate(24 * time.Hour).Unix()
	if err := db.QueryRowContext(ctx, rt.RebindSQL(ctx,
		`SELECT COUNT(*) FROM `+table+` WHERE created >= ?`), dayStart).Scan(&out.Today); err != nil {
		return summaryCounts{}, err
	}
	return out, nil
}

// countPair is a label/value tuple used for the ranking and trend charts.
type countPair struct {
	Label string
	Count int64
}

func loadTopPaths(ctx context.Context, rt *plugin.Runtime, w window, limit int) ([]countPair, error) {
	table := rt.DatabaseTableName(visitTable)
	where, args := w.clause()
	args = append(args, limit)
	return loadGroupedCounts(ctx, rt,
		`SELECT path, COUNT(*) AS c FROM `+table+` WHERE `+where+` GROUP BY path ORDER BY c DESC LIMIT ?`,
		args...)
}

// loadDailyTrend returns visit counts per day for the window, oldest first.
func loadDailyTrend(ctx context.Context, rt *plugin.Runtime, w window) ([]countPair, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	table := rt.DatabaseTableName(visitTable)
	where, args := w.clause()
	rows, err := db.QueryContext(ctx, rt.RebindSQL(ctx,
		`SELECT created FROM `+table+` WHERE `+where+` ORDER BY created ASC`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Bucket by local calendar day. Doing it in Go keeps the SQL dialect-neutral
	// instead of relying on database-specific date functions.
	counts := map[string]int64{}
	var order []string
	for rows.Next() {
		var created int64
		if err := rows.Scan(&created); err != nil {
			return nil, err
		}
		day := time.Unix(created, 0).Format("2006-01-02")
		if _, ok := counts[day]; !ok {
			order = append(order, day)
		}
		counts[day]++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]countPair, 0, len(order))
	for _, day := range order {
		out = append(out, countPair{Label: day, Count: counts[day]})
	}
	return out, nil
}

func loadGroupedCounts(ctx context.Context, rt *plugin.Runtime, query string, args ...any) ([]countPair, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, rt.RebindSQL(ctx, query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []countPair
	for rows.Next() {
		var pair countPair
		if err := rows.Scan(&pair.Label, &pair.Count); err != nil {
			return nil, err
		}
		out = append(out, pair)
	}
	return out, rows.Err()
}

// distinctUnresolvedIPs returns IPs that appear in the window but have no cached
// location yet, so the panel only resolves what it needs.
func distinctUnresolvedIPs(ctx context.Context, rt *plugin.Runtime, w window, limit int) ([]string, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	visits := rt.DatabaseTableName(visitTable)
	geo := rt.DatabaseTableName(geoTable)
	where, args := prefixedClause(w, "v.")
	args = append(args, limit)
	query := rt.RebindSQL(ctx,
		`SELECT DISTINCT v.ip FROM `+visits+` v LEFT JOIN `+geo+` g ON g.ip = v.ip `+
			`WHERE `+where+` AND g.ip IS NULL LIMIT ?`)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var ip string
		if err := rows.Scan(&ip); err != nil {
			return nil, err
		}
		out = append(out, ip)
	}
	return out, rows.Err()
}

// prefixedClause is window.clause with a table alias applied to the column, for
// joined queries where "created" must be qualified.
func prefixedClause(w window, prefix string) (string, []any) {
	where, args := w.clause()
	if where == "1 = 1" {
		return where, args
	}
	return strings.ReplaceAll(where, "created", prefix+"created"), args
}

// upsertGeo stores a resolved location for an IP. A blank location is still
// cached (with resolved timestamp) so a missing lookup is not retried forever.
func upsertGeo(ctx context.Context, rt *plugin.Runtime, loc ipLocation) error {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return err
	}
	geo := rt.DatabaseTableName(geoTable)
	// Portable upsert: delete then insert, so we avoid dialect-specific ON CONFLICT.
	if _, err := db.ExecContext(ctx, rt.RebindSQL(ctx, `DELETE FROM `+geo+` WHERE ip = ?`), loc.IP); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, rt.RebindSQL(ctx,
		`INSERT INTO `+geo+` (ip, country, region, city, resolved) VALUES (?, ?, ?, ?, ?)`),
		loc.IP, loc.Country, loc.Region, loc.City, time.Now().Unix())
	return err
}

// loadCountryCounts groups visits by cached country for the location chart.
// Visits without a cached location are grouped under an empty label so the
// caller can render them as "Unknown".
func loadCountryCounts(ctx context.Context, rt *plugin.Runtime, w window, limit int) ([]countPair, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	visits := rt.DatabaseTableName(visitTable)
	geo := rt.DatabaseTableName(geoTable)
	where, args := prefixedClause(w, "v.")
	args = append(args, limit)
	query := rt.RebindSQL(ctx,
		`SELECT COALESCE(g.country, '') AS country, COUNT(*) AS c FROM `+visits+` v `+
			`LEFT JOIN `+geo+` g ON g.ip = v.ip WHERE `+where+` `+
			`GROUP BY COALESCE(g.country, '') ORDER BY c DESC LIMIT ?`)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []countPair
	for rows.Next() {
		var pair countPair
		if err := rows.Scan(&pair.Label, &pair.Count); err != nil {
			return nil, err
		}
		out = append(out, pair)
	}
	return out, rows.Err()
}

// loadCountryList returns the distinct resolved countries in the window ordered
// by visit count, so the province selector can be populated from real data.
func loadCountryList(ctx context.Context, rt *plugin.Runtime, w window) ([]string, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	visits := rt.DatabaseTableName(visitTable)
	geo := rt.DatabaseTableName(geoTable)
	where, args := prefixedClause(w, "v.")
	query := rt.RebindSQL(ctx,
		`SELECT g.country, COUNT(*) AS c FROM `+visits+` v `+
			`JOIN `+geo+` g ON g.ip = v.ip WHERE `+where+` AND g.country <> '' `+
			`GROUP BY g.country ORDER BY c DESC`)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		var c int64
		if err := rows.Scan(&name, &c); err != nil {
			return nil, err
		}
		if trimmed(name) != "" {
			out = append(out, name)
		}
	}
	return out, rows.Err()
}

// loadRegionCounts groups visits within a country by region (province), for the
// province distribution chart. Rows with an empty region are grouped as unknown.
func loadRegionCounts(ctx context.Context, rt *plugin.Runtime, w window, country string, limit int) ([]countPair, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	visits := rt.DatabaseTableName(visitTable)
	geo := rt.DatabaseTableName(geoTable)
	where, args := prefixedClause(w, "v.")
	args = append(args, country, limit)
	query := rt.RebindSQL(ctx,
		`SELECT COALESCE(g.region, '') AS region, COUNT(*) AS c FROM `+visits+` v `+
			`JOIN `+geo+` g ON g.ip = v.ip WHERE `+where+` AND g.country = ? `+
			`GROUP BY COALESCE(g.region, '') ORDER BY c DESC LIMIT ?`)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []countPair
	for rows.Next() {
		var pair countPair
		if err := rows.Scan(&pair.Label, &pair.Count); err != nil {
			return nil, err
		}
		out = append(out, pair)
	}
	return out, rows.Err()
}

// countVisits returns the total number of visit rows in the window, for paging.
func countVisits(ctx context.Context, rt *plugin.Runtime, w window) (int64, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return 0, err
	}
	table := rt.DatabaseTableName(visitTable)
	where, args := w.clause()
	var total int64
	err = db.QueryRowContext(ctx, rt.RebindSQL(ctx, `SELECT COUNT(*) FROM `+table+` WHERE `+where), args...).Scan(&total)
	return total, err
}

// loadRecentVisits returns a page of visits joined with cached locations,
// newest first.
func loadRecentVisits(ctx context.Context, rt *plugin.Runtime, w window, limit, offset int) ([]visitRecord, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return nil, err
	}
	visits := rt.DatabaseTableName(visitTable)
	geo := rt.DatabaseTableName(geoTable)
	where, args := prefixedClause(w, "v.")
	args = append(args, limit, offset)
	query := rt.RebindSQL(ctx,
		`SELECT v.id, v.created, v.ip, v.path, COALESCE(v.referer,''), COALESCE(v.user_agent,''), COALESCE(v.bot,''), `+
			`COALESCE(g.country,''), COALESCE(g.region,''), COALESCE(g.city,'') `+
			`FROM `+visits+` v LEFT JOIN `+geo+` g ON g.ip = v.ip `+
			`WHERE `+where+` ORDER BY v.created DESC, v.id DESC LIMIT ? OFFSET ?`)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []visitRecord
	for rows.Next() {
		var v visitRecord
		if err := rows.Scan(&v.ID, &v.Created, &v.IP, &v.Path, &v.Referer, &v.UserAgent, &v.Bot,
			&v.Country, &v.Region, &v.City); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// clearGeoCache empties the location cache so entries are re-resolved against the
// current IP database. Returns the number of rows removed.
func clearGeoCache(ctx context.Context, rt *plugin.Runtime) (int64, error) {
	db, err := rt.OpenPluginDatabase(ctx)
	if err != nil {
		return 0, err
	}
	geo := rt.DatabaseTableName(geoTable)
	res, err := db.ExecContext(ctx, rt.RebindSQL(ctx, `DELETE FROM `+geo))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func trimmed(value string) string { return strings.TrimSpace(value) }
