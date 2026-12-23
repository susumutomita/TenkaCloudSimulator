package mediacdn

import (
	"encoding/base64"
	"fmt"
	"maps"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// The documented limits: https://docs.cloud.google.com/media-cdn/quotas and
// the fields of https://docs.cloud.google.com/media-cdn/docs/reference/rest.
const (
	maxHostRules, maxHosts, maxPathMatchers = 50, 10, 50
	maxRouteRules, maxMatchRules            = 200, 5
	maxHeaderMatches, maxQueryMatches       = 3, 5
	maxHeaderActions, maxPublicKeys         = 25, 3
	maxKeyParameters, maxKeyHeaders         = 20, 5
	maxKeyCookies, maxLabels                = 3, 64
	maxTTL, maxClientTTL                    = 31_536_000, 86_400
	maxExpirationTTL                        = 315_360_000
)

// meta is what the three resources have in common. The name and the times are
// output: a request may repeat the name and Google ignores the times.
type meta struct {
	Name        string            `json:"name,omitempty"`
	CreateTime  string            `json:"createTime,omitempty"`
	UpdateTime  string            `json:"updateTime,omitempty"`
	Description string            `json:"description,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type service struct {
	meta
	Routing routing `json:"routing"`
}

type routing struct {
	HostRules    []hostRule    `json:"hostRules"`
	PathMatchers []pathMatcher `json:"pathMatchers"`
}

type hostRule struct {
	Description string   `json:"description,omitempty"`
	Hosts       []string `json:"hosts"`
	PathMatcher string   `json:"pathMatcher"`
}

type pathMatcher struct {
	Name        string      `json:"name"`
	Description string      `json:"description,omitempty"`
	RouteRules  []routeRule `json:"routeRules"`
}

type routeRule struct {
	Priority     jsonwire.Int64 `json:"priority"`
	Description  string         `json:"description,omitempty"`
	MatchRules   []matchRule    `json:"matchRules"`
	RouteMethods *routeMethods  `json:"routeMethods,omitempty"`
	HeaderAction *headerAction  `json:"headerAction,omitempty"`
	RouteAction  *routeAction   `json:"routeAction,omitempty"`
	Origin       string         `json:"origin,omitempty"`
	URLRedirect  *urlRedirect   `json:"urlRedirect,omitempty"`
}

type matchRule struct {
	IgnoreCase            bool          `json:"ignoreCase,omitempty"`
	HeaderMatches         []headerMatch `json:"headerMatches,omitempty"`
	QueryParameterMatches []queryMatch  `json:"queryParameterMatches,omitempty"`
	PrefixMatch           string        `json:"prefixMatch,omitempty"`
	FullPathMatch         string        `json:"fullPathMatch,omitempty"`
	PathTemplateMatch     string        `json:"pathTemplateMatch,omitempty"`
}

type headerMatch struct {
	HeaderName   string `json:"headerName"`
	InvertMatch  bool   `json:"invertMatch,omitempty"`
	PresentMatch bool   `json:"presentMatch,omitempty"`
	ExactMatch   string `json:"exactMatch,omitempty"`
	PrefixMatch  string `json:"prefixMatch,omitempty"`
	SuffixMatch  string `json:"suffixMatch,omitempty"`
}

type queryMatch struct {
	Name         string `json:"name"`
	PresentMatch bool   `json:"presentMatch,omitempty"`
	ExactMatch   string `json:"exactMatch,omitempty"`
}

type routeMethods struct {
	AllowedMethods []string `json:"allowedMethods"`
}

type headerAction struct {
	RequestHeadersToAdd     []addHeader    `json:"requestHeadersToAdd,omitempty"`
	ResponseHeadersToAdd    []addHeader    `json:"responseHeadersToAdd,omitempty"`
	RequestHeadersToRemove  []removeHeader `json:"requestHeadersToRemove,omitempty"`
	ResponseHeadersToRemove []removeHeader `json:"responseHeadersToRemove,omitempty"`
}

type addHeader struct {
	HeaderName  string `json:"headerName"`
	HeaderValue string `json:"headerValue"`
	Replace     bool   `json:"replace,omitempty"`
}

type removeHeader struct {
	HeaderName string `json:"headerName"`
}

type routeAction struct {
	CDNPolicy  *cdnPolicy  `json:"cdnPolicy,omitempty"`
	URLRewrite *urlRewrite `json:"urlRewrite,omitempty"`
}

type urlRewrite struct {
	PathPrefixRewrite   string `json:"pathPrefixRewrite,omitempty"`
	PathTemplateRewrite string `json:"pathTemplateRewrite,omitempty"`
}

type urlRedirect struct {
	HostRedirect         string `json:"hostRedirect,omitempty"`
	PathRedirect         string `json:"pathRedirect,omitempty"`
	PrefixRedirect       string `json:"prefixRedirect,omitempty"`
	RedirectResponseCode string `json:"redirectResponseCode,omitempty"`
	StripQuery           bool   `json:"stripQuery,omitempty"`
}

type cdnPolicy struct {
	CacheMode                         string            `json:"cacheMode,omitempty"`
	ClientTTL                         string            `json:"clientTtl,omitempty"`
	DefaultTTL                        string            `json:"defaultTtl,omitempty"`
	MaxTTL                            string            `json:"maxTtl,omitempty"`
	CacheKeyPolicy                    *cacheKeyPolicy   `json:"cacheKeyPolicy,omitempty"`
	NegativeCaching                   bool              `json:"negativeCaching,omitempty"`
	NegativeCachingPolicy             map[string]string `json:"negativeCachingPolicy,omitempty"`
	SignedRequestMode                 string            `json:"signedRequestMode,omitempty"`
	SignedRequestKeyset               string            `json:"signedRequestKeyset,omitempty"`
	SignedRequestMaximumExpirationTTL string            `json:"signedRequestMaximumExpirationTtl,omitempty"`
}

type cacheKeyPolicy struct {
	IncludeProtocol         bool     `json:"includeProtocol,omitempty"`
	ExcludeQueryString      bool     `json:"excludeQueryString,omitempty"`
	ExcludeHost             bool     `json:"excludeHost,omitempty"`
	IncludedQueryParameters []string `json:"includedQueryParameters,omitempty"`
	ExcludedQueryParameters []string `json:"excludedQueryParameters,omitempty"`
	IncludedHeaderNames     []string `json:"includedHeaderNames,omitempty"`
	IncludedCookieNames     []string `json:"includedCookieNames,omitempty"`
}

type origin struct {
	meta
	OriginAddress   string   `json:"originAddress"`
	MaxAttempts     int      `json:"maxAttempts,omitempty"`
	FailoverOrigin  string   `json:"failoverOrigin,omitempty"`
	RetryConditions []string `json:"retryConditions,omitempty"`
}

type keyset struct {
	meta
	PublicKeys []publicKey `json:"publicKeys"`
}

type publicKey struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

func (m *meta) head() *meta { return m }

// resource is a decoded resource of one of the kinds.
type resource interface {
	head() *meta
	// check validates the resource, whose ID is id, and returns what it names.
	check(e *Engine, id string) ([]reference, error)
}

// reference is another resource that a resource names.
type reference struct {
	kind *kind
	id   string
}

// kind is one of the three resource types.
type kind struct {
	collection, message string
	quota               int // per project
	shape               jsonwire.Shape
	empty               func() resource
}

// shapeOf is the shape of T, a struct that embeds meta.
func shapeOf[T any]() jsonwire.Shape {
	shape := jsonwire.ShapeOf(reflect.TypeFor[T]())
	maps.Copy(shape, jsonwire.ShapeOf(reflect.TypeFor[meta]()))
	return shape
}

var (
	services = &kind{"edgeCacheServices", "EdgeCacheService", 20, shapeOf[service](), func() resource { return &service{} }}
	origins  = &kind{"edgeCacheOrigins", "EdgeCacheOrigin", 30, shapeOf[origin](), func() resource { return &origin{} }}
	keysets  = &kind{"edgeCacheKeysets", "EdgeCacheKeyset", 10, shapeOf[keyset](), func() resource { return &keyset{} }}
	kinds    = []*kind{services, origins, keysets}
)

var invalidation = jsonwire.Shape{"host": nil, "path": nil, "cacheTags": nil}

const outOfScope = "the simulator refuses a member that it does not evaluate. See docs/gcp-media-cdn.md."

var (
	idPattern    = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,63}$`)
	hostPattern  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
	tokenPattern = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,128}$")
	pathPattern  = regexp.MustCompile(`^/[!-~]*$`)
	bucketName   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$`)
	labelKey     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
	labelValue   = regexp.MustCompile(`^[a-z0-9_-]{0,63}$`)
	variable     = regexp.MustCompile(`\{[^{}]*\}`)
)

func checkLabels(labels map[string]string) error {
	for key, value := range labels {
		if !labelKey.MatchString(key) || !labelValue.MatchString(value) {
			return invalid("A label has a key and a value of at most 63 lowercase letters, digits, underscores and hyphens. The key begins with a letter.")
		}
	}
	return atMost("labels", len(labels), 0, maxLabels)
}

func atMost(path string, count, least, most int) error {
	if count < least || count > most {
		return invalid(fmt.Sprintf("%s must have %d to %d entries.", path, least, most))
	}
	return nil
}

func length(path, text string, most int) error {
	if text == "" || len(text) > most {
		return invalid(fmt.Sprintf("%s must have 1 to %d characters.", path, most))
	}
	return nil
}

// urlPath checks a path that is matched with, or put in place of, the path of a
// URL, which has no spaces, controls or other characters that a URL encodes.
func urlPath(path, text string, most int) error {
	if err := length(path, text, most); err != nil {
		return err
	}
	if !pathPattern.MatchString(text) || strings.ContainsAny(text, `?#"<>\^`+"`{|}") {
		return invalid(path + " must begin with / and be a path as it is written in a URL, without a query.")
	}
	return nil
}

