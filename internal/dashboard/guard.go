package dashboard

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// cloudflareHeaders are added by Cloudflare and cloudflared to every proxied
// request. The dashboard must never be reachable through the tunnel, so any
// request carrying one is refused even though cloudflared connects from
// 127.0.0.1.
var cloudflareHeaders = []string{"Cf-Connecting-Ip", "Cf-Ray", "Cf-Visitor", "Cf-Ipcountry", "Cf-Warp-Tag-Id", "Cdn-Loop"}

// clientAddr is the TCP peer address. Forwarding headers such as
// X-Forwarded-For are ignored on purpose: they are set by the client.
func clientAddr(r *http.Request) (netip.Addr, bool) {
	addrPort, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	return addrPort.Addr().Unmap(), true
}

// isLocalNetwork accepts loopback, private (RFC 1918 and IPv6 ULA) and
// link-local addresses.
func isLocalNetwork(addr netip.Addr) bool {
	return addr.IsValid() && (addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast())
}

// allowedHost refuses public domain names in the Host header, which stops
// DNS-rebinding pages from talking to the dashboard through a LAN browser.
func allowedHost(host string, extra map[string]bool) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if host == "" {
		return false
	}
	if extra[host] {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return isLocalNetwork(addr.Unmap())
	}
	if host == "localhost" || !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".home", ".internal", ".home.arpa", ".localhost"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, ok := clientAddr(r)
		blocked := !ok || !isLocalNetwork(addr) || !allowedHost(r.Host, s.extraHosts)
		for _, header := range cloudflareHeaders {
			if r.Header.Get(header) != "" {
				blocked = true
			}
		}
		if blocked {
			http.Error(w, "This dashboard is only available on the local network.", http.StatusForbidden)
			return
		}

		header := w.Header()
		header.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		header.Set("X-Frame-Options", "DENY")
		header.Set("X-Content-Type-Options", "nosniff")
		// "same-origin" (not "no-referrer") so the browser keeps sending a real
		// Origin header on the dashboard's own form posts; other sites still
		// receive no referrer.
		header.Set("Referrer-Policy", "same-origin")
		header.Set("Cache-Control", "no-store")
		header.Set("X-Robots-Tag", "noindex, nofollow")
		next.ServeHTTP(w, r)
	})
}

// sameOrigin rejects cross-site form posts. Modern browsers send
// Sec-Fetch-Site, which a web page cannot forge; otherwise Origin, or the
// Referer when an older client leaves Origin out, must match this host.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin":
		return true
	case "same-site", "cross-site":
		return false
	}
	source := r.Header.Get("Origin")
	if source == "" || source == "null" {
		source = r.Header.Get("Referer")
	}
	if source == "" {
		return false
	}
	for _, scheme := range []string{"http://", "https://"} {
		if source == scheme+r.Host || strings.HasPrefix(source, scheme+r.Host+"/") {
			return true
		}
	}
	return false
}

// throttle slows down password guessing per client address.
type throttle struct {
	mu      sync.Mutex
	entries map[netip.Addr]*throttleEntry
}

type throttleEntry struct {
	failures int
	until    time.Time
}

func (t *throttle) retryAfter(addr netip.Addr) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if entry := t.entries[addr]; entry != nil {
		if wait := time.Until(entry.until); wait > 0 {
			return wait
		}
	}
	return 0
}

func (t *throttle) fail(addr netip.Addr) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.entries == nil {
		t.entries = map[netip.Addr]*throttleEntry{}
	}
	entry := t.entries[addr]
	if entry == nil {
		entry = &throttleEntry{}
		t.entries[addr] = entry
	}
	entry.failures++
	if entry.failures >= 5 {
		lock := time.Minute << min(entry.failures-5, 4) // 1, 2, 4, 8, 16 minutes
		entry.until = time.Now().Add(lock)
	}
}

func (t *throttle) succeed(addr netip.Addr) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, addr)
}
