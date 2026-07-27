package visitorlogger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Chocola-X/GopherInk/core/plugin"
)

const statsPageName = "stats"

const (
	// defaultPageSize is used when the configured page size is missing or invalid.
	defaultPageSize = 100
	// defaultClearDays is the pre-filled cutoff for the manual clear-records form.
	defaultClearDays = 30
	// fallbackSeedColor mirrors the core admin default (MDUI seed) when no custom
	// admin primary color is configured.
	fallbackSeedColor = "#6750a4"
)

func (visitorLogger) AdminPages() []plugin.AdminPage {
	return []plugin.AdminPage{{
		Name:        statsPageName,
		Label:       "Visitor statistics",
		Icon:        "insights",
		Title:       "Visitor statistics",
		Description: "Traffic overview for the selected range. Geolocation is resolved on demand from the IP database.",
	}}
}

// statsPageData is the model for the stats page template.
type statsPageData struct {
	Lang         string
	Summary      summaryCounts
	Recent       []recentRow
	HasData      bool
	GeoActive    bool
	ChartSrcDoc  htmltemplate.HTMLAttr
	CSRF         string
	ActionURL    string
	RangeLabel   string
	Presets      []rangePreset
	CustomFrom   string
	CustomTo     string
	IsCustom     bool
	ClearDefault string
	Pager        pagerView
}

// rangePreset is one quick-filter button in the data-management card.
type rangePreset struct {
	Days   int
	Label  string
	URL    string
	Active bool
}

// pagerView describes the recent-visit table pagination state.
type pagerView struct {
	Page       int
	PageSize   int
	Total      int64
	TotalPages int
	HasPrev    bool
	HasNext    bool
	PrevURL    string
	NextURL    string
	RangeStart int64
	RangeEnd   int64
}

type recentRow struct {
	Time     string
	IP       string
	Location string
	Path     string
	Bot      string
}

// regionSlice is one province/region slice for the distribution pie.
type regionSlice struct {
	Name  string `json:"name"`
	Value int64  `json:"value"`
}

// chartPayload is serialized to JSON and handed to the sandboxed iframe, which
// renders the ECharts figures. Keeping data and rendering inside the iframe is
// what isolates the third-party chart script from the admin shell. Colors are
// derived server-side from the admin theme seed because the sandboxed iframe
// cannot read the parent's MDUI CSS variables.
type chartPayload struct {
	TrendLabels    []string                 `json:"trendLabels"`
	TrendValues    []int64                  `json:"trendValues"`
	CountryNames   []string                 `json:"countryNames"`
	CountryVals    []int64                  `json:"countryValues"`
	PathNames      []string                 `json:"pathNames"`
	PathVals       []int64                  `json:"pathValues"`
	Regions        map[string][]regionSlice `json:"regions"`
	Countries      []string                 `json:"countries"`
	DefaultCountry string                   `json:"defaultCountry"`
	Palette        []string                 `json:"palette"`
	Primary        string                   `json:"primary"`
	Texts          chartText                `json:"texts"`
}

type chartText struct {
	Trend    string `json:"trend"`
	Country  string `json:"country"`
	Province string `json:"province"`
	Path     string `json:"path"`
	Visits   string `json:"visits"`
	Unknown  string `json:"unknown"`
}

// statsFilter is the resolved view state parsed from the page query string.
type statsFilter struct {
	Window   window
	IsCustom bool
	Preset   int // preset days when a quick filter is active, 0 for "all"
	FromStr  string
	ToStr    string
	Page     int
}

// parseStatsFilter turns the page query values into a time window and page. The
// query is the generic map the core now passes into AdminPageRenderContext.
func parseStatsFilter(q map[string][]string, loc *time.Location) statsFilter {
	get := func(key string) string {
		if vals := q[key]; len(vals) > 0 {
			return strings.TrimSpace(vals[0])
		}
		return ""
	}
	f := statsFilter{Page: 1}
	if p, err := strconv.Atoi(get("page")); err == nil && p > 1 {
		f.Page = p
	}

	from, to := get("from"), get("to")
	if from != "" || to != "" {
		// Custom range: interpret dates in the site timezone, end date inclusive.
		f.IsCustom = true
		f.FromStr, f.ToStr = from, to
		if t, ok := parseLocalDate(from, loc, false); ok {
			f.Window.Since = t
		}
		if t, ok := parseLocalDate(to, loc, true); ok {
			f.Window.Until = t
		}
		return f
	}

	// Preset window. Absent or "all" means no lower bound.
	switch days := get("window"); days {
	case "", "all":
		f.Preset = 0
	default:
		if n, err := strconv.Atoi(days); err == nil && n > 0 {
			f.Preset = n
			f.Window.Since = time.Now().Add(-time.Duration(n) * 24 * time.Hour).Unix()
		}
	}
	return f
}

