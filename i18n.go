package visitorlogger

import (
	"fmt"
	"strings"
)

var zhCN = map[string]string{
	// Plugin metadata
	"Record front-end visits and analyze traffic, resolving IP geolocation on demand.": "记录前台访问并分析流量，按需查询 IP 归属地。",
	"Visitor Logs":       "访客日志",
	"Visitor statistics": "访客统计",
	"Traffic overview for the selected range. Geolocation is resolved on demand from the IP database.": "所选时间范围的流量概览。归属地信息按需从 IP 库查询补齐。",

	// Config groups and fields
	"General":            "基本设置",
	"Recording Rules":    "记录规则",
	"IP Database":        "IP 库",
	"Enable visit logging": "启用访问记录",
	"Record front-end visits. Disabling stops new records without deleting existing data.": "记录前台访问。关闭后不再新增记录，但不会删除已有数据。",
	"Record known crawlers": "记录已知爬虫",
	"When on, crawler visits are recorded and tagged; when off, they are skipped.": "开启时记录并标记爬虫访问；关闭时直接跳过。",
	"Records per page": "每页记录数",
	"Number of visit rows shown per page in the statistics table.": "统计表格每页显示的访问记录条数。",
	"Automatically clean old records": "自动清理历史记录",
	"Delete records older than the configured age before each statistics page load.": "每次打开统计页面前，删除超过设定天数的记录。",
	"Auto-clean age (days)": "自动清理天数",
	"Records older than this many days are removed when auto-clean is on.": "开启自动清理后，超过该天数的记录会被删除。",
	"Crawler keywords": "爬虫关键字",
	"One case-insensitive User-Agent keyword per line. A visit whose UA contains any keyword is treated as a crawler.": "每行一个不区分大小写的 User-Agent 关键字。UA 含任一关键字的访问将被视为爬虫。",
	"Ignored IP addresses": "忽略的 IP 地址",
	"One rule per line. Supports exact (192.168.1.1), wildcard (192.168.*.*), and CIDR (10.0.0.0/8). IPv4 and IPv6.": "每行一条规则。支持精确匹配（192.168.1.1）、通配符（192.168.*.*）和 CIDR（10.0.0.0/8），兼容 IPv4 与 IPv6。",
	"IP database filename": "IP 库文件名",
	"SQLite IP database placed in the plugin data directory. Swap or update the file without recompiling; leave blank to disable geolocation.": "放置在插件数据目录中的 SQLite 格式 IP 库。可直接替换或更新文件而无需重新编译；留空则关闭归属地查询。",

	// Admin action
	"Refresh geolocation cache": "刷新归属地缓存",
	"Clear cached IP locations so they are re-resolved against the current IP database.": "清空已缓存的 IP 归属地，使其根据当前 IP 库重新查询。",
	"unknown plugin action: %s": "未知的插件操作：%s",
	"unknown plugin page: %s":   "未知的插件页面：%s",
	"Cleared %d cached locations.": "已清空 %d 条归属地缓存。",

	// Notices
	"The IP database file was not found in the plugin data directory. Visits are still recorded, but locations will show as unknown until you add the file.": "插件数据目录中未找到 IP 库文件。访问仍会被记录，但在添加该文件前归属地将显示为未知。",

	// Stats panel
	"Visits":         "访问量",
	"Unique IPs":     "独立 IP",
	"Today":          "今日",
	"Crawlers":       "爬虫",
	"Daily visits":   "每日访问",
	"Top locations":  "归属地排行",
	"Province distribution": "省份分布",
	"Top pages":      "热门页面",
	"Unknown":        "未知",
	"Time":           "时间",
	"IP":             "IP",
	"Location":       "归属地",
	"Path":           "路径",
	"Visitor charts": "访客图表",
	"No visits recorded in this range yet.": "该时间范围内暂无访问记录。",
	"IP database not loaded; locations show as unknown. Add the IP database file to the plugin data directory to enable geolocation.": "未加载 IP 库，归属地显示为未知。将 IP 库文件放入插件数据目录即可启用归属地查询。",
	"Failed to load the chart library. Check the network connection.": "图表库加载失败，请检查网络连接。",

	// Data management card
	"Data range":    "数据范围",
	"Last 7 days":   "近 7 天",
	"Last 15 days":  "近 15 天",
	"Last 30 days":  "近 30 天",
	"All":           "全部",
	"All data":      "全部数据",
	"Last %d days":  "近 %d 天",
	"From":          "起始",
	"To":            "结束",
	"Apply range":   "应用范围",
	"Current":       "当前",
	"beginning":     "起始",
	"now":           "现在",
	"Clear records before": "清除此日期之前的记录",
	"Clear records":        "清除记录",
	"Delete all records before the selected date? This cannot be undone.": "确定删除所选日期之前的全部记录吗？此操作不可撤销。",
	"unsupported action":         "不支持的操作",
	"please choose a valid date": "请选择有效的日期",
	"clear records failed: %w":   "清除记录失败：%w",
	"Cleared %d records before %s.": "已清除 %s 之前的 %d 条记录。",

	// Pagination
	"Previous": "上一页",
	"Next":     "下一页",

	// Errors
	"load visit summary: %w":        "加载访问概览失败：%w",
	"encode chart data: %w":         "编码图表数据失败：%w",
	"render visitor statistics: %w": "渲染访客统计失败：%w",
}

func T(lang, key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if strings.EqualFold(lang, "zh-CN") || strings.EqualFold(lang, "zh_CN") || strings.HasPrefix(strings.ToLower(lang), "zh") {
		if value := strings.TrimSpace(zhCN[key]); value != "" {
			return value
		}
	}
	return key
}

// errUnknownAction builds a translated error for an unrecognized admin action.
func errUnknownAction(lang, action string) error {
	return fmt.Errorf(T(lang, "unknown plugin action: %s"), action)
}

// fmtCleared reports how many cached locations were removed.
func fmtCleared(lang string, n int64) string {
	return fmt.Sprintf(T(lang, "Cleared %d cached locations."), n)
}
