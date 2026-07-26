package visitorlogger

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	htmltemplate "html/template"
	"strconv"
	"strings"
	"time"

	"github.com/Chocola-X/GopherInk/core/plugin"
)

const statsPageName = "stats"

// statsWindowDays is the default look-back window for the panel.
const statsWindowDays = 30

func (visitorLogger) AdminPages() []plugin.AdminPage {
	return []plugin.AdminPage{{
		Name:        statsPageName,
		Label:       "Visitor statistics",
		Icon:        "insights",
		Title:       "Visitor statistics",
		Description: "Traffic overview for the recent window. Geolocation is resolved on demand from the IP database.",
	}}
}

// statsPageData is the model for the stats page template.
type statsPageData struct {
	Lang        string
	Summary     summaryCounts
	Recent      []recentRow
	WindowDays  int
	HasData     bool
	GeoActive   bool
	ChartJSON   htmltemplate.JS
	ChartSrcDoc htmltemplate.HTMLAttr
}

type recentRow struct {
	Time     string
	IP       string
	Location string
	Path     string
	Bot      string
}

// chartPayload is serialized to JSON and handed to the sandboxed iframe, which
// renders the ECharts figures. Keeping data and rendering inside the iframe is
// what isolates the third-party chart script from the admin shell.
type chartPayload struct {
	TrendLabels  []string `json:"trendLabels"`
	TrendValues  []int64  `json:"trendValues"`
	CountryNames []string `json:"countryNames"`
	CountryVals  []int64  `json:"countryValues"`
	PathNames    []string `json:"pathNames"`
	PathVals     []int64  `json:"pathValues"`
	Texts        chartText `json:"texts"`
}

type chartText struct {
	Trend   string `json:"trend"`
	Country string `json:"country"`
	Path    string `json:"path"`
	Visits  string `json:"visits"`
	Unknown string `json:"unknown"`
}

func (visitorLogger) RenderAdminPage(ctx context.Context, rt *plugin.Runtime, page string, rc plugin.AdminPageRenderContext) (htmltemplate.HTML, error) {
	lang := rt.Language(ctx)
	if page != statsPageName {
		return "", fmt.Errorf(T(lang, "unknown plugin page: %s"), page)
	}

	// Apply retention before reading, so the panel reflects the configured window.
	if days := atoiSafe(rc.Config["retention_days"]); days > 0 {
		_ = deleteOlderThan(ctx, rt, days)
	}

	since := time.Now().Add(-statsWindowDays * 24 * time.Hour).Unix()

	// Cached-lazy geolocation: resolve only IPs in the window that are not cached.
	geoFile := trimmed(rc.Config["geoip_file"])
	geoActive := geoFile != "" && geoDatabaseAvailable(rt, geoFile)
	if geoActive {
		resolveUnresolved(ctx, rt, geoFile, since)
	}

	summary, err := loadSummary(ctx, rt, since)
	if err != nil {
		return "", fmt.Errorf(T(lang, "load visit summary: %w"), err)
	}
	trend, _ := loadDailyTrend(ctx, rt, since)
	countries, _ := loadCountryCounts(ctx, rt, since, 15)
	paths, _ := loadTopPaths(ctx, rt, since, 15)
	recent, _ := loadRecentVisits(ctx, rt, since, 100)

	payload := chartPayload{
		Texts: chartText{
			Trend:   T(lang, "Daily visits"),
			Country: T(lang, "Top locations"),
			Path:    T(lang, "Top pages"),
			Visits:  T(lang, "Visits"),
			Unknown: T(lang, "Unknown"),
		},
	}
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

	chartJSON, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf(T(lang, "encode chart data: %w"), err)
	}

	data := statsPageData{
		Lang:        lang,
		Summary:     summary,
		Recent:      buildRecentRows(lang, recent),
		WindowDays:  statsWindowDays,
		HasData:     summary.Total > 0,
		GeoActive:   geoActive,
		ChartJSON:   htmltemplate.JS(chartJSON),
		ChartSrcDoc: htmltemplate.HTMLAttr(`srcdoc="` + htmltemplate.HTMLEscapeString(buildChartSrcDoc(lang)) + `"`),
	}

	var out bytes.Buffer
	if err := statsTemplate.Execute(&out, data); err != nil {
		return "", fmt.Errorf(T(lang, "render visitor statistics: %w"), err)
	}
	return htmltemplate.HTML(out.String()), nil
}

