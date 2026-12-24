// Package dataplane holds the rules of the paths on which the simulator serves
// content of an exercise under its own origin: an App Engine application, or
// an object behind Media CDN.
package dataplane

import (
	"net/http"
	"net/netip"
	"strings"
)

// Security keeps served HTML in an opaque, script-free sandbox: it never runs
// code with the authority of the simulator origin.
const Security = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'; sandbox"

// Protect sets the headers that no served content may change.
func Protect(h http.Header) {
	h.Set("Content-Security-Policy", Security)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
}

// Headers returns the request headers that the client meant for the served
// content: those of the simulator, its credentials and those of the connection
// are left out.
func Headers(r *http.Request) http.Header {
	out := http.Header{}
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		switch {
		case strings.HasPrefix(lower, "x-simulator-"), strings.HasPrefix(lower, "x-tenkacloud-"), strings.HasPrefix(lower, "proxy-"),
			lower == "cookie", lower == "connection", lower == "keep-alive", lower == "te", lower == "trailer",
			lower == "transfer-encoding", lower == "upgrade", lower == "content-length", lower == "x-amz-security-token",
			lower == "authorization" && strings.Contains(values[0], "Credential=TCSIM"):
			continue
		}
		out[name] = values
	}
	cookies := []string{}
	for _, c := range r.Cookies() {
		if !strings.HasPrefix(c.Name, "tcsim_") {
			cookies = append(cookies, c.Name+"="+c.Value)
		}
	}
	if len(cookies) > 0 {
		out.Set("Cookie", strings.Join(cookies, "; "))
	}
	return out
}

// Client is the address of the client of a request, or not valid.
func Client(r *http.Request) netip.Addr {
	if at, err := netip.ParseAddrPort(r.RemoteAddr); err == nil {
		return at.Addr().Unmap()
	}
	address, _ := netip.ParseAddr(strings.Trim(r.RemoteAddr, "[]"))
	return address.Unmap()
}