// distinct refuses a repeated entry.
func distinct(path string, values []string) error {
	seen := map[string]bool{}
	for _, value := range values {
		if seen[value] {
			return invalid(fmt.Sprintf("%s names %.64q twice.", path, value))
		}
		seen[value] = true
	}
	return nil
}

// refer returns the resource that text names, by its ID or by its full name.
func (e *Engine) refer(k *kind, path, text string) (reference, error) {
	id := strings.TrimPrefix(text, e.parent()+"/"+k.collection+"/")
	if !idPattern.MatchString(id) {
		return reference{}, invalid(fmt.Sprintf("%s must be the name of one of the %s of the project, or projects/%s/locations/global/%s/NAME.", path, k.collection, e.config.Project, k.collection))
	}
	return reference{k, id}, nil
}

func (s *service) check(e *Engine, _ string) ([]reference, error) {
	matchers, hosts, routes := map[string]bool{}, []string{}, 0
	if err := atMost("routing.hostRules", len(s.Routing.HostRules), 1, maxHostRules); err != nil {
		return nil, err
	}
	if err := atMost("routing.pathMatchers", len(s.Routing.PathMatchers), 1, maxPathMatchers); err != nil {
		return nil, err
	}
	var named []reference
	for i := range s.Routing.PathMatchers {
		m, path := &s.Routing.PathMatchers[i], fmt.Sprintf("routing.pathMatchers[%d]", i)
		if !idPattern.MatchString(m.Name) || matchers[m.Name] {
			return nil, invalid(path + ".name must be a name of 1 to 64 letters, digits, underscores and hyphens that begins with a letter, and no other path matcher has it.")
		}
		matchers[m.Name] = true
		if err := atMost(path+".routeRules", len(m.RouteRules), 1, maxRouteRules); err != nil {
			return nil, err
		}
		priorities := map[jsonwire.Int64]bool{}
		for j := range m.RouteRules {
			r, path := &m.RouteRules[j], fmt.Sprintf("%s.routeRules[%d]", path, j)
			if r.Priority < 1 || r.Priority > 999 || priorities[r.Priority] {
				return nil, invalid(path + ".priority must be a number from 1 to 999 that no other route rule of the path matcher has.")
			}
			priorities[r.Priority] = true
			references, err := r.check(e, path)
			if err != nil {
				return nil, err
			}
			named = append(named, references...)
		}
		routes += len(m.RouteRules)
	}
	if routes > maxRouteRules {
		return nil, invalid("A service has at most 200 route rules.")
	}
	for i, rule := range s.Routing.HostRules {
		path := fmt.Sprintf("routing.hostRules[%d]", i)
		if err := atMost(path+".hosts", len(rule.Hosts), 1, maxHosts); err != nil {
			return nil, err
		}
		for _, host := range rule.Hosts {
			if !validHostRule(host) {
				return nil, invalid(fmt.Sprintf("%s.hosts: %.64q is not a lowercase host name, *.HOST, *-HOST, HOST.*, HOST-* or *.", path, host))
			}
		}
		hosts = append(hosts, rule.Hosts...)
		if !matchers[rule.PathMatcher] {
			return nil, invalid(path + ".pathMatcher does not name one of routing.pathMatchers.")
		}
	}
	return named, distinct("routing.hostRules", hosts)
}