// parseLocalDate parses YYYY-MM-DD in loc. When endOfDay is true it returns the
// last second of that day so a "to" bound is inclusive.
func parseLocalDate(value string, loc *time.Location, endOfDay bool) (int64, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	t, err := time.ParseInLocation("2006-01-02", value, loc)
	if err != nil {
		return 0, false
	}
	if endOfDay {
		t = t.Add(24*time.Hour - time.Second)
	}
	return t.Unix(), true
}

func (v visitorLogger) RenderAdminPage(ctx context.Context, rt *plugin.Runtime, page string, rc plugin.AdminPageRenderContext) (htmltemplate.HTML, error) {
	lang := rt.Language(ctx)
	if page != statsPageName {
		return "", fmt.Errorf(T(lang, "unknown plugin page: %s"), page)
	}

	// Enforce automatic retention before reading, so the panel reflects it.
	applyAutoClean(ctx, rt, rc.Config)

	loc := time.Local
	filter := parseStatsFilter(rc.Query, loc)
	win := filter.Window
	pageSize := configuredPageSize(rc.Config)

	// Cached-lazy geolocation: resolve only IPs in the window that are not cached.
	geoFile := trimmed(rc.Config["geoip_file"])
	geoActive := geoFile != "" && geoDatabaseAvailable(rt, geoFile)
	if geoActive {
		resolveUnresolved(ctx, rt, geoFile, win)
	}

	summary, err := loadSummary(ctx, rt, win)
	if err != nil {
		return "", fmt.Errorf(T(lang, "load visit summary: %w"), err)
	}
	trend, _ := loadDailyTrend(ctx, rt, win)
	countries, _ := loadCountryCounts(ctx, rt, win, 15)
	paths, _ := loadTopPaths(ctx, rt, win, 15)

	total, _ := countVisits(ctx, rt, win)
	pager := buildPager(rc.Query, filter.Page, pageSize, total)
	offset := (pager.Page - 1) * pageSize
	recent, _ := loadRecentVisits(ctx, rt, win, pageSize, offset)

	payload := chartPayload{
		Primary: adminSeedColor(ctx, rt),
		Texts: chartText{
			Trend:    T(lang, "Daily visits"),
			Country:  T(lang, "Top locations"),
			Province: T(lang, "Province distribution"),
			Path:     T(lang, "Top pages"),
			Visits:   T(lang, "Visits"),
			Unknown:  T(lang, "Unknown"),
		},
	}
	payload.Palette = chartPalette(payload.Primary, 12)
	for _, p := range trend {
		payload.TrendLabels = append(payload.TrendLabels, p.Label)
		payload.TrendValues = append(payload.TrendValues, p.Count)
	}
	for _, c := range countries {
		name := c.Label
		if strings.TrimSpace(name) == "" {
			name = T(lang, "Unknown")
		}
		payload.CountryNames = append(payload.CountryNames, name)
		payload.CountryVals = append(payload.CountryVals, c.Count)
	}
	for _, p := range paths {
		payload.PathNames = append(payload.PathNames, p.Label)
		payload.PathVals = append(payload.PathVals, p.Count)
	}
	payload.Regions, payload.Countries = buildRegionData(ctx, rt, win, lang)
	payload.DefaultCountry = matchDefaultCountry(payload.Countries)

	chartJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf(T(lang, "encode chart data: %w"), err)
	}

	data := statsPageData{
		Lang:         lang,
		Summary:      summary,
		Recent:       buildRecentRows(lang, recent, loc),
		HasData:      summary.Total > 0,
		GeoActive:    geoActive,
		ChartSrcDoc:  htmltemplate.HTMLAttr(`srcdoc="` + htmltemplate.HTMLEscapeString(buildChartSrcDoc(lang, string(chartJSON))) + `"`),
		CSRF:         rc.CSRF,
		ActionURL:    statsActionURL,
		RangeLabel:   rangeLabel(lang, filter),
		Presets:      buildPresets(lang, filter),
		CustomFrom:   filter.FromStr,
		CustomTo:     filter.ToStr,
		IsCustom:     filter.IsCustom,
		ClearDefault: defaultClearDate(loc),
		Pager:        pager,
	}

	var out bytes.Buffer
	if err := statsTemplate.Execute(&out, data); err != nil {
		return "", fmt.Errorf(T(lang, "render visitor statistics: %w"), err)
	}
	return htmltemplate.HTML(out.String()), nil
}

