package busrule

import (
	"fmt"
	"net/textproto"
	"slices"
	"strings"
)

// reservedHeaders are the headers that HTTP, a browser or this service gives a
// meaning. They are never a property of a message: a sent one would reach the
// receiver as a header of the simulator's own response.
var reservedHeaders = strings.Fields(`Accept Age Allow Alt-Svc Alt-Used Authorization Brokerproperties Cache-Control Clear-Site-Data Connection Cookie Date Dnt
 Etag Expect Expires Forwarded From Host If-Match If-Modified-Since If-None-Match If-Range If-Unmodified-Since Keep-Alive Last-Modified Link Location Max-Forwards Nel
 Origin Origin-Agent-Cluster Permissions-Policy Pragma Priority-Hints Range Referer Referrer-Policy Refresh Report-To Reporting-Endpoints Retry-After Save-Data
 Server Server-Timing Service-Worker Service-Worker-Allowed Servicebusauthorization Servicebussupplementaryauthorization Set-Cookie Set-Cookie2 Sourcemap Speculation-Rules
 Strict-Transport-Security Te Timing-Allow-Origin Traceparent Tracestate Trailer Transfer-Encoding Upgrade Upgrade-Insecure-Requests User-Agent Vary Via Warning Www-Authenticate`)

var reservedPrefixes = []string{"Accept-", "Access-Control-", "Content-", "Cross-Origin-", "Proxy-", "Sec-", "X-Content-", "X-Dns-", "X-Forwarded-", "X-Frame-", "X-Ms-", "X-Permitted-", "X-Real-", "X-Robots-", "X-Simulator-", "X-Ua-", "X-Xss-"}

// ReservedName reports whether HTTP reserves the name.
func ReservedName(name string) bool {
	name = textproto.CanonicalMIMEHeaderKey(name)
	return slices.Contains(reservedHeaders, name) || slices.ContainsFunc(reservedPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// PropertyName refuses a name that a user property cannot have here, because
// a receiver gets the property as a header.
func PropertyName(name string) error {
	valid := name != "" && len(name) <= 256 && !ReservedName(name)
	for _, c := range []byte(name) {
		valid = valid && c > ' ' && c < 0x7f && strings.IndexByte(`"(),/:;<=>?@[\]{}`, c) < 0
	}
	if !valid {
		return fmt.Errorf("the user property %.64q has a name that cannot be a header or that HTTP reserves; the simulator returns user properties as headers", name)
	}
	return nil
}