func validHostRule(host string) bool {
	if host == "*" {
		return true
	}
	for _, mark := range []string{".", "-"} {
		if rest, ok := strings.CutPrefix(host, "*"+mark); ok {
			host = rest
			break
		}
		if rest, ok := strings.CutSuffix(host, mark+"*"); ok {
			host = rest
			break
		}
	}
	return validHost(host)
}

func validHost(host string) bool { return len(host) <= 253 && hostPattern.MatchString(host) }

func (r *routeRule) check(e *Engine, path string) ([]reference, error) {
	if err := atMost(path+".matchRules", len(r.MatchRules), 1, maxMatchRules); err != nil {
		return nil, err
	}
	templates, prefixes := 0, 0
	for i := range r.MatchRules {
		m := &r.MatchRules[i]
		if err := m.check(fmt.Sprintf("%s.matchRules[%d]", path, i)); err != nil {
			return nil, err
		}
		if m.PathTemplateMatch != "" {
			templates++
		}
		if m.PrefixMatch != "" {
			prefixes++
		}
	}
	if r.RouteMethods != nil {
		allowed := r.RouteMethods.AllowedMethods
		for _, method := range allowed {
			if !slices.Contains(defaultMethods, method) {
				return nil, invalid(path + ".routeMethods.allowedMethods can name GET, HEAD and OPTIONS here. The simulator only reads objects through Media CDN.")
			}
		}
		if err := atMost(path+".routeMethods.allowedMethods", len(allowed), 1, len(defaultMethods)); err != nil {
			return nil, err
		}
		if err := distinct(path+".routeMethods.allowedMethods", allowed); err != nil {
			return nil, err
		}
	}
	if r.HeaderAction != nil {
		if err := r.HeaderAction.check(path + ".headerAction"); err != nil {
			return nil, err
		}
	}
	if (r.Origin == "") == (r.URLRedirect == nil) {
		return nil, invalid(path + " must have exactly one of origin and urlRedirect.")
	}
	if r.URLRedirect != nil {
		if r.RouteAction != nil {
			return nil, invalid(path + ".routeAction has no effect on a redirect. The simulator refuses it together with urlRedirect.")
		}
		return nil, r.URLRedirect.check(path+".urlRedirect", prefixes == len(r.MatchRules))
	}
	origin, err := e.refer(origins, path+".origin", r.Origin)
	if err != nil {
		return nil, err
	}
	named := []reference{origin}
	if r.RouteAction == nil {
		return named, nil
	}
	if w := r.RouteAction.URLRewrite; w != nil {
		if err := w.check(path+".routeAction.urlRewrite", r.MatchRules, templates); err != nil {
			return nil, err
		}
	}
	if p := r.RouteAction.CDNPolicy; p != nil {
		if err := p.check(path + ".routeAction.cdnPolicy"); err != nil {
			return nil, err
		}
		if p.SignedRequestKeyset != "" {
			keyset, err := e.refer(keysets, path+".routeAction.cdnPolicy.signedRequestKeyset", p.SignedRequestKeyset)
			if err != nil {
				return nil, err
			}
			named = append(named, keyset)
		}
	}
	return named, nil
}

