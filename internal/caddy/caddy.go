// Package caddy renders the managed Caddyfile. It does not know how Caddy or
// the routed services run; callers supply upstream addresses.
package caddy

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"redlaunch/internal/application"
)

// Config describes one complete Caddyfile.
type Config struct {
	Routings []application.Routing
	// Upstream returns the reverse_proxy address of a routing's service. Its
	// result is written verbatim and must be built from validated values.
	Upstream func(application.Routing) string
	// ManagementDomains publish the management interface at ManagementUpstream.
	ManagementDomains  []application.RedlaunchDomain
	ManagementUpstream string
	// Settings maps application IDs to proxy settings. ID 0 holds the defaults.
	Settings map[int64]application.ProxySettings
}

// Host returns the hostname served for a domain and optional subdomain.
func Host(domainName, subdomain string) string {
	if subdomain == "" {
		return domainName
	}
	return subdomain + "." + domainName
}

// Render creates the complete Caddy configuration for all persisted
// mappings. Host blocks are grouped so mappings for the same host share one
// Caddy site, and longer path matchers are evaluated first.
//
// Request paths are prefix routes: a request path of "/" matches every path
// on the host, while "/api" matches "/api" and "/api/*" but not "/apifoo".
// Caddy's path matcher is exact by default, so each prefix expands to an
// exact matcher plus a "/*" subpath matcher. Rewrites preserve the matched
// suffix: "/api/foo" with service path "/app" proxies to "/app/foo".
func Render(config Config) string {
	byHost := make(map[string][]application.Routing)
	for _, item := range config.Routings {
		host := Host(item.DomainName, item.Subdomain)
		if host == "" {
			continue
		}
		byHost[host] = append(byHost[host], item)
	}
	managementHosts := make(map[string]struct{}, len(config.ManagementDomains))
	for _, domain := range config.ManagementDomains {
		host := strings.TrimSpace(strings.ToLower(domain.Name))
		if host == "" {
			continue
		}
		managementHosts[host] = struct{}{}
		if _, ok := byHost[host]; !ok {
			byHost[host] = nil
		}
	}

	hosts := make([]string, 0, len(byHost))
	for host := range byHost {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)

	var builder strings.Builder
	builder.WriteString("# Routes managed by Redlaunch.\n")
	for _, host := range hosts {
		items := byHost[host]
		sort.SliceStable(items, func(left, right int) bool {
			if len(items[left].Path) != len(items[right].Path) {
				return len(items[left].Path) > len(items[right].Path)
			}
			return items[left].ID < items[right].ID
		})

		builder.WriteString("\n")
		builder.WriteString(host)
		builder.WriteString(" {\n")
		for _, item := range items {
			matcher := "redlaunch_route_" + strconv.FormatInt(item.ID, 10)
			builder.WriteString("    @")
			builder.WriteString(matcher)
			builder.WriteString(" path ")
			builder.WriteString(strings.Join(pathMatchers(item.Path), " "))
			builder.WriteString("\n")
			builder.WriteString("    handle @")
			builder.WriteString(matcher)
			builder.WriteString(" {\n")
			for _, directive := range rewriteDirectives(item.Path, item.ServicePath) {
				builder.WriteString("        ")
				builder.WriteString(directive)
				builder.WriteString("\n")
			}
			writeProxyPolicy(&builder, config.Settings[item.ApplicationID].Resolve(config.Settings[0]), config.Upstream(item))
			builder.WriteString("    }\n")
		}
		if _, ok := managementHosts[host]; ok {
			builder.WriteString("    handle {\n")
			builder.WriteString("        reverse_proxy ")
			builder.WriteString(config.ManagementUpstream)
			builder.WriteString("\n")
			builder.WriteString("    }\n")
		}
		builder.WriteString("}\n")
	}
	return builder.String()
}