// buildRegionData loads per-country province counts for the distribution pie.
// Countries and provinces are capped to keep the baked payload bounded; the
// selector switches between them entirely inside the iframe, no round-trip.
func buildRegionData(ctx context.Context, rt *plugin.Runtime, win window, lang string) (map[string][]regionSlice, []string) {
	countries, _ := loadCountryList(ctx, rt, win)
	if len(countries) > 20 {
		countries = countries[:20]
	}
	regions := make(map[string][]regionSlice, len(countries))
	ordered := make([]string, 0, len(countries))
	for _, c := range countries {
		rc, _ := loadRegionCounts(ctx, rt, win, c, 15)
		slices := make([]regionSlice, 0, len(rc))
		for _, p := range rc {
			name := strings.TrimSpace(p.Label)
			if name == "" {
				name = T(lang, "Unknown")
			}
			slices = append(slices, regionSlice{Name: name, Value: p.Count})
		}
		regions[c] = slices
		ordered = append(ordered, c)
	}
	return regions, ordered
}

// matchDefaultCountry picks the province chart's initial country. It prefers a
// China-like name (the IP database may spell it "中国", "China", "CN", ...) and
// otherwise falls back to the most-visited country.
func matchDefaultCountry(countries []string) string {
	for _, c := range countries {
		if isChinaName(c) {
			return c
		}
	}
	if len(countries) > 0 {
		return countries[0]
	}
	return ""
}

func isChinaName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	if strings.Contains(name, "中国") || strings.Contains(name, "中华") {
		return true
	}
	switch n {
	case "china", "cn", "chn", "prc", "p.r.china", "people's republic of china":
		return true
	}
	return strings.HasPrefix(n, "china")
}

// adminSeedColor reads the admin appearance seed color so charts share the MDUI
// theme. Falls back to the core default when unset or unreadable.
func adminSeedColor(ctx context.Context, rt *plugin.Runtime) string {
	if rt == nil || rt.Option == nil {
		return fallbackSeedColor
	}
	raw, err := rt.Option(ctx, "admin_appearance")
	if err != nil || strings.TrimSpace(raw) == "" {
		return fallbackSeedColor
	}
	var values map[string]string
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return fallbackSeedColor
	}
	if c := normalizeHexColor(values["admin_custom_primary"]); c != "" {
		return c
	}
	if c := normalizeHexColor(values["admin_primary_preset"]); c != "" {
		return c
	}
	return fallbackSeedColor
}

func normalizeHexColor(value string) string {
	value = strings.TrimSpace(value)
	if len(value) != 7 || value[0] != '#' {
		return ""
	}
	for _, r := range value[1:] {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return ""
		}
	}
	return strings.ToLower(value)
}

// chartPalette derives a cohesive categorical palette from the theme seed by
// rotating the hue in HSL space (golden-angle steps for good separation) while
// keeping saturation and lightness in a chart-friendly range.
func chartPalette(seedHex string, n int) []string {
	if n < 1 {
		n = 1
	}
	h, _, _ := hexToHSL(seedHex)
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hue := math.Mod(h+float64(i)*137.508, 360)
		out = append(out, hslToHex(hue, 0.62, 0.55))
	}
	return out
}

func hexToHSL(hex string) (h, s, l float64) {
	hex = normalizeHexColor(hex)
	if hex == "" {
		hex = fallbackSeedColor
	}
	ri, _ := strconv.ParseInt(hex[1:3], 16, 0)
	gi, _ := strconv.ParseInt(hex[3:5], 16, 0)
	bi, _ := strconv.ParseInt(hex[5:7], 16, 0)
	r := float64(ri) / 255
	g := float64(gi) / 255
	b := float64(bi) / 255
	max := math.Max(r, math.Max(g, b))
	min := math.Min(r, math.Min(g, b))
	l = (max + min) / 2
	if max == min {
		return 0, 0, l
	}
	d := max - min
	if l > 0.5 {
		s = d / (2 - max - min)
	} else {
		s = d / (max + min)
	}
	switch max {
	case r:
		h = (g - b) / d
		if g < b {
			h += 6
		}
	case g:
		h = (b-r)/d + 2
	default:
		h = (r-g)/d + 4
	}
	return h * 60, s, l
}

