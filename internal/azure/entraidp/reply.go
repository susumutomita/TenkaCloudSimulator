package entraidp

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

// destination is the answer's address: recipient is what the application
// calls itself, address is where the browser goes. They differ only for a
// public reply URL with a local stand-in.
type destination struct{ recipient, address string }

// LocalReply tells where this computer serves the reply URLs of a public host.
type LocalReply struct {
	host         *regexp.Regexp
	origin, path string
}

const (
	// A local address without a port takes the port of the request.
	anyPort = "https://127.0.0.1"
	// One label of a public host name.
	replyLabel = `[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?`
	// As in a reply URL, the last label starts with a letter.
	replyLast = `[A-Za-z](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?`
	// The directory stores no longer reply URL.
	maxReply = 256
)

var (
	replyHost   = regexp.MustCompile(`^(?:(?:\*|` + replyLabel + `)\.)+(?:\*|` + replyLast + `)$`)
	replyTarget = regexp.MustCompile(`^(https://127\.0\.0\.1(?::[1-9][0-9]{0,4})?)((?:/[A-Za-z0-9_.~*-]+)*)$`)
)

// ParseLocalReply reads PUBLIC=LOCAL, for example
// https://*.login.example=https://127.0.0.1:9443/*. The asterisk stands for
// one label of the public host, in lower case. The host must be one that a
// reply URL can have. A local address without a port accepts the port of the
// request, as Entra does for localhost redirect URIs.
func ParseLocalReply(text string) (LocalReply, error) {
	malformed := errors.New("a local reply address has the form https://HOST=https://127.0.0.1:PORT/PATH, with at most one asterisk on each side")
	public, local, _ := strings.Cut(text, "=")
	host, https := strings.CutPrefix(public, "https://")
	target := replyTarget.FindStringSubmatch(local)
	wild := strings.Count(host, "*")
	address, _ := netip.ParseAddr(host)
	named := replyHost.MatchString(host) || address.Is4()
	host = strings.ToLower(host)
	if !https || !named || strings.Contains("."+host, ".xn--") || target == nil || wild > 1 || strings.Count(local, "*") != wild {
		return LocalReply{}, malformed
	}
	// An address that is wrong with the shortest reply URL is wrong with all.
	origin, path := target[1], strings.ReplaceAll(target[2], "*", "a")
	if origin == anyPort {
		origin += ":1"
	}
	if path == "" {
		path = "/a" // A sign-in needs a path, and here only the reply URL can have it.
		public += path
	}
	if len(public) > maxReply {
		return LocalReply{}, malformed
	}
	if _, err := exactLoopbackURL(origin+path, true); err != nil {
		return LocalReply{}, malformed
	}
	label := replyLabel
	if strings.HasSuffix(host, "*") {
		label = replyLast // The last number of an IPv4 address is not a label.
	}
	pattern := strings.ReplaceAll(regexp.QuoteMeta(host), `\*`, "("+label+")")
	return LocalReply{regexp.MustCompile("^" + pattern + "$"), target[1], target[2]}, nil
}

// translate gives the local address of a registered public reply URL.
func (l LocalReply) translate(registered, requested string) (string, bool) {
	u, err := url.Parse(registered)
	if err != nil || u.Scheme != "https" || u.RawQuery != "" || u.ForceQuery {
		return "", false
	}
	match := l.host.FindStringSubmatch(strings.ToLower(u.Host))
	if match == nil {
		return "", false
	}
	origin := l.origin
	if origin == anyPort {
		local, err := exactLoopbackURL(requested, true)
		if err != nil {
			return "", false
		}
		origin = "https://" + local.Host
	}
	path := l.path
	if len(match) == 2 {
		path = strings.Replace(path, "*", match[1], 1)
	}
	return origin + path + u.EscapedPath(), true
}

// destination finds the registered reply URL that a request asks for. Without
// a request it is the first one. The browser only ever goes to another HTTPS
// address of this computer.
func (t *Tenant) destination(registered []string, requested string) (destination, bool) {
	if requested == "" && len(registered) > 1 {
		registered = registered[:1]
	}
	for _, reply := range registered {
		candidates := []string{reply}
		for _, local := range t.local {
			if address, ok := local.translate(reply, requested); ok {
				candidates = append(candidates, address)
			}
		}
		for _, address := range candidates {
			to := destination{requested, address}
			if requested == "" {
				to.recipient = reply
			}
			if u, err := exactLoopbackURL(address, true); err == nil && "https://"+u.Host != t.origin && (to.recipient == reply || to.recipient == address) {
				return to, true
			}
		}
	}
	return destination{}, false
}
