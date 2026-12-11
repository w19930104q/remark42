package proxy

import (
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/idna"
)

// maxConcurrentFetches bounds how many external images the proxy downloads and decodes at the
// same time. A fetched body is held in memory up to ImageService.MaxSize (5 MiB by default), and
// validating and resizing it needs its pixel memory on top. With 50 requests in flight at once,
// eight of them working at a time keeps the peak of bodies, decoded rasters and response buffers
// below 256 MiB; the rest wait on the semaphore without holding an upstream connection.
const maxConcurrentFetches = 8

// allowedSource reports whether the request comes from a page remark42 is configured to serve.
// AllowedHosts lists the sites allowed to embed comments; the remark42 origin itself is always an
// allowed source, as its own pages and iframe load proxied images. With no AllowedHosts configured
// every request is allowed, so deployments that never restricted embedding keep working.
//
// Browsers send Origin on a fetch or a cross-origin GET and Referer on an ordinary <img> load;
// either is accepted. A request carrying neither is refused once sources are restricted: a site
// using remark42 as a free image host has no reason to suppress both headers.
func (p Image) allowedSource(r *http.Request) bool {
	if len(p.AllowedHosts) == 0 {
		return true
	}
	host := sourceHost(r.Header.Get("Origin"))
	if host == "" {
		host = sourceHost(r.Header.Get("Referer"))
	}
	if host == "" {
		return false
	}
	if p.ownHost != "" && hostMatches(host, p.ownHost) {
		return true
	}
	for _, allowed := range p.AllowedHosts {
		if hostMatches(host, allowed) {
			return true
		}
	}
	return false
}

// sourceHost extracts the lower-cased ASCII host, without a port, from an Origin or Referer value.
// An empty or unparseable value gives an empty host
func sourceHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	}
	return host
}

// hostMatches reports whether host is the allowed entry or a subdomain of it. The entries are
// stored normalized without a scheme or port; "*" matches every host for a deployment that
// configured the restriction but wants to keep all current sources working.
func hostMatches(host, allowed string) bool {
	allowed = normalizeHost(allowed)
	if allowed == "" {
		return false
	}
	if allowed == "*" || host == allowed {
		return true
	}
	if strings.HasPrefix(allowed, "*.") {
		allowed = strings.TrimPrefix(allowed, "*.")
		return host == allowed || strings.HasSuffix(host, "."+allowed)
	}
	return strings.HasSuffix(host, "."+allowed)
}

// normalizeHost turns an AllowedHosts entry, which may carry a scheme, path or port and may be a
// Unicode name, into the lower-cased ASCII hostname hostMatches compares with
func normalizeHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "self" || raw == "'self'" || raw == `"self"` {
		return ""
	}
	wildcard := false
	if strings.HasPrefix(raw, "*.") {
		wildcard = true
		raw = raw[2:]
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if ascii, err := idna.Lookup.ToASCII(host); err == nil {
		host = ascii
	}
	if wildcard {
		return "*." + host
	}
	return host
}