func (m *matchRule) check(path string) error {
	given := 0
	for _, text := range []string{m.PrefixMatch, m.FullPathMatch, m.PathTemplateMatch} {
		if text != "" {
			given++
		}
	}
	if given != 1 {
		return invalid(path + " must have exactly one of prefixMatch, fullPathMatch and pathTemplateMatch.")
	}
	var err error
	switch {
	case m.PrefixMatch != "":
		err = urlPath(path+".prefixMatch", m.PrefixMatch, 1024)
	case m.FullPathMatch != "":
		err = urlPath(path+".fullPathMatch", m.FullPathMatch, 1024)
	case m.IgnoreCase:
		err = invalid(path + ".ignoreCase applies to prefixMatch and fullPathMatch only.")
	default:
		_, err = compileTemplate(path+".pathTemplateMatch", m.PathTemplateMatch)
	}
	if err != nil {
		return err
	}
	if err := atMost(path+".headerMatches", len(m.HeaderMatches), 0, maxHeaderMatches); err != nil {
		return err
	}
	for i, h := range m.HeaderMatches {
		path := fmt.Sprintf("%s.headerMatches[%d]", path, i)
		if h.HeaderName != ":method" && !tokenPattern.MatchString(h.HeaderName) {
			return invalid(path + ".headerName must be the name of a header, or :method.")
		}
		given := 0
		for _, set := range []bool{h.PresentMatch, h.ExactMatch != "", h.PrefixMatch != "", h.SuffixMatch != ""} {
			if set {
				given++
			}
		}
		if given != 1 {
			return invalid(path + " must have exactly one of exactMatch, prefixMatch, suffixMatch and presentMatch, which can only be true.")
		}
	}
	if err := atMost(path+".queryParameterMatches", len(m.QueryParameterMatches), 0, maxQueryMatches); err != nil {
		return err
	}
	for i, q := range m.QueryParameterMatches {
		path := fmt.Sprintf("%s.queryParameterMatches[%d]", path, i)
		if err := length(path+".name", q.Name, 32); err != nil {
			return err
		}
		if q.PresentMatch == (q.ExactMatch != "") {
			return invalid(path + " must have exactly one of exactMatch and presentMatch, which can only be true.")
		}
		if len(q.ExactMatch) > 64 {
			return length(path+".exactMatch", q.ExactMatch, 64)
		}
	}
	return nil
}

