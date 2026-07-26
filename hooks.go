package visitorlogger

import (
	"context"
	"log"
	"net"
	"strings"
	"time"

	"github.com/Chocola-X/GopherInk/core/plugin"
)

// logVisit handles request.after. It runs asynchronously after the response is
// sent (the core dispatches this hook in a goroutine), so all database work
// happens off the request path. Only the IP, path, referer and user agent are
// stored; geolocation is resolved lazily when the admin panel is viewed.
func logVisit(ctx context.Context, rt *plugin.Runtime, value any) (any, error) {
	payload, ok := value.(plugin.RequestPayload)
	if !ok {
		return value, nil
	}
	// Skip static assets, admin traffic and non-GET requests: only count real
	// front-end page views.
	if payload.Static || payload.Admin || (payload.Method != "" && payload.Method != "GET") {
		return value, nil
	}

	cfg, err := rt.Config(ctx, pluginName)
	if err != nil || cfg["enabled"] != "1" {
		return value, nil
	}

	ip := normalizeIP(payload.IP)
	if ip == "" {
		return value, nil
	}
	if ipMatchesRules(ip, cfg["ignore_ips"]) {
		return value, nil
	}

	bot := matchBot(payload.UserAgent, cfg["bot_list"])
	if bot != "" && cfg["log_bots"] != "1" {
		return value, nil
	}

	if err := insertVisit(ctx, rt, visitRecord{
		Created:   time.Now().Unix(),
		IP:        ip,
		Path:      truncate(payload.Path, 255),
		Referer:   truncate(payload.Referer, 255),
		UserAgent: truncate(payload.UserAgent, 2048),
		Bot:       bot,
	}); err != nil {
		log.Printf("[visitor-logger] insert visit: %v", err)
	}
	return value, nil
}

// normalizeIP takes the first address from a possibly comma-joined forwarded
// value and validates it. Core already applies the site's proxy trust policy to
// RequestPayload.IP; this only guards against malformed input.
func normalizeIP(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if idx := strings.IndexByte(value, ','); idx >= 0 {
		value = strings.TrimSpace(value[:idx])
	}
	if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	if net.ParseIP(value) == nil {
		return ""
	}
	return value
}

// matchBot returns the first crawler keyword found in the user agent, or "".
func matchBot(userAgent, botList string) string {
	ua := strings.ToLower(strings.TrimSpace(userAgent))
	if ua == "" {
		return ""
	}
	for _, line := range strings.Split(botList, "\n") {
		keyword := strings.ToLower(strings.TrimSpace(line))
		if keyword == "" {
			continue
		}
		if strings.Contains(ua, keyword) {
			return keyword
		}
	}
	return ""
}

// ipMatchesRules reports whether ip matches any newline-separated rule. Rules
// support exact match, shell-style wildcards, and CIDR ranges.
func ipMatchesRules(ip, rules string) bool {
	parsed := net.ParseIP(ip)
	for _, line := range strings.Split(rules, "\n") {
		rule := strings.TrimSpace(line)
		if rule == "" {
			continue
		}
		switch {
		case strings.Contains(rule, "/"):
			if _, network, err := net.ParseCIDR(rule); err == nil && parsed != nil && network.Contains(parsed) {
				return true
			}
		case strings.Contains(rule, "*"):
			if wildcardMatch(rule, ip) {
				return true
			}
		default:
			if rule == ip {
				return true
			}
		}
	}
	return false
}

// wildcardMatch matches an IP against a pattern where '*' stands for one octet
// or hextet, e.g. 192.168.*.* or 2001:db8:*.
func wildcardMatch(pattern, ip string) bool {
	sep := "."
	if strings.Contains(ip, ":") {
		sep = ":"
	}
	if !strings.Contains(pattern, sep) {
		return false
	}
	patternParts := strings.Split(pattern, sep)
	ipParts := strings.Split(ip, sep)
	if len(patternParts) != len(ipParts) {
		return false
	}
	for i := range patternParts {
		if patternParts[i] == "*" {
			continue
		}
		if !strings.EqualFold(patternParts[i], ipParts[i]) {
			return false
		}
	}
	return true
}

func truncate(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	return value[:max]
}
