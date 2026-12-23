package mediacdn

import (
	"cmp"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// compileTemplate turns a path template into the expression that it stands
// for. An operator begins a path segment and ** is the last one.
func compileTemplate(path, text string) (*regexp.Regexp, error) {
	refuse := func(why string) (*regexp.Regexp, error) { return nil, invalid(path + " " + why) }
	if len(text) > 255 || text == "" || text[0] != '/' {
		return refuse("must begin with / and have at most 255 characters.")
	}
	var out strings.Builder
	operators, last, open, begins := 0, false, false, true
	names := map[string]bool{}
	for i := 1; i < len(text); i++ {
		at := text[i:]
		switch {
		case at[0] == '*':
			if !begins || last {
				return refuse("can have * and ** only at the beginning of a path segment, and ** only as the last operator.")
			}
			operators++
			begins = false
			if strings.HasPrefix(at, "**") {
				last = true
				i++
				out.WriteString(".*")
			} else {
				out.WriteString("[^/]+")
			}
		case at[0] == '{':
			end := strings.IndexByte(at, '}')
			if open || !begins || last || end < 0 {
				return refuse("can have variables in the form {name} or {name=PATTERN}, at the beginning of a path segment and before **.")
			}
			name, _, pattern := strings.Cut(at[1:end], "=")
			if !variableName.MatchString(name) || names[name] {
				return refuse("must give each variable its own name of letters, digits and underscores that begins with a letter.")
			}
			names[name] = true
			out.WriteString("(?P<" + name + ">")
			if pattern {
				open = true
				i += len(name) + 1
				continue
			}
			operators++
			begins = false
			out.WriteString("[^/]+)")
			i += end
		case at[0] == '}' && open:
			open, begins = false, false
			out.WriteByte(')')
		case at[0] <= ' ' || at[0] > '~' || strings.IndexByte(`?#"<>\^`+"`{|}", at[0]) >= 0:
			return refuse("must be a path as it is written in a URL, with the operators *, **, {name} and {name=PATTERN}.")
		default:
			begins = at[0] == '/'
			out.WriteString(regexp.QuoteMeta(at[:1]))
		}
	}
	if operators > 10 || open {
		return refuse("can have at most 10 operators.")
	}
	return regexp.Compile("^/" + out.String() + "$")
}

var variableName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

// hostMatches reports whether a host rule, which may have a wildcard, stands
// for a host. A wildcard does not match the empty string.
func hostMatches(rule, host string) bool {
	if suffix, wild := strings.CutPrefix(rule, "*"); wild {
		return len(host) > len(suffix) && strings.HasSuffix(host, suffix)
	}
	if prefix, wild := strings.CutSuffix(rule, "*"); wild {
		return len(host) > len(prefix) && strings.HasPrefix(host, prefix)
	}
	return rule == host
}

// hostRank orders the rules that match a host: the exact name, the longest
// suffix, the longest prefix and *.
func hostRank(rule string) int {
	switch {
	case !strings.Contains(rule, "*"):
		return 3000
	case rule == "*":
		return 0
	case rule[0] == '*':
		return 2000 + len(rule)
	}
	return 1000 + len(rule)
}

// asked is a request as the routes see it.
type asked struct {
	method, scheme, authority, host string
	path, query                     string // as they are written in the URL, the path normalized
	header                          http.Header
}

// chosen is the route of a request.
type chosen struct {
	matcher string
	rule    *routeRule
	match   *matchRule
}

// route returns the route of the first priority that matches, or why none does.
func (s *service) route(a *asked) (*chosen, string) {
	best, matcher := -1, ""
	for _, rule := range s.Routing.HostRules {
		for _, host := range rule.Hosts {
			if hostMatches(host, a.host) && hostRank(host) > best {
				best, matcher = hostRank(host), rule.PathMatcher
			}
		}
	}
	at := slices.IndexFunc(s.Routing.PathMatchers, func(m pathMatcher) bool { return m.Name == matcher })
	if best < 0 || at < 0 {
		return nil, "No host rule of the service matches the host."
	}
	rules := slices.Clone(s.Routing.PathMatchers[at].RouteRules)
	slices.SortFunc(rules, func(a, b routeRule) int { return cmp.Compare(a.Priority, b.Priority) })
	for i := range rules {
		for j := range rules[i].MatchRules {
			if rules[i].MatchRules[j].matches(a) {
				return &chosen{matcher, &rules[i], &rules[i].MatchRules[j]}, ""
			}
		}
	}
	return nil, "No route rule of the path matcher " + matcher + " matches the request."
}

func (m *matchRule) matches(a *asked) bool {
	path, prefix, full := a.path, m.PrefixMatch, m.FullPathMatch
	if m.IgnoreCase {
		path, prefix, full = strings.ToLower(path), strings.ToLower(prefix), strings.ToLower(full)
	}
	switch {
	case m.PathTemplateMatch != "":
		if t, err := compileTemplate("", m.PathTemplateMatch); err != nil || !t.MatchString(path) {
			return false
		}
	case full != "" && path != full, !strings.HasPrefix(path, prefix):
		return false
	}
	for _, h := range m.HeaderMatches {
		if h.matches(a) == h.InvertMatch {
			return false
		}
	}
	for _, q := range m.QueryParameterMatches {
		if !slices.ContainsFunc(parameters(a.query), func(p parameter) bool {
			return p.name == q.Name && (q.PresentMatch || p.value == q.ExactMatch)
		}) {
			return false
		}
	}
	return true
}

func (h *headerMatch) matches(a *asked) bool {
	value, present := a.headerValue(h.HeaderName)
	switch {
	case !present:
		return false
	case h.ExactMatch != "":
		return value == h.ExactMatch
	case h.PrefixMatch != "":
		return strings.HasPrefix(value, h.PrefixMatch)
	case h.SuffixMatch != "":
		return strings.HasSuffix(value, h.SuffixMatch)
	}
	return true
}

func (a *asked) headerValue(name string) (string, bool) {
	switch strings.ToLower(name) {
	case ":method":
		return a.method, true
	case "host":
		return a.authority, true
	}
	values := a.header.Values(name)
	return strings.Join(values, ","), len(values) > 0
}

// parameter is a query parameter, with raw as it is written in the URL.
type parameter struct{ raw, name, value string }

func parameters(query string) []parameter {
	out := []parameter{}
	for raw := range strings.SplitSeq(query, "&") {
		if raw == "" {
			continue
		}
		name, value, _ := strings.Cut(raw, "=")
		p := parameter{raw, name, value}
		if text, err := url.QueryUnescape(name); err == nil {
			p.name = text
		}
		if text, err := url.QueryUnescape(value); err == nil {
			p.value = text
		}
		out = append(out, p)
	}
	return out
}

// rewrite returns the path that the origin gets.
func (c *chosen) rewrite(path string) string {
	if c.rule.RouteAction == nil || c.rule.RouteAction.URLRewrite == nil {
		return path
	}
	w := c.rule.RouteAction.URLRewrite
	if w.PathPrefixRewrite != "" {
		return w.PathPrefixRewrite + path[len(c.match.PrefixMatch+c.match.FullPathMatch):]
	}
	t, err := compileTemplate("", c.match.PathTemplateMatch)
	if err != nil {
		return path
	}
	values := t.FindStringSubmatch(path)
	return variable.ReplaceAllStringFunc(w.PathTemplateRewrite, func(name string) string { return values[t.SubexpIndex(name[1:len(name)-1])] })
}

// target returns the host, path and query that a redirect names.
func (u *urlRedirect) target(c *chosen, a *asked) (host, rest string) {
	host, path := cmp.Or(u.HostRedirect, a.authority), a.path
	switch {
	case u.PathRedirect != "":
		path = u.PathRedirect
	case u.PrefixRedirect != "":
		path = u.PrefixRedirect + path[len(c.match.PrefixMatch):]
	}
	if a.query != "" && !u.StripQuery {
		path += "?" + a.query
	}
	return host, path
}

// normalize merges slashes and removes dot segments, as RFC 3986 section 5.2.4
// does. It decodes nothing.
func normalize(path string) string {
	out := []string{}
	segments := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
	for _, segment := range segments {
		switch segment {
		case ".":
		case "..":
			out = out[:max(len(out)-1, 0)]
		default:
			out = append(out, segment)
		}
	}
	directory := strings.HasSuffix(path, "/") || strings.HasSuffix(path, "/.") || strings.HasSuffix(path, "/..")
	if directory && len(out) > 0 {
		out = append(out, "")
	}
	return "/" + strings.Join(out, "/")
}

// change applies the header actions of a route to headers.
func change(header http.Header, remove []removeHeader, add []addHeader, value func(string) string) {
	for _, h := range remove {
		header.Del(h.HeaderName)
	}
	for _, h := range add {
		text := variable.ReplaceAllStringFunc(h.HeaderValue, value)
		if before := header.Values(h.HeaderName); len(before) > 0 && !h.Replace {
			text = strings.Join(before, ",") + "," + text
		}
		header.Set(h.HeaderName, text)
	}
}

// key returns the cache key of a request, whose URL has no signature any more.
func (p *cacheKeyPolicy) key(a *asked) string {
	if p == nil {
		p = &cacheKeyPolicy{}
	}
	parts := []string{a.path}
	if p.IncludeProtocol {
		parts = append(parts, "protocol="+a.scheme)
	}
	if !p.ExcludeHost {
		parts = append(parts, "host="+a.host)
	}
	if !p.ExcludeQueryString {
		query := []string{}
		for _, q := range parameters(a.query) {
			if (len(p.IncludedQueryParameters) == 0 || slices.Contains(p.IncludedQueryParameters, q.name)) && !slices.Contains(p.ExcludedQueryParameters, q.name) {
				query = append(query, q.raw)
			}
		}
		slices.Sort(query)
		parts = append(parts, "query="+strings.Join(query, "&"))
	}
	for _, name := range p.IncludedHeaderNames {
		value, present := a.headerValue(name)
		parts = append(parts, fmt.Sprintf("header=%s:%t:%s", strings.ToLower(name), present, value))
	}
	r := http.Request{Header: a.header}
	for _, name := range p.IncludedCookieNames {
		for _, c := range r.CookiesNamed(name) {
			parts = append(parts, "cookie="+name+"="+c.Value)
		}
	}
	return fmt.Sprintf("%q", parts)
}