var (
	defaultMethods = []string{"GET", "HEAD", "OPTIONS"}
	redirectCodes  = map[string]int{"": 301, "MOVED_PERMANENTLY_DEFAULT": 301, "FOUND": 302, "SEE_OTHER": 303, "TEMPORARY_REDIRECT": 307, "PERMANENT_REDIRECT": 308}
	// The variables of https://docs.cloud.google.com/media-cdn/docs/custom-headers
	// that have a value in the simulator.
	requestVariables  = []string{"{host}"}
	responseVariables = []string{"{host}", "{origin_name}", "{cdn_cache_status}"}
	// A conditional or partial request is answered from the request itself, and
	// the other headers belong to the connection.
	fixedRequestHeaders = []string{"host", "range", "if-match", "if-none-match", "if-modified-since", "if-unmodified-since", "if-range",
		"connection", "content-length", "transfer-encoding", "te", "trailer", "upgrade"}
	// The response of the local path has the origin of the simulator: no
	// configuration may set a header by which a browser changes what it does there.
	openResponseHeaders  = []string{"cache-status", "client-geo", "content-disposition", "content-language", "server", "vary", "via"}
	fixedResponseHeaders = []string{"x-content-type-options", "x-frame-options", "x-xss-protection", "x-dns-prefetch-control"}
)

func responseHeader(name string) bool {
	name = strings.ToLower(name)
	return slices.Contains(openResponseHeaders, name) || strings.HasPrefix(name, "x-") && !slices.Contains(fixedResponseHeaders, name) &&
		!strings.HasPrefix(name, "x-simulator-") && !strings.HasPrefix(name, "x-tenkacloud-")
}

func requestHeader(name string) bool {
	name = strings.ToLower(name)
	return !slices.Contains(fixedRequestHeaders, name) && !strings.HasPrefix(name, "x-simulator-") && !strings.HasPrefix(name, "x-tenkacloud-")
}

func (a *headerAction) check(path string) error {
	add := func(member string, headers []addHeader, open func(string) bool, variables []string) error {
		if err := atMost(path+"."+member, len(headers), 0, maxHeaderActions); err != nil {
			return err
		}
		for i, h := range headers {
			path := fmt.Sprintf("%s.%s[%d]", path, member, i)
			if !tokenPattern.MatchString(h.HeaderName) || !open(h.HeaderName) {
				return invalid(path + ".headerName is not the name of a header that a route can change in the simulator. See docs/gcp-media-cdn.md.")
			}
			if h.HeaderValue == "" || strings.ContainsFunc(h.HeaderValue, func(r rune) bool { return r < ' ' || r > '~' }) {
				return invalid(path + ".headerValue must have printable ASCII characters.")
			}
			for _, name := range variable.FindAllString(h.HeaderValue, -1) {
				if !slices.Contains(variables, name) {
					return invalid(fmt.Sprintf("%s.headerValue: the simulator has no value for %.64s. It knows %s here.", path, name, strings.Join(variables, ", ")))
				}
			}
		}
		return nil
	}
	remove := func(member string, headers []removeHeader, open func(string) bool) error {
		for i, h := range headers {
			if !tokenPattern.MatchString(h.HeaderName) || !open(h.HeaderName) {
				return invalid(fmt.Sprintf("%s.%s[%d].headerName is not the name of a header that a route can change in the simulator. See docs/gcp-media-cdn.md.", path, member, i))
			}
		}
		return atMost(path+"."+member, len(headers), 0, maxHeaderActions)
	}
	if err := add("requestHeadersToAdd", a.RequestHeadersToAdd, requestHeader, requestVariables); err != nil {
		return err
	}
	if err := add("responseHeadersToAdd", a.ResponseHeadersToAdd, responseHeader, responseVariables); err != nil {
		return err
	}
	if err := remove("requestHeadersToRemove", a.RequestHeadersToRemove, requestHeader); err != nil {
		return err
	}
	return remove("responseHeadersToRemove", a.ResponseHeadersToRemove, responseHeader)
}