func hslToHex(h, s, l float64) string {
	h = math.Mod(h, 360) / 360
	var r, g, b float64
	if s == 0 {
		r, g, b = l, l, l
	} else {
		var q float64
		if l < 0.5 {
			q = l * (1 + s)
		} else {
			q = l + s - l*s
		}
		p := 2*l - q
		r = hueToRGB(p, q, h+1.0/3.0)
		g = hueToRGB(p, q, h)
		b = hueToRGB(p, q, h-1.0/3.0)
	}
	return fmt.Sprintf("#%02x%02x%02x", clamp8(r), clamp8(g), clamp8(b))
}

func hueToRGB(p, q, t float64) float64 {
	if t < 0 {
		t += 1
	}
	if t > 1 {
		t -= 1
	}
	switch {
	case t < 1.0/6.0:
		return p + (q-p)*6*t
	case t < 1.0/2.0:
		return q
	case t < 2.0/3.0:
		return p + (q-p)*(2.0/3.0-t)*6
	default:
		return p
	}
}

func clamp8(v float64) int {
	n := int(math.Round(v * 255))
	if n < 0 {
		return 0
	}
	if n > 255 {
		return 255
	}
	return n
}

// statsActionURL and statsBaseURL are the native plugin page endpoints; the
// stats tab lives at .../config?tab=stats.
const (
	statsBaseURL   = "/admin/plugins/" + pluginName + "/config"
	statsActionURL = statsBaseURL + "?tab=" + statsPageName
)

// statsURL builds a same-page URL carrying the current filter query plus any
// overrides, so quick filters and pagination preserve one another.
func statsURL(base map[string][]string, overrides map[string]string) string {
	q := url.Values{}
	q.Set("tab", statsPageName)
	for _, key := range []string{"window", "from", "to", "page"} {
		if vals := base[key]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
			q.Set(key, strings.TrimSpace(vals[0]))
		}
	}
	for key, value := range overrides {
		if value == "" {
			q.Del(key)
			continue
		}
		q.Set(key, value)
	}
	return statsBaseURL + "?" + q.Encode()
}

func buildPresets(lang string, filter statsFilter) []rangePreset {
	defs := []struct {
		days  int
		label string
	}{
		{7, T(lang, "Last 7 days")},
		{15, T(lang, "Last 15 days")},
		{30, T(lang, "Last 30 days")},
		{0, T(lang, "All")},
	}
	out := make([]rangePreset, 0, len(defs))
	for _, d := range defs {
		override := map[string]string{"page": "", "from": "", "to": ""}
		if d.days == 0 {
			override["window"] = ""
		} else {
			override["window"] = strconv.Itoa(d.days)
		}
		active := !filter.IsCustom && filter.Preset == d.days
		out = append(out, rangePreset{
			Days:   d.days,
			Label:  d.label,
			URL:    statsURLFromScratch(override),
			Active: active,
		})
	}
	return out
}

// statsURLFromScratch builds a stats URL from overrides only (no carried state),
// used by quick-filter buttons that reset paging and custom range.
func statsURLFromScratch(overrides map[string]string) string {
	q := url.Values{}
	q.Set("tab", statsPageName)
	for key, value := range overrides {
		if value == "" {
			continue
		}
		q.Set(key, value)
	}
	return statsBaseURL + "?" + q.Encode()
}

func buildPager(base map[string][]string, page, pageSize int, total int64) pagerView {
	totalPages := 1
	if pageSize > 0 {
		totalPages = int((total + int64(pageSize) - 1) / int64(pageSize))
	}
	if totalPages < 1 {
		totalPages = 1
	}
	if page > totalPages {
		page = totalPages
	}
	if page < 1 {
		page = 1
	}
	pv := pagerView{
		Page:       page,
		PageSize:   pageSize,
		Total:      total,
		TotalPages: totalPages,
		HasPrev:    page > 1,
		HasNext:    page < totalPages,
	}
	if total > 0 {
		pv.RangeStart = int64((page-1)*pageSize) + 1
		end := int64(page) * int64(pageSize)
		if end > total {
			end = total
		}
		pv.RangeEnd = end
	}
	if pv.HasPrev {
		pv.PrevURL = statsURL(base, map[string]string{"page": strconv.Itoa(page - 1)})
	}
	if pv.HasNext {
		pv.NextURL = statsURL(base, map[string]string{"page": strconv.Itoa(page + 1)})
	}
	return pv
}