func buildRecentRows(lang string, records []visitRecord) []recentRow {
	rows := make([]recentRow, 0, len(records))
	for _, v := range records {
		location := strings.TrimSpace(strings.Join(nonEmpty(v.Country, v.Region, v.City), " "))
		if location == "" {
			location = T(lang, "Unknown")
		}
		rows = append(rows, recentRow{
			Time:     time.Unix(v.Created, 0).Format("2006-01-02 15:04:05"),
			IP:       maskIP(v.IP),
			Location: location,
			Path:     v.Path,
			Bot:      v.Bot,
		})
	}
	return rows
}

// maskIP anonymizes an address for display: the last IPv4 octet or the lower
// IPv6 halves are hidden, matching the reference plugin's privacy behavior.
func maskIP(ip string) string {
	ip = strings.TrimSpace(ip)
	if strings.Contains(ip, ".") {
		parts := strings.Split(ip, ".")
		if len(parts) == 4 {
			return parts[0] + "." + parts[1] + ".*.*"
		}
	}
	if strings.Contains(ip, ":") {
		parts := strings.Split(ip, ":")
		if len(parts) > 2 {
			return parts[0] + ":" + parts[1] + ":*"
		}
	}
	return ip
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

// statsTemplate renders the panel: MDUI summary cards, a sandboxed iframe that
// hosts the charts, and a recent-visit table. All dynamic values are escaped by
// html/template; the chart library and data live inside the iframe.
var statsTemplate = htmltemplate.Must(htmltemplate.New("stats").Funcs(htmltemplate.FuncMap{
	"T": T,
}).Parse(`
<div class="vl-panel">
  <div class="vl-summary">
    <mdui-card variant="filled" class="vl-summary-card">
      <span class="vl-summary-value">{{.Summary.Total}}</span>
      <span class="vl-summary-label">{{T .Lang "Visits"}} · {{.WindowDays}}{{T .Lang "d"}}</span>
    </mdui-card>
    <mdui-card variant="filled" class="vl-summary-card">
      <span class="vl-summary-value">{{.Summary.UniqueIPs}}</span>
      <span class="vl-summary-label">{{T .Lang "Unique IPs"}}</span>
    </mdui-card>
    <mdui-card variant="filled" class="vl-summary-card">
      <span class="vl-summary-value">{{.Summary.Today}}</span>
      <span class="vl-summary-label">{{T .Lang "Today"}}</span>
    </mdui-card>
    <mdui-card variant="filled" class="vl-summary-card">
      <span class="vl-summary-value">{{.Summary.Bots}}</span>
      <span class="vl-summary-label">{{T .Lang "Crawlers"}}</span>
    </mdui-card>
  </div>

  {{if not .GeoActive}}
  <p class="muted vl-note">{{T .Lang "IP database not loaded; locations show as unknown. Add the IP database file to the plugin data directory to enable geolocation."}}</p>
  {{end}}

  {{if .HasData}}
  <iframe class="vl-charts" title="{{T .Lang "Visitor charts"}}" sandbox="allow-scripts" referrerpolicy="no-referrer" {{.ChartSrcDoc}}></iframe>
  <script type="application/json" data-vl-chart-data>{{.ChartJSON}}</script>
  <script>
  (function () {
    var holder = document.currentScript.previousElementSibling;
    var frame = document.querySelector('.vl-charts');
    if (!frame || !holder) return;
    function post() {
      try { frame.contentWindow.postMessage(holder.textContent, '*'); } catch (e) {}
    }
    if (frame.contentWindow && frame.contentDocument && frame.contentDocument.readyState === 'complete') {
      post();
    }
    frame.addEventListener('load', post);
  })();
  </script>

  <mdui-card variant="outlined" class="vl-recent">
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
  </mdui-card>
  {{else}}
  <p class="muted vl-note">{{T .Lang "No visits recorded in this window yet."}}</p>
  {{end}}
</div>

<style>
.vl-summary { display: grid; grid-template-columns: repeat(4, 1fr); gap: 12px; margin-bottom: 18px; }
.vl-summary-card { display: flex; flex-direction: column; gap: 4px; padding: 16px; }
.vl-summary-value { font-size: 1.8rem; font-weight: 600; }
.vl-summary-label { color: rgba(0,0,0,.6); font-size: .85rem; }
.vl-charts { width: 100%; height: 760px; border: 0; border-radius: 12px; background: transparent; }
.vl-note { margin: 12px 0; }
.vl-recent { margin-top: 18px; padding: 8px; overflow-x: auto; }
.vl-table { width: 100%; border-collapse: collapse; font-size: .88rem; }
.vl-table th, .vl-table td { text-align: left; padding: 8px 10px; border-bottom: 1px solid rgba(0,0,0,.08); white-space: nowrap; }
.vl-table td:last-child { white-space: normal; word-break: break-all; }
.vl-bot { display: inline-block; margin-left: 6px; padding: 0 6px; border-radius: 6px; background: rgba(103,80,164,.14); font-size: .78rem; }
@media (max-width: 720px) { .vl-summary { grid-template-columns: repeat(2, 1fr); } }
</style>
`))

// buildChartSrcDoc returns the self-contained HTML document for the chart
// iframe. It loads ECharts from a CDN (with a graceful failure message) and
// renders three charts from data received via postMessage. Because it runs
// under sandbox="allow-scripts" without allow-same-origin, it cannot reach the
// admin DOM, cookies, or storage.
func buildChartSrcDoc(lang string) string {
	loadError := T(lang, "Failed to load the chart library. Check the network connection.")
	return `<!doctype html><html><head><meta charset="utf-8">
<style>
  html,body{margin:0;padding:0;font-family:system-ui,sans-serif;color:#333;}
  .grid{display:grid;grid-template-columns:1fr 1fr;gap:16px;padding:4px;}
  .cell{background:rgba(255,255,255,.6);border-radius:12px;padding:8px;}
  .full{grid-column:1 / -1;}
  .chart{width:100%;height:340px;}
  .err{padding:24px;color:#b3261e;text-align:center;}
  @media (max-width:700px){.grid{grid-template-columns:1fr;}}
</style></head><body>
<div class="grid">
  <div class="cell full"><div id="trend" class="chart"></div></div>
  <div class="cell"><div id="country" class="chart"></div></div>
  <div class="cell"><div id="paths" class="chart"></div></div>
</div>
<div id="err" class="err" style="display:none">` + htmltemplate.HTMLEscapeString(loadError) + `</div>
<script src="https://cdn.jsdelivr.net/npm/echarts@5/dist/echarts.min.js"></script>
<script>
(function(){
  var pending=null;
  function render(data){
    if(!window.echarts){ pending=data; return; }
    var trend=echarts.init(document.getElementById('trend'));
    trend.setOption({title:{text:data.texts.trend,left:8,top:4,textStyle:{fontSize:14}},
      tooltip:{trigger:'axis'},grid:{left:48,right:16,top:44,bottom:32},
      xAxis:{type:'category',data:data.trendLabels},yAxis:{type:'value'},
      series:[{type:'line',smooth:true,areaStyle:{},data:data.trendValues,name:data.texts.visits}]});
    var country=echarts.init(document.getElementById('country'));
    country.setOption({title:{text:data.texts.country,left:8,top:4,textStyle:{fontSize:14}},
      tooltip:{trigger:'item'},series:[{type:'pie',radius:['40%','70%'],
      data:data.countryNames.map(function(n,i){return {name:n,value:data.countryValues[i]};})}]});
    var paths=echarts.init(document.getElementById('paths'));
    paths.setOption({title:{text:data.texts.path,left:8,top:4,textStyle:{fontSize:14}},
      tooltip:{trigger:'axis'},grid:{left:48,right:16,top:44,bottom:60},
      xAxis:{type:'category',data:data.pathNames,axisLabel:{rotate:40,interval:0,fontSize:10}},
      yAxis:{type:'value'},series:[{type:'bar',data:data.pathValues,name:data.texts.visits}]});
    window.addEventListener('resize',function(){trend.resize();country.resize();paths.resize();});
  }
  window.addEventListener('message',function(e){
    var data; try{ data=JSON.parse(e.data);}catch(err){return;}
    render(data);
  });
  window.addEventListener('load',function(){
    if(!window.echarts){ document.getElementById('err').style.display='block'; return; }
    if(pending){ render(pending); pending=null; }
  });
})();
</script></body></html>`
}