func (u *urlRedirect) check(path string, prefixes bool) error {
	if _, known := redirectCodes[u.RedirectResponseCode]; !known {
		return invalid(path + ".redirectResponseCode is not one of MOVED_PERMANENTLY_DEFAULT, FOUND, SEE_OTHER, TEMPORARY_REDIRECT and PERMANENT_REDIRECT.")
	}
	if u.HostRedirect != "" && !validHost(u.HostRedirect) {
		return invalid(path + ".hostRedirect must be a lowercase host name.")
	}
	switch {
	case u.PathRedirect != "" && u.PrefixRedirect != "":
		return invalid(path + " can have only one of pathRedirect and prefixRedirect.")
	case u.PathRedirect != "":
		return urlPath(path+".pathRedirect", u.PathRedirect, 1024)
	case u.PrefixRedirect != "" && !prefixes:
		return invalid(path + ".prefixRedirect replaces a prefixMatch, so every match rule of the route must have one.")
	case u.PrefixRedirect != "":
		return urlPath(path+".prefixRedirect", u.PrefixRedirect, 1024)
	}
	return nil
}

func (w *urlRewrite) check(path string, rules []matchRule, templates int) error {
	switch {
	case (w.PathPrefixRewrite == "") == (w.PathTemplateRewrite == ""):
		return invalid(path + " must have exactly one of pathPrefixRewrite and pathTemplateRewrite.")
	case w.PathPrefixRewrite != "" && templates > 0:
		return invalid(path + ".pathPrefixRewrite needs prefixMatch or fullPathMatch in every match rule of the route.")
	case w.PathPrefixRewrite != "":
		return urlPath(path+".pathPrefixRewrite", w.PathPrefixRewrite, 1024)
	case templates != len(rules):
		return invalid(path + ".pathTemplateRewrite needs pathTemplateMatch in every match rule of the route.")
	}
	if err := urlPath(path+".pathTemplateRewrite", variable.ReplaceAllString(w.PathTemplateRewrite, "x"), 1024); err != nil || len(w.PathTemplateRewrite) > 255 || strings.Contains(w.PathTemplateRewrite, "*") {
		return invalid(path + ".pathTemplateRewrite must be a path of at most 255 characters that begins with /, with variables in the form {name}.")
	}
	for _, rule := range rules {
		t, err := compileTemplate(path, rule.PathTemplateMatch)
		if err != nil {
			return err
		}
		for _, name := range variable.FindAllString(w.PathTemplateRewrite, -1) {
			if t.SubexpIndex(name[1:len(name)-1]) < 0 {
				return invalid(fmt.Sprintf("%s.pathTemplateRewrite uses %.64s, which a pathTemplateMatch of the route does not capture.", path, name))
			}
		}
	}
	return nil
}

// seconds reads a duration in whole seconds.
func seconds(text string) (int64, bool) {
	digits, unit := strings.CutSuffix(text, "s")
	value, err := strconv.ParseUint(digits, 10, 40)
	return int64(value), unit && err == nil
}

// ttl reads an optional duration of at most most seconds.
func ttl(path, text string, unset, least, most int64) (int64, error) {
	if text == "" {
		return unset, nil
	}
	value, whole := seconds(text)
	if !whole || value < least || value > most {
		return 0, invalid(fmt.Sprintf("%s must be a duration in whole seconds from %ds to %ds, such as 60s.", path, least, most))
	}
	return value, nil
}

const (
	allStatic, forceAll, originHeaders, bypass = "CACHE_ALL_STATIC", "FORCE_CACHE_ALL", "USE_ORIGIN_HEADERS", "BYPASS_CACHE"
	requireSignatures                          = "REQUIRE_SIGNATURES"
	defaultTTL, defaultMaxTTL                  = 3600, 86400
)

// mode is the cache mode of a route, whose policy may be absent.
func (p *cdnPolicy) mode() string {
	if p == nil || p.CacheMode == "" {
		return allStatic
	}
	return p.CacheMode
}