func rangeLabel(lang string, filter statsFilter) string {
	if filter.IsCustom {
		from := filter.FromStr
		to := filter.ToStr
		if from == "" {
			from = T(lang, "beginning")
		}
		if to == "" {
			to = T(lang, "now")
		}
		return from + " ~ " + to
	}
	switch filter.Preset {
	case 0:
		return T(lang, "All data")
	default:
		return fmt.Sprintf(T(lang, "Last %d days"), filter.Preset)
	}
}

func configuredPageSize(cfg map[string]string) int {
	n := atoiSafe(cfg["page_size"])
	if n < 1 {
		return defaultPageSize
	}
	if n > 1000 {
		n = 1000
	}
	return n
}

func defaultClearDate(loc *time.Location) string {
	return time.Now().In(loc).Add(-defaultClearDays * 24 * time.Hour).Format("2006-01-02")
}

// HandleAdminPageAction handles POST actions from the stats page: clearing
// records before a chosen date. CSRF is enforced by the admin middleware.
func (visitorLogger) HandleAdminPageAction(ctx context.Context, rt *plugin.Runtime, page string, form map[string][]string) (plugin.AdminPageActionResult, error) {
	lang := rt.Language(ctx)
	if page != statsPageName {
		return plugin.AdminPageActionResult{}, fmt.Errorf(T(lang, "unknown plugin page: %s"), page)
	}
	if firstForm(form, "action") != "clear-records" {
		return plugin.AdminPageActionResult{}, errors.New(T(lang, "unsupported action"))
	}
	dateStr := firstForm(form, "before")
	cutoff, ok := parseLocalDate(dateStr, time.Local, false)
	if !ok {
		return plugin.AdminPageActionResult{}, errors.New(T(lang, "please choose a valid date"))
	}
	n, err := deleteBefore(ctx, rt, cutoff)
	if err != nil {
		return plugin.AdminPageActionResult{}, fmt.Errorf(T(lang, "clear records failed: %w"), err)
	}
	return plugin.AdminPageActionResult{
		Notice: plugin.AdminNotice{
			Type:    plugin.NoticeSuccess,
			Mode:    plugin.NoticeSnackbar,
			Message: fmt.Sprintf(T(lang, "Cleared %d records before %s."), n, dateStr),
		},
	}, nil
}

func firstForm(form map[string][]string, key string) string {
	if vals := form[key]; len(vals) > 0 {
		return strings.TrimSpace(vals[0])
	}
	return ""
}

func buildRecentRows(lang string, records []visitRecord, loc *time.Location) []recentRow {
	rows := make([]recentRow, 0, len(records))
	for _, v := range records {
		location := strings.TrimSpace(strings.Join(nonEmpty(v.Country, v.Region, v.City), " "))
		if location == "" {
			location = T(lang, "Unknown")
		}
		rows = append(rows, recentRow{
			Time:     time.Unix(v.Created, 0).In(loc).Format("2006-01-02 15:04:05"),
			IP:       v.IP,
			Location: location,
			Path:     v.Path,
			Bot:      v.Bot,
		})
	}
	return rows
}

func nonEmpty(values ...string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if trimmed(v) != "" {
			out = append(out, v)
		}
	}
	return out
}

func atoiSafe(value string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(value))
	return n
}