// pathMatchers expands a persisted request path into Caddy path matcher
// tokens. Plain prefixes become an exact token plus a subpath wildcard.
// Paths already containing "*" are used as-is so explicit wildcard routes
// keep their configured matching.
func pathMatchers(requestPath string) []string {
	if strings.Contains(requestPath, "*") {
		return []string{requestPath}
	}
	if requestPath == "/" {
		return []string{"/*"}
	}
	trimmed := strings.TrimSuffix(requestPath, "/")
	if trimmed == "" {
		return []string{"/*"}
	}
	return []string{requestPath, trimmed + "/*"}
}

// requestBase strips wildcard and trailing-slash decoration from a
// request path for prefix manipulation. Empty means the site root.
func requestBase(requestPath string) string {
	base := requestPath
	if index := strings.Index(base, "*"); index >= 0 {
		base = base[:index]
	}
	return strings.TrimSuffix(base, "/")
}

// rewriteDirectives returns the Caddy directives that map a request
// prefix to a service prefix while preserving the remaining suffix and query
// string. A nil result means no rewrite is needed (identity proxy).
func rewriteDirectives(requestPath, servicePath string) []string {
	base := requestBase(requestPath)
	serviceTrimmed := strings.TrimSuffix(servicePath, "/")

	if serviceTrimmed == "" {
		if base == "" {
			return nil
		}
		return []string{"uri strip_prefix " + base}
	}
	if base == "" {
		return []string{"rewrite * " + serviceTrimmed + "{uri}"}
	}
	pattern := "^" + regexp.QuoteMeta(base) + "($|/)"
	replacement := strings.ReplaceAll(serviceTrimmed, "$", "$$") + "$1"
	return []string{"uri path_regexp " + pattern + " " + replacement}
}

func writeProxyPolicy(b *strings.Builder, p application.ProxySettings, upstream string) {
	if c := p.Compression; c != nil {
		formats := []string{}
		if c.Zstandard {
			formats = append(formats, "zstd")
		}
		if c.Brotli {
			formats = append(formats, "br")
		}
		if c.Gzip {
			formats = append(formats, "gzip")
		}
		if len(formats) > 0 {
			fmt.Fprintf(b, "        encode %s {\n            minimum_length %d\n        }\n", strings.Join(formats, " "), c.MinimumLength)
		}
	}
	if h := p.SecurityHeaders; h != nil {
		for _, header := range [][2]string{{"X-Content-Type-Options", h.ContentTypeOptions}, {"X-Frame-Options", h.FrameOptions}, {"Referrer-Policy", h.ReferrerPolicy}, {"Content-Security-Policy", h.ContentSecurityPolicy}, {"Permissions-Policy", h.PermissionsPolicy}, {"Strict-Transport-Security", h.StrictTransportSecurity}} {
			if header[1] != "" {
				fmt.Fprintf(b, "        header >%s %s\n", header[0], strconv.Quote(header[1]))
			}
		}
	}
	if p.CacheControl != nil && *p.CacheControl != "" {
		fmt.Fprintf(b, "        header >Cache-Control %s\n", strconv.Quote(*p.CacheControl))
	}
	if p.BodyLimit != nil && p.BodyLimit.Bytes > 0 {
		fmt.Fprintf(b, "        request_body {\n            max_size %d\n        }\n", p.BodyLimit.Bytes)
	}
	fmt.Fprintf(b, "        reverse_proxy %s", upstream)
	if t := p.Timeouts; t != nil && (t.Dial != "" || t.ResponseHeader != "" || t.Read != "" || t.Write != "") {
		b.WriteString(" {\n            transport http {\n")
		for _, timeout := range [][2]string{{"dial_timeout", t.Dial}, {"response_header_timeout", t.ResponseHeader}, {"read_timeout", t.Read}, {"write_timeout", t.Write}} {
			if timeout[1] != "" {
				fmt.Fprintf(b, "                %s %s\n", timeout[0], timeout[1])
			}
		}
		b.WriteString("            }\n        }")
	}
	b.WriteString("\n")
}