func (p *cdnPolicy) check(path string) error {
	mode := p.mode()
	if !slices.Contains([]string{allStatic, forceAll, originHeaders, bypass}, mode) {
		return invalid(path + ".cacheMode is not one of CACHE_ALL_STATIC, FORCE_CACHE_ALL, USE_ORIGIN_HEADERS and BYPASS_CACHE.")
	}
	if (mode == originHeaders || mode == bypass) && p.DefaultTTL+p.ClientTTL+p.MaxTTL != "" || mode == forceAll && p.MaxTTL != "" {
		return invalid(path + ": CACHE_ALL_STATIC takes defaultTtl, maxTtl and clientTtl, FORCE_CACHE_ALL takes defaultTtl and clientTtl, and the other cache modes take none of them.")
	}
	standard, err := ttl(path+".defaultTtl", p.DefaultTTL, defaultTTL, 0, maxTTL)
	if err != nil {
		return err
	}
	most, err := ttl(path+".maxTtl", p.MaxTTL, defaultMaxTTL, 0, maxTTL)
	if err != nil {
		return err
	}
	client, err := ttl(path+".clientTtl", p.ClientTTL, 0, 0, maxClientTTL)
	if err != nil {
		return err
	}
	if mode == allStatic && standard > most {
		return invalid(path + ".defaultTtl, which is 3600s if it is not set, cannot be greater than maxTtl, which is 86400s if it is not set.")
	}
	if p.DefaultTTL != "" && client > standard || p.MaxTTL != "" && client > most {
		return invalid(path + ".clientTtl cannot be greater than defaultTtl or maxTtl.")
	}
	if len(p.NegativeCachingPolicy) > 0 && !p.NegativeCaching {
		return invalid(path + ".negativeCachingPolicy needs negativeCaching.")
	}
	for code, text := range p.NegativeCachingPolicy {
		if !slices.Contains(negativeCodes, code) {
			return invalid(path + ".negativeCachingPolicy can name these status codes: " + strings.Join(negativeCodes, ", ") + ".")
		}
		if text == "" {
			text = "none"
		}
		if _, err := ttl(path+".negativeCachingPolicy."+code, text, 0, 0, 86400); err != nil {
			return err
		}
	}
	switch p.SignedRequestMode {
	case "", "DISABLED":
		if p.SignedRequestKeyset != "" || p.SignedRequestMaximumExpirationTTL != "" {
			return invalid(path + ".signedRequestKeyset and signedRequestMaximumExpirationTtl need the signedRequestMode REQUIRE_SIGNATURES.")
		}
	case requireSignatures:
		if p.SignedRequestKeyset == "" {
			return invalid(path + ".signedRequestMode REQUIRE_SIGNATURES needs a signedRequestKeyset.")
		}
		if _, err := ttl(path+".signedRequestMaximumExpirationTtl", p.SignedRequestMaximumExpirationTTL, 0, 1, maxExpirationTTL); err != nil {
			return err
		}
	default:
		return invalid(path + ".signedRequestMode can be DISABLED or REQUIRE_SIGNATURES. The simulator does not validate tokens.")
	}
	if p.CacheKeyPolicy != nil {
		return p.CacheKeyPolicy.check(path + ".cacheKeyPolicy")
	}
	return nil
}

var (
	negativeCodes = []string{"300", "301", "302", "307", "308", "400", "403", "404", "405", "410", "421", "451", "500", "501", "502", "503", "504"}
	negativeTTLs  = map[int]int64{300: 600, 301: 600, 308: 600, 404: 120, 405: 60, 410: 120, 451: 120, 501: 60}
	// https://docs.cloud.google.com/media-cdn/docs/caching#include-headers
	unkeyedHeaders = []string{"accept-encoding", "accept", "authorization", "connection", "content-md5", "content-type", "cookie", "date", "forwarded",
		"from", "host", "if-match", "if-modified-since", "if-none-match", "origin", "proxy-authorization", "range", "referer", "referrer", "user-agent",
		"want-digest", "x-csrf-token", "x-csrftoken", "x-forwarded-for"}
)

func (p *cacheKeyPolicy) check(path string) error {
	if len(p.IncludedQueryParameters) > 0 && len(p.ExcludedQueryParameters) > 0 || p.ExcludeQueryString && len(p.IncludedQueryParameters)+len(p.ExcludedQueryParameters) > 0 {
		return invalid(path + " can have only one of excludeQueryString, includedQueryParameters and excludedQueryParameters.")
	}
	for _, name := range slices.Concat(p.IncludedQueryParameters, p.ExcludedQueryParameters) {
		if err := length(path+": the name of a query parameter", name, 32); err != nil {
			return err
		}
	}
	if err := atMost(path+": a list of query parameters", len(p.IncludedQueryParameters)+len(p.ExcludedQueryParameters), 0, maxKeyParameters); err != nil {
		return err
	}
	for _, name := range p.IncludedHeaderNames {
		lower := strings.ToLower(name)
		if name != ":method" && !tokenPattern.MatchString(name) || slices.Contains(unkeyedHeaders, lower) || strings.HasPrefix(lower, "access-control-") || strings.HasPrefix(lower, "sec-fetch-") {
			return invalid(fmt.Sprintf("%s.includedHeaderNames: %.64q cannot be in a cache key.", path, name))
		}
	}
	if err := atMost(path+".includedHeaderNames", len(p.IncludedHeaderNames), 0, maxKeyHeaders); err != nil {
		return err
	}
	for _, name := range p.IncludedCookieNames {
		if !tokenPattern.MatchString(name) || strings.HasPrefix(strings.ToLower(name), "edge-cache-") {
			return invalid(fmt.Sprintf("%s.includedCookieNames: %.64q cannot be in a cache key.", path, name))
		}
	}
	return atMost(path+".includedCookieNames", len(p.IncludedCookieNames), 0, maxKeyCookies)
}