// statsTemplate renders the panel: MDUI summary cards, a data-management card
// (quick filters + custom range on one row, clear-records), a sandboxed iframe
// hosting the charts, and a paginated recent-visit table. All dynamic values are
// escaped by html/template; the chart library and data live inside the iframe.
// Card surfaces use MDUI color variables so they follow the active theme.
var statsTemplate = htmltemplate.Must(htmltemplate.New("stats").Funcs(htmltemplate.FuncMap{
	"T": T,
}).Parse(`
<div class="vl-panel">
  <div class="vl-summary">
    <div class="vl-card vl-summary-card">
      <span class="vl-summary-value">{{.Summary.Total}}</span>
      <span class="vl-summary-label">{{T .Lang "Visits"}}</span>
    </div>
    <div class="vl-card vl-summary-card">
      <span class="vl-summary-value">{{.Summary.UniqueIPs}}</span>
      <span class="vl-summary-label">{{T .Lang "Unique IPs"}}</span>
    </div>
    <div class="vl-card vl-summary-card">
      <span class="vl-summary-value">{{.Summary.Today}}</span>
      <span class="vl-summary-label">{{T .Lang "Today"}}</span>
    </div>
    <div class="vl-card vl-summary-card">
      <span class="vl-summary-value">{{.Summary.Bots}}</span>
      <span class="vl-summary-label">{{T .Lang "Crawlers"}}</span>
    </div>
  </div>

  <div class="vl-card vl-manage">
    <div class="vl-manage-row">
      <span class="vl-manage-title">{{T .Lang "Data range"}}</span>
      <div class="vl-preset-group">
        {{range .Presets}}
        <mdui-button variant="{{if .Active}}filled{{else}}outlined{{end}}" href="{{.URL}}">{{.Label}}</mdui-button>
        {{end}}
      </div>
      <form method="get" action="{{.ActionURL}}" class="vl-range-form">
        <input type="hidden" name="tab" value="stats">
        <mdui-text-field type="date" name="from" label="{{T .Lang "From"}}" value="{{.CustomFrom}}" class="vl-date"></mdui-text-field>
        <mdui-text-field type="date" name="to" label="{{T .Lang "To"}}" value="{{.CustomTo}}" class="vl-date"></mdui-text-field>
        <mdui-button type="submit" variant="tonal"><mdui-icon slot="icon" name="filter_alt"></mdui-icon>{{T .Lang "Apply range"}}</mdui-button>
      </form>
    </div>
    <div class="vl-manage-foot">
      <span class="vl-current-range">{{T .Lang "Current"}}: {{.RangeLabel}}</span>
      <form method="post" action="{{.ActionURL}}" class="vl-clear-form" onsubmit="return confirm('{{T .Lang "Delete all records before the selected date? This cannot be undone."}}');">
        <input type="hidden" name="_csrf" value="{{.CSRF}}">
        <input type="hidden" name="action" value="clear-records">
        <mdui-text-field type="date" name="before" label="{{T .Lang "Clear records before"}}" value="{{.ClearDefault}}" class="vl-date"></mdui-text-field>
        <mdui-button type="submit" variant="outlined" class="vl-danger"><mdui-icon slot="icon" name="delete_sweep"></mdui-icon>{{T .Lang "Clear records"}}</mdui-button>
      </form>
    </div>
  </div>

  {{if not .GeoActive}}
  <p class="muted vl-note">{{T .Lang "IP database not loaded; locations show as unknown. Add the IP database file to the plugin data directory to enable geolocation."}}</p>
  {{end}}

  {{if .HasData}}
  <div class="vl-card vl-charts-card">
    <iframe class="vl-charts" title="{{T .Lang "Visitor charts"}}" sandbox="allow-scripts" referrerpolicy="no-referrer" {{.ChartSrcDoc}}></iframe>
  </div>

  <div class="vl-card vl-recent">
    <table class="vl-table">
      <thead>
        <tr>
          <th>{{T .Lang "Time"}}</th>
          <th>{{T .Lang "IP"}}</th>
          <th>{{T .Lang "Location"}}</th>
          <th>{{T .Lang "Path"}}</th>
        </tr>
      </thead>
      <tbody>
        {{range .Recent}}
        <tr>
          <td>{{.Time}}</td>
          <td>{{.IP}}</td>
          <td>{{.Location}}</td>
          <td>{{.Path}}{{if .Bot}} <span class="vl-bot">{{.Bot}}</span>{{end}}</td>
        </tr>
        {{end}}
      </tbody>
    </table>
    <div class="vl-pager">
      <span class="vl-pager-info">{{.Pager.RangeStart}}–{{.Pager.RangeEnd}} / {{.Pager.Total}}</span>
      <span class="vl-pager-nav">
        {{if .Pager.HasPrev}}<mdui-button variant="text" href="{{.Pager.PrevURL}}"><mdui-icon slot="icon" name="chevron_left"></mdui-icon>{{T .Lang "Previous"}}</mdui-button>{{end}}
        <span class="vl-pager-page">{{.Pager.Page}} / {{.Pager.TotalPages}}</span>
        {{if .Pager.HasNext}}<mdui-button variant="text" href="{{.Pager.NextURL}}">{{T .Lang "Next"}}<mdui-icon slot="icon" name="chevron_right"></mdui-icon></mdui-button>{{end}}
      </span>
    </div>
  </div>
  {{else}}
  <p class="muted vl-note">{{T .Lang "No visits recorded in this range yet."}}</p>
  {{end}}
</div>

<style>
/* Shared card surface matching the core admin panels: same MDUI surface color
   and the inherited --admin-card-opacity, so plugin cards match the configured
   backend transparency instead of MDUI's opaque filled surface. */
.vl-card { border: 1px solid rgba(var(--mdui-color-outline-variant), 0.72); border-radius: 8px; background: rgba(var(--mdui-color-surface-container), var(--admin-card-opacity, 0.84)); box-shadow: 0 6px 20px rgba(15, 23, 42, 0.12); box-sizing: border-box; }
.vl-panel { width: 100%; }
.vl-summary { display: grid; grid-template-columns: repeat(4, 1fr); gap: 12px; margin-bottom: 18px; }
.vl-summary-card { display: flex; flex-direction: column; gap: 4px; padding: 16px; }
.vl-summary-value { font-size: 1.8rem; font-weight: 600; color: rgb(var(--mdui-color-on-surface)); }
.vl-summary-label { color: rgb(var(--mdui-color-on-surface-variant)); font-size: .85rem; }
.vl-manage { display: block; width: 100%; padding: 16px; margin-bottom: 18px; }
.vl-manage-row { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; }
.vl-manage-title { font-weight: 600; color: rgb(var(--mdui-color-on-surface)); }
.vl-preset-group { display: flex; flex-wrap: wrap; gap: 8px; }
.vl-range-form { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; }
.vl-manage-foot { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 12px; margin-top: 14px; }
.vl-clear-form { display: flex; flex-wrap: wrap; align-items: center; gap: 12px; }
.vl-date { width: 170px; }
.vl-current-range { color: rgb(var(--mdui-color-on-surface-variant)); font-size: .85rem; }
.vl-danger { --mdui-color-primary: var(--mdui-color-error); }
.vl-charts-card { display: block; width: 100%; margin-top: 18px; padding: 8px; }
.vl-charts { display: block; width: 100%; height: 1180px; border: 0; border-radius: 8px; background: transparent; }
.vl-note { margin: 12px 0; }
.vl-recent { display: block; width: 100%; margin-top: 18px; padding: 8px; overflow-x: auto; }
.vl-table { width: 100%; table-layout: auto; border-collapse: collapse; font-size: .88rem; color: rgb(var(--mdui-color-on-surface)); }
.vl-table th, .vl-table td { text-align: left; padding: 8px 10px; border-bottom: 1px solid rgb(var(--mdui-color-outline-variant)); white-space: nowrap; }
.vl-table th { color: rgb(var(--mdui-color-on-surface-variant)); font-weight: 600; }
.vl-table th:last-child, .vl-table td:last-child { width: 100%; white-space: normal; word-break: break-all; }
.vl-bot { display: inline-block; margin-left: 6px; padding: 0 6px; border-radius: 6px; background: rgb(var(--mdui-color-primary-container)); color: rgb(var(--mdui-color-on-primary-container)); font-size: .78rem; }
.vl-pager { display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: 10px; padding: 12px 6px 4px; }
.vl-pager-info { color: rgb(var(--mdui-color-on-surface-variant)); font-size: .85rem; }
.vl-pager-nav { display: flex; align-items: center; gap: 8px; }
.vl-pager-page { font-size: .85rem; color: rgb(var(--mdui-color-on-surface)); }
@media (max-width: 720px) { .vl-summary { grid-template-columns: repeat(2, 1fr); } .vl-date { width: 100%; } }
</style>
`))

