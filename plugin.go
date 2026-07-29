// Package visitorlogger records front-end visits into the plugin's own database
// and resolves IP geolocation lazily against a swappable, data-directory IP
// database. It demonstrates the GopherInk plugin database, request lifecycle
// hook, native admin UI, and sandboxed iframe chart rendering.
package visitorlogger

import (
	"context"

	"github.com/Chocola-X/GopherInk/core/plugin"
)

const pluginName = "visitor-logger"

// visitTable and geoTable are logical names; the concrete, prefixed table names
// are always resolved through Runtime.DatabaseTableName so they match what the
// core created for this plugin's storage mode.
const (
	visitTable = "visits"
	geoTable   = "ip_geo"
)

type visitorLogger struct{}

func init() { plugin.Register(visitorLogger{}) }

func (visitorLogger) Name() string    { return pluginName }
func (visitorLogger) Version() string { return "0.1.0" }
func (visitorLogger) Description() string {
	return "Record front-end visits and analyze traffic, resolving IP geolocation on demand."
}

func (visitorLogger) Info() plugin.PluginInfo {
	return plugin.PluginInfo{
		Name:             pluginName,
		Version:          "0.1.0",
		Author:           "GopherInk",
		Description:      "Record front-end visits and analyze traffic, resolving IP geolocation on demand.",
		Homepage:         "https://gopherink.nekopara.uk",
		RequireGopherInk: "0.5.0",
	}
}

func (visitorLogger) Init(m *plugin.Manager) {
	m.RegisterRuntimeHook(plugin.HookRequestAfter, logVisit)
	m.RegisterAdminMenu(plugin.AdminMenuItem{
		Label: "Visitor Logs",
		URL:   "/admin/plugins/" + pluginName + "/config?tab=" + statsPageName,
		Icon:  "insights",
	})
}

func (visitorLogger) Translate(lang, key string) string { return T(lang, key) }

// DatabaseTables declares the visit log and the IP geolocation cache. The cache
// keeps each unique IP's resolved location so the swappable IP database is
// queried at most once per address, keeping visit rows small.
func (visitorLogger) DatabaseTables() []plugin.TableDefinition {
	return []plugin.TableDefinition{
		{
			Name: visitTable,
			Columns: []plugin.ColumnDefinition{
				{Name: "id", Type: plugin.ColInt64, Primary: true, AutoInc: true},
				{Name: "created", Type: plugin.ColInt64},
				{Name: "ip", Type: plugin.ColVarchar, Length: 64},
				{Name: "path", Type: plugin.ColVarchar, Length: 255},
				{Name: "referer", Type: plugin.ColVarchar, Length: 255, Nullable: true},
				{Name: "user_agent", Type: plugin.ColText, Nullable: true},
				{Name: "bot", Type: plugin.ColVarchar, Length: 32, Nullable: true},
			},
			Indexes: []plugin.IndexDefinition{
				{Name: "created", Columns: []string{"created"}},
				{Name: "ip", Columns: []string{"ip"}},
			},
		},
		{
			Name: geoTable,
			Columns: []plugin.ColumnDefinition{
				{Name: "ip", Type: plugin.ColVarchar, Length: 64, Primary: true},
				{Name: "country", Type: plugin.ColVarchar, Length: 100, Nullable: true},
				{Name: "region", Type: plugin.ColVarchar, Length: 100, Nullable: true},
				{Name: "city", Type: plugin.ColVarchar, Length: 100, Nullable: true},
				{Name: "resolved", Type: plugin.ColInt64},
			},
		},
	}
}

func (visitorLogger) DatabaseVersion() int { return 1 }

func (visitorLogger) ConfigSchema() []plugin.FieldSchema {
	return []plugin.FieldSchema{
		{Name: "enabled", Label: "Enable visit logging", Group: "General", Type: plugin.FieldCheckbox, Default: "1",
			Description: "Record front-end visits. Disabling stops new records without deleting existing data.", Wide: true},
		{Name: "log_bots", Label: "Record known crawlers", Group: "General", Type: plugin.FieldCheckbox, Default: "1",
			Description: "When on, crawler visits are recorded and tagged; when off, they are skipped.", Wide: true},
		{Name: "page_size", Label: "Records per page", Group: "General", Type: plugin.FieldNumber, Default: "100",
			Min: "10", Max: "1000", Step: "10", Description: "Number of visit rows shown per page in the statistics table."},
		{Name: "auto_clean", Label: "Automatically clean old records", Group: "General", Type: plugin.FieldCheckbox, Default: "0",
			Description: "Delete records older than the configured age before each statistics page load.", Wide: true},
		{Name: "auto_clean_days", Label: "Auto-clean age (days)", Group: "General", Type: plugin.FieldNumber, Default: "180",
			Min: "1", Max: "3650", Step: "1", Description: "Records older than this many days are removed when auto-clean is on.",
			ShowWhenField: "auto_clean", ShowWhenValue: "1"},
		{Name: "bot_list", Label: "Crawler keywords", Group: "Recording Rules", Type: plugin.FieldTextarea,
			Default:     "bot\nspider\ncrawl\nslurp\nbaiduspider\ngooglebot\nbingbot\nsogou\nyandex",
			Description: "One case-insensitive User-Agent keyword per line. A visit whose UA contains any keyword is treated as a crawler.", Wide: true},
		{Name: "ignore_ips", Label: "Ignored IP addresses", Group: "Recording Rules", Type: plugin.FieldTextarea,
			Description: "One rule per line. Supports exact (192.168.1.1), wildcard (192.168.*.*), and CIDR (10.0.0.0/8). IPv4 and IPv6.", Wide: true},
		{Name: "geoip_file", Label: "IP database filename", Group: "IP Database", Type: plugin.FieldText, Default: "geoip.db",
			Description: "SQLite IP database placed in the plugin data directory. Swap or update the file without recompiling; leave blank to disable geolocation.", Wide: true},
	}
}

func (visitorLogger) AdminActions() []plugin.AdminAction {
	return []plugin.AdminAction{{
		Name:        "clear-geo-cache",
		Label:       "Refresh geolocation cache",
		Icon:        "refresh",
		Variant:     "outlined",
		Description: "Clear cached IP locations so they are re-resolved against the current IP database.",
	}}
}

func (visitorLogger) HandleAdminAction(ctx context.Context, rt *plugin.Runtime, action string) (plugin.AdminNotice, error) {
	lang := rt.Language(ctx)
	if action != "clear-geo-cache" {
		return plugin.AdminNotice{}, errUnknownAction(lang, action)
	}
	n, err := clearGeoCache(ctx, rt)
	if err != nil {
		return plugin.AdminNotice{}, err
	}
	return plugin.AdminNotice{
		Type:    plugin.NoticeSuccess,
		Mode:    plugin.NoticeSnackbar,
		Message: fmtCleared(lang, n),
	}, nil
}

func (visitorLogger) AdminNotices(ctx context.Context, rt *plugin.Runtime, values map[string]string) []plugin.AdminNotice {
	if values["enabled"] != "1" {
		return nil
	}
	file := trimmed(values["geoip_file"])
	if file == "" {
		return nil
	}
	if !geoDatabaseAvailable(rt, file) {
		lang := rt.Language(ctx)
		return []plugin.AdminNotice{{
			Type:    plugin.NoticeWarning,
			Mode:    plugin.NoticeCard,
			Message: T(lang, "The IP database file was not found in the plugin data directory. Visits are still recorded, but locations will show as unknown until you add the file."),
		}}
	}
	return nil
}