// bucket returns the name of the bucket that the origin addresses, if any.
func (o *origin) bucket() (string, bool) {
	name, scheme := strings.CutPrefix(o.OriginAddress, "gs://")
	if !scheme {
		if name, scheme = strings.CutSuffix(o.OriginAddress, ".storage.googleapis.com"); !scheme {
			return "", false
		}
	}
	return name, true
}

var retryConditions = []string{"CONNECT_FAILURE", "HTTP_5XX", "GATEWAY_ERROR", "RETRIABLE_4XX", "NOT_FOUND", "FORBIDDEN"}

func (o *origin) check(e *Engine, id string) ([]reference, error) {
	if name, ok := o.bucket(); ok {
		if !bucketName.MatchString(name) {
			return nil, invalid("originAddress does not name a valid Cloud Storage bucket.")
		}
	} else if address, err := netip.ParseAddr(o.OriginAddress); err == nil {
		if !address.IsGlobalUnicast() || address.IsPrivate() || address.Zone() != "" {
			return nil, invalid("originAddress must be publicly routable if it is an IP address.")
		}
	} else if host := strings.ToLower(o.OriginAddress); !validHost(host) || !strings.Contains(host, ".") {
		return nil, invalid("originAddress must be gs://BUCKET, BUCKET.storage.googleapis.com, a fully qualified domain name or a public IP address, without a protocol, a port or a slash.")
	}
	if o.MaxAttempts < 0 || o.MaxAttempts > 4 {
		return nil, invalid("maxAttempts must be from 1 to 4.")
	}
	for _, condition := range o.RetryConditions {
		if !slices.Contains(retryConditions, condition) {
			return nil, invalid("retryConditions can have " + strings.Join(retryConditions, ", ") + ".")
		}
	}
	if err := distinct("retryConditions", o.RetryConditions); err != nil || o.FailoverOrigin == "" {
		return nil, err
	}
	next, err := e.refer(origins, "failoverOrigin", o.FailoverOrigin)
	if err == nil && next.id == id {
		err = invalid("failoverOrigin cannot be the origin itself.")
	}
	return []reference{next}, err
}

// retries reports whether an answer with this status, or no answer if it is 0,
// makes another attempt.
func (o *origin) retries(status int) bool {
	conditions := o.RetryConditions
	if len(conditions) == 0 {
		conditions = []string{"CONNECT_FAILURE"}
	}
	return slices.ContainsFunc(conditions, func(condition string) bool {
		switch condition {
		case "CONNECT_FAILURE":
			return status == 0
		case "HTTP_5XX":
			return status >= 500
		case "GATEWAY_ERROR":
			return status >= 502 && status <= 504
		case "RETRIABLE_4XX":
			return status == 409 || status == 429
		case "NOT_FOUND":
			return status == 404
		}
		return status == 403
	})
}

func (k *keyset) check(*Engine, string) ([]reference, error) {
	if err := atMost("publicKeys", len(k.PublicKeys), 1, maxPublicKeys); err != nil {
		return nil, err
	}
	ids := []string{}
	for i, key := range k.PublicKeys {
		if !idPattern.MatchString(key.ID) {
			return nil, invalid(fmt.Sprintf("publicKeys[%d].id must have 1 to 64 letters, digits, underscores and hyphens and begin with a letter.", i))
		}
		if len(key.Value) != 43 && len(key.Value) != 44 || key.bytes() == nil {
			return nil, invalid(fmt.Sprintf("publicKeys[%d].value must be the 32 bytes of an Ed25519 public key in URL-safe base64, with 43 characters or, padded, 44.", i))
		}
		ids = append(ids, key.ID)
	}
	return nil, distinct("publicKeys", ids)
}

// bytes returns the 32 bytes of the key, or nil.
func (k *publicKey) bytes() []byte {
	if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSuffix(k.Value, "=")); err == nil && len(raw) == 32 {
		return raw
	}
	return nil
}
