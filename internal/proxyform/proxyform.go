// Package proxyform converts proxy settings to and from an HTML form.
package proxyform

import (
	"net/url"
	"strconv"

	"redlaunch/internal/application"
)

// Field is one input of a category.
type Field struct {
	Name, Label, Help, Value, Type string
	Checked                        bool
}

// Category is a group of settings that is inherited or overridden as a whole.
type Category struct {
	Name, Label string
	Enabled     bool
	Fields      []Field
}

// Categories describes the form for settings that may inherit global ones.
func Categories(p, global application.ProxySettings) []Category {
	effective := p.Resolve(global)
	categories := []Category{{Name: "compression", Label: "Compression", Enabled: p.Compression != nil}, {Name: "security", Label: "Security headers", Enabled: p.SecurityHeaders != nil}, {Name: "body", Label: "Request body limit", Enabled: p.BodyLimit != nil}, {Name: "timeouts", Label: "Upstream timeouts", Enabled: p.Timeouts != nil}, {Name: "cache", Label: "Cache-Control", Enabled: p.CacheControl != nil}}
	c := effective.Compression
	if c == nil {
		c = &application.ProxyCompression{MinimumLength: 512}
	}
	categories[0].Fields = []Field{{Name: "gzip", Label: "gzip", Type: "checkbox", Checked: c.Gzip}, {Name: "zstandard", Label: "Zstandard", Type: "checkbox", Checked: c.Zstandard}, {Name: "brotli", Label: "Brotli", Type: "checkbox", Checked: c.Brotli, Help: "Enabling Brotli builds the managed proxy with a pinned compression extension."}, {Name: "minimum_length", Label: "Minimum response size (bytes)", Type: "number", Value: strconv.Itoa(c.MinimumLength), Help: "0 uses Caddy’s 512-byte default. Maximum: 1048576 bytes."}}
	h := effective.SecurityHeaders
	if h == nil {
		h = &application.ProxySecurityHeaders{}
	}
	categories[1].Fields = []Field{{Name: "content_type_options", Label: "X-Content-Type-Options", Value: h.ContentTypeOptions, Help: "nosniff or empty"}, {Name: "frame_options", Label: "X-Frame-Options", Value: h.FrameOptions, Help: "DENY, SAMEORIGIN or empty"}, {Name: "referrer_policy", Label: "Referrer-Policy", Value: h.ReferrerPolicy}, {Name: "content_security_policy", Label: "Content-Security-Policy", Value: h.ContentSecurityPolicy}, {Name: "permissions_policy", Label: "Permissions-Policy", Value: h.PermissionsPolicy}, {Name: "strict_transport_security", Label: "Strict-Transport-Security", Value: h.StrictTransportSecurity}}
	limit := int64(0)
	if effective.BodyLimit != nil {
		limit = effective.BodyLimit.Bytes
	}
	categories[2].Fields = []Field{{Name: "body_bytes", Label: "Maximum request body size (bytes)", Type: "number", Value: strconv.FormatInt(limit, 10), Help: "0 leaves the body size unlimited. Maximum: 1099511627776 bytes."}}
	t := effective.Timeouts
	if t == nil {
		t = &application.ProxyTimeouts{}
	}
	categories[3].Fields = []Field{{Name: "dial_timeout", Label: "Connect timeout", Value: t.Dial}, {Name: "response_header_timeout", Label: "Response header timeout", Value: t.ResponseHeader}, {Name: "read_timeout", Label: "Upstream read timeout", Value: t.Read}, {Name: "write_timeout", Label: "Upstream write timeout", Value: t.Write}}
	for i := range categories[3].Fields {
		categories[3].Fields[i].Help = "Duration such as 30s or 2m; blank uses Caddy defaults. 0s disables the timeout. Maximum: 24h."
	}
	categories[3].Fields[0].Help = "Duration such as 3s; blank or 0s uses Caddy’s 3s connect timeout. Maximum: 24h."
	cache := ""
	if effective.CacheControl != nil {
		cache = *effective.CacheControl
	}
	categories[4].Fields = []Field{{Name: "cache_control", Label: "Cache-Control response header", Value: cache, Help: "For example: private, no-store. Blank preserves the upstream header. Applies to all responses for this app; public caching should only be used for public content."}}
	return categories
}

// Parse reads and validates a submitted form.
func Parse(form url.Values) (application.ProxySettings, error) {
	p := application.ProxySettings{}
	number := func(name string) (int64, error) {
		v, err := strconv.ParseInt(form.Get(name), 10, 64)
		if err != nil {
			return 0, application.ErrInvalidProxySettings
		}
		return v, nil
	}
	if form.Get("compression_enabled") == "on" {
		v, err := number("minimum_length")
		if err != nil || v < 0 || v > 1048576 {
			return p, application.ErrInvalidProxySettings
		}
		p.Compression = &application.ProxyCompression{Gzip: form.Get("gzip") == "on", Zstandard: form.Get("zstandard") == "on", Brotli: form.Get("brotli") == "on", MinimumLength: int(v)}
	}
	if form.Get("security_enabled") == "on" {
		p.SecurityHeaders = &application.ProxySecurityHeaders{ContentTypeOptions: form.Get("content_type_options"), FrameOptions: form.Get("frame_options"), ReferrerPolicy: form.Get("referrer_policy"), ContentSecurityPolicy: form.Get("content_security_policy"), PermissionsPolicy: form.Get("permissions_policy"), StrictTransportSecurity: form.Get("strict_transport_security")}
	}
	if form.Get("body_enabled") == "on" {
		v, err := number("body_bytes")
		if err != nil {
			return p, err
		}
		p.BodyLimit = &application.ProxyBodyLimit{Bytes: v}
	}
	if form.Get("timeouts_enabled") == "on" {
		p.Timeouts = &application.ProxyTimeouts{Dial: form.Get("dial_timeout"), ResponseHeader: form.Get("response_header_timeout"), Read: form.Get("read_timeout"), Write: form.Get("write_timeout")}
	}
	if form.Get("cache_enabled") == "on" {
		v := form.Get("cache_control")
		p.CacheControl = &v
	}
	return p, p.Validate()
}

// Submitted describes a rejected form with exactly the values that were
// submitted, including invalid numbers.
func Submitted(p, global application.ProxySettings, form url.Values) []Category {
	categories := Categories(p, global)
	for i := range categories {
		category := &categories[i]
		category.Enabled = form.Get(category.Name+"_enabled") == "on"
		for j := range category.Fields {
			field := &category.Fields[j]
			field.Value = form.Get(field.Name)
			field.Checked = form.Get(field.Name) == "on"
		}
	}
	return categories
}