// buildChartSrcDoc bakes the chart data directly into the iframe document. The
// data is embedded as a JSON <script> block rather than delivered via
// postMessage, so the charts render on first load without depending on any
// parent-side script (which would not run when the admin shell swaps this page
// in via PJAX). The iframe is its own browsing context, so its own scripts
// always run. Colors come baked-in from the theme seed because the sandboxed
// iframe cannot read the parent's MDUI CSS variables; axis/text colors follow
// prefers-color-scheme so the charts stay legible in light and dark.
func buildChartSrcDoc(lang, chartJSON string) string {
	loadError := T(lang, "Failed to load the chart library. Check the network connection.")
	return `<!doctype html><html><head><meta charset="utf-8">
<style>
  html,body{margin:0;padding:0;font-family:system-ui,sans-serif;color:#333;background:transparent;}
  @media (prefers-color-scheme:dark){ body{color:#ddd;} }
  .grid{display:grid;grid-template-columns:1fr 1fr;gap:16px;padding:4px;}
  .cell{background:transparent;border-radius:12px;padding:8px;box-sizing:border-box;}
  .full{grid-column:1 / -1;}
  .cell-head{display:flex;align-items:center;justify-content:space-between;gap:8px;padding:4px 6px 0;}
  .cell-head span{font-size:14px;font-weight:600;}
  .cell-head select{font:inherit;padding:3px 8px;border-radius:8px;border:1px solid rgba(128,128,128,.4);background:transparent;color:inherit;max-width:55%;}
  .chart{width:100%;height:340px;}
  .paths-chart{height:420px;}
  .err{padding:24px;color:#b3261e;text-align:center;}
  @media (max-width:700px){.grid{grid-template-columns:1fr;}}
</style></head><body>
<div class="grid">
  <div class="cell full"><div id="trend" class="chart"></div></div>
  <div class="cell"><div id="country" class="chart"></div></div>
  <div class="cell">
    <div class="cell-head"><span id="province-title"></span><select id="country-sel" aria-label="country"></select></div>
    <div id="province" class="chart"></div>
  </div>
  <div class="cell full"><div id="paths" class="paths-chart"></div></div>
</div>
<div id="err" class="err" style="display:none">` + htmltemplate.HTMLEscapeString(loadError) + `</div>
<script id="vl-data" type="application/json">` + chartJSON + `</script>
<script src="https://cdn.jsdelivr.net/npm/echarts@5/dist/echarts.min.js"></script>
<script>
(function(){
  var data;
  try{ data=JSON.parse(document.getElementById('vl-data').textContent); }catch(e){ return; }
  function axisColor(){ return window.matchMedia && window.matchMedia('(prefers-color-scheme:dark)').matches ? '#ccc' : '#555'; }
  var charts=[];
  function initChart(id){ var c=echarts.init(document.getElementById(id)); charts.push(c); return c; }
  function pieData(names,vals){ return names.map(function(n,i){return {name:n,value:vals[i]};}); }
  function render(){
    if(!window.echarts){ document.getElementById('err').style.display='block'; return; }
    var ac=axisColor();
    var textStyle={color:ac};
    var trend=initChart('trend');
    trend.setOption({color:[data.primary],textStyle:textStyle,
      title:{text:data.texts.trend,left:8,top:4,textStyle:{fontSize:14,color:ac}},
      tooltip:{trigger:'axis'},grid:{left:48,right:16,top:44,bottom:32},
      xAxis:{type:'category',data:data.trendLabels,axisLabel:{color:ac}},
      yAxis:{type:'value',axisLabel:{color:ac}},
      series:[{type:'line',smooth:true,areaStyle:{opacity:.25},itemStyle:{color:data.primary},data:data.trendValues,name:data.texts.visits}]});
    var country=initChart('country');
    country.setOption({color:data.palette,textStyle:textStyle,
      title:{text:data.texts.country,left:8,top:4,textStyle:{fontSize:14,color:ac}},
      tooltip:{trigger:'item'},legend:{show:false},
      series:[{type:'pie',radius:['40%','70%'],center:['50%','56%'],
        data:pieData(data.countryNames,data.countryValues)}]});
    document.getElementById('province-title').textContent=data.texts.province;
    var province=initChart('province');
    function renderProvince(country){
      var slices=(data.regions&&data.regions[country])||[];
      province.setOption({color:data.palette,textStyle:textStyle,
        tooltip:{trigger:'item'},legend:{show:false},
        series:[{type:'pie',radius:['40%','70%'],center:['50%','56%'],data:slices}]},true);
    }
    var sel=document.getElementById('country-sel');
    (data.countries||[]).forEach(function(c){
      var o=document.createElement('option'); o.value=c; o.textContent=c;
      if(c===data.defaultCountry){o.selected=true;} sel.appendChild(o);
    });
    if(!data.countries||!data.countries.length){ sel.style.display='none'; }
    sel.addEventListener('change',function(){ renderProvince(sel.value); });
    renderProvince(data.defaultCountry);
    var paths=initChart('paths');
    paths.setOption({color:[data.primary],textStyle:textStyle,
      title:{text:data.texts.path,left:8,top:4,textStyle:{fontSize:14,color:ac}},
      tooltip:{trigger:'axis'},grid:{left:48,right:16,top:44,bottom:110},
      xAxis:{type:'category',data:data.pathNames,axisLabel:{rotate:40,interval:0,fontSize:10,color:ac}},
      yAxis:{type:'value',axisLabel:{color:ac}},
      series:[{type:'bar',itemStyle:{color:data.primary},data:data.pathValues,name:data.texts.visits}]});
    window.addEventListener('resize',function(){ charts.forEach(function(c){c.resize();}); });
  }
  if(document.readyState==='complete'||document.readyState==='interactive'){ render(); }
  else{ window.addEventListener('DOMContentLoaded',render); }
  window.addEventListener('load',function(){ if(window.echarts&&!charts.length){ render(); } });
})();
</script></body></html>`
}
