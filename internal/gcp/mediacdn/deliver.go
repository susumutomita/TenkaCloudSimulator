package mediacdn

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/dataplane"
)

// DataPlanePrefix is the local path of the services. It is the simulator's
// own: a service has no edge location, address, certificate or DNS name.
// /_simulator/providers/gcp/edgecache/<service>/<host>/<path> stands for a
// request to http://<host>/<path> that reached the service.
const DataPlanePrefix = "/_simulator/providers/gcp" + edgePrefix

const (
	edgePrefix = "/edgecache/"
	// The documented bounds of a request.
	maxRequestHeader, maxRequestBody = 16 << 10, 16 << 10
	maxAttempts                      = 4 // over all origins of a request
	report                           = "X-Simulator-Media-CDN-"
)

// Object is an object of a local bucket.
type Object struct {
	Data        []byte
	ContentType string
	ETag        string // with its quotation marks
	Updated     time.Time
}

// ErrNoObject is the error of Config.Object if the project has no such object.
var ErrNoObject = errors.New("no such object")

func statusText(status int) string { return strconv.Itoa(status) }

func plain(w http.ResponseWriter, r *http.Request, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, message+"\n")
	}
}

func (e *Engine) deliver(w http.ResponseWriter, r *http.Request) {
	dataplane.Protect(w.Header())
	w.Header().Set("Cache-Control", "no-store")
	if subject, known := e.config.Subject(r.Context()); !known || subject == "" {
		plain(w, r, http.StatusUnauthorized, "An authenticated simulator session is required.")
		return
	}
	id, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), edgePrefix), "/")
	authority, path, _ := strings.Cut(rest, "/")
	a := &asked{method: r.Method, scheme: "http", authority: strings.ToLower(authority), path: "/" + path, query: r.URL.RawQuery, header: dataplane.Headers(r)}
	if r.TLS != nil {
		a.scheme = "https"
	}
	var port string
	a.host, port, _ = strings.Cut(a.authority, ":")
	if _, err := strconv.ParseUint(cmp.Or(port, "80"), 10, 16); err != nil || !validHost(a.host) {
		plain(w, r, http.StatusBadRequest, "Name a service, a host and a path: "+DataPlanePrefix+"SERVICE/HOST/PATH")
		return
	}
	size := len(a.path) + len(a.query)
	for name, values := range a.header {
		size += len(name) + len(strings.Join(values, ""))
	}
	if size > maxRequestHeader {
		plain(w, r, http.StatusRequestHeaderFieldsTooLarge, "The path and the headers of a request have at most 16 KiB.")
		return
	}
	if body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody)); err != nil {
		plain(w, r, http.StatusRequestEntityTooLarge, "The body of a request has at most 16 KiB.")
		return
	} else if len(body) > 0 {
		plain(w, r, http.StatusBadRequest, "The simulator only reads objects through Media CDN, so the request must not have a body.")
		return
	}
	var s service
	seq, err := e.read(r.Context(), services, id, &s)
	if refusal := (*apiError)(nil); errors.As(err, &refusal) {
		plain(w, r, http.StatusNotFound, "The project has no Media CDN service of this name.")
		return
	}
	if err == nil {
		err = e.answer(w, r, seq, &s, id, a)
	}
	if err != nil {
		plain(w, r, http.StatusInternalServerError, "The simulator could not read the configuration or the object.")
	}
}

// answer answers a request to a service. An error is one of the simulator.
func (e *Engine) answer(w http.ResponseWriter, r *http.Request, seq int64, s *service, id string, a *asked) error {
	// A signed path component is not a part of the URL. Without a route that
	// asks for signatures, it is a path like any other.
	sent := a.path
	raw, before, token := withoutToken(sent)
	a.path = normalize(raw)
	c, why := s.route(a)
	if token != "" && (c == nil || c.policy().signed() == "") {
		token, raw = "", sent
		a.path = normalize(raw)
		c, why = s.route(a)
	}
	if c == nil {
		plain(w, r, http.StatusNotFound, why)
		return nil
	}
	w.Header().Set(report+"Route", fmt.Sprintf("%s/%d", c.matcher, c.rule.Priority))
	allowed := defaultMethods
	if c.rule.RouteMethods != nil {
		allowed = c.rule.RouteMethods.AllowedMethods
	}
	if !slices.Contains(allowed, a.method) {
		w.Header().Set("Allow", strings.Join(allowed, ", "))
		plain(w, r, http.StatusMethodNotAllowed, "The route does not allow this method.")
		return nil
	}
	var unique [16]byte
	_, _ = rand.Read(unique[:])
	w.Header().Set("Server", "Google-Edge-Cache")
	w.Header().Set("X-Request-Id", hex.EncodeToString(unique[:]))
	if u := c.rule.URLRedirect; u != nil {
		c.respond(w, a, "", "")
		// The browser stays in the simulator. The header has what Media CDN sends.
		host, rest := u.target(c, a)
		w.Header().Set(report+"Location", a.scheme+"://"+host+rest)
		w.Header().Set("Location", DataPlanePrefix+id+"/"+host+rest)
		plain(w, r, redirectCodes[u.RedirectResponseCode], "The route redirects to "+a.scheme+"://"+host+rest)
		return nil
	}
	p := c.policy()
	if name := p.signed(); name != "" {
		signature := readSignature(a, raw, before, token)
		keys, err := e.keyset(r.Context(), name)
		if err != nil {
			return err
		}
		if why := signature.refuses(a, p, last(name), keys, e.config.Now().Unix(), dataplane.Client(r)); why != "" {
			plain(w, r, http.StatusForbidden, why)
			return nil
		}
	}
	if a.method == http.MethodOptions {
		plain(w, r, http.StatusNotImplemented, "The simulator does not send OPTIONS to a bucket.")
		return nil
	}
	got, state, why, err := e.fetch(r.Context(), seq, c, a)
	if err != nil {
		return err
	}
	if why != "" {
		w.Header().Set(report+"Reason", why)
	}
	if got.origin == "" {
		c.respond(w, a, "", "")
		plain(w, r, http.StatusBadGateway, "502 Bad Gateway: no origin answered. "+why)
		return nil
	}
	w.Header().Set(report+"Cache", state)
	w.Header().Set(report+"Origin", got.origin)
	w.Header().Set("Content-Type", got.ContentType)
	if state == hit {
		w.Header().Set("Age", strconv.FormatInt(int64(e.config.Now().Sub(got.filled)/time.Second), 10))
	}
	w.Header().Set(report+"Cache-Control", p.clientControl(got, state))
	if got.status != http.StatusOK {
		c.respond(w, a, state, got.origin)
		w.WriteHeader(got.status)
		if a.method != http.MethodHead {
			_, _ = w.Write(got.Data)
		}
		return nil
	}
	w.Header().Set("Etag", got.ETag)
	c.respond(w, a, state, got.origin)
	http.ServeContent(w, r, "", got.Updated, bytes.NewReader(got.Data))
	return nil
}

// last returns the ID at the end of a resource name.
func last(name string) string { return name[strings.LastIndexByte(name, '/')+1:] }

// respond applies the response header actions of the route.
func (c *chosen) respond(w http.ResponseWriter, a *asked, state, origin string) {
	if h := c.rule.HeaderAction; h != nil {
		change(w.Header(), h.ResponseHeadersToRemove, h.ResponseHeadersToAdd, func(name string) string {
			return map[string]string{"{host}": a.authority, "{origin_name}": origin, "{cdn_cache_status}": state}[name]
		})
	}
}

func (c *chosen) policy() *cdnPolicy {
	if c.rule.RouteAction == nil {
		return nil
	}
	return c.rule.RouteAction.CDNPolicy
}

// signed returns the keyset that must have signed a request, or "".
func (p *cdnPolicy) signed() string {
	if p == nil || p.SignedRequestMode != requireSignatures {
		return ""
	}
	return p.SignedRequestKeyset
}

// The values of {cdn_cache_status}, for one cache without a location.
const hit, miss, uncached, bypassed = "hit", "fetch, miss", "fetch, uncacheable", "fetch, bypassed"

// ttl returns for how long an answer stays in the cache, or why it does not.
func (p *cdnPolicy) ttl(status int) (int64, string) {
	if p.mode() != forceAll {
		return 0, "The buckets of the simulator are private, and an answer of a private bucket has cache-control: private. Only FORCE_CACHE_ALL caches it."
	}
	if status == http.StatusOK {
		value, _ := ttl("", p.DefaultTTL, defaultTTL, 0, maxTTL)
		return value, ""
	}
	if !p.NegativeCaching {
		return 0, "The route does not have negativeCaching, so only successful answers are cached."
	}
	if text, given := p.NegativeCachingPolicy[statusText(status)]; given {
		value, _ := seconds(text)
		return value, ""
	}
	if value, given := negativeTTLs[status]; given && len(p.NegativeCachingPolicy) == 0 {
		return value, ""
	}
	return 0, "negativeCachingPolicy does not name this status code."
}

// clientControl is the Cache-Control that Media CDN sends with an answer. A
// hit may come from another route, or from before a change of the route, whose
// policy may be absent now. So the time is the one with which it was stored.
func (p *cdnPolicy) clientControl(got *entry, state string) string {
	if state != hit && state != miss {
		return "private"
	}
	value := int64(got.expires.Sub(got.filled) / time.Second)
	if p != nil {
		if client, given := seconds(p.ClientTTL); given {
			value = client
		}
	}
	return fmt.Sprintf("public,max-age=%d", value)
}

// fetch returns the answer to a request from the cache or an origin, what the
// cache did, and why it did not store the answer.
func (e *Engine) fetch(ctx context.Context, seq int64, c *chosen, a *asked) (*entry, string, string, error) {
	p := c.policy()
	if h := c.rule.HeaderAction; h != nil {
		change(a.header, h.RequestHeadersToRemove, h.RequestHeadersToAdd, func(string) string { return a.authority })
	}
	if p.mode() == bypass {
		got, why, err := e.fill(ctx, c, a.path)
		return &entry{answer: got}, bypassed, why, err
	}
	var policy *cacheKeyPolicy
	if p != nil {
		policy = p.CacheKeyPolicy
	}
	key := policy.key(a)
	found, epoch := e.cache.get(seq, key, e.config.Now())
	if found != nil {
		return found, hit, "", nil
	}
	got, why, err := e.fill(ctx, c, a.path)
	// The host is a part of the whole URL, which must not stay in memory with it.
	next := &entry{answer: got, service: seq, key: key, host: strings.Clone(a.host), path: a.path, filled: e.config.Now()}
	if err != nil || got.origin == "" {
		return next, uncached, why, err
	}
	seconds, why := p.ttl(got.status)
	control := strings.ToLower(strings.Join(a.header.Values("Cache-Control"), ","))
	switch {
	case why != "":
	case slices.ContainsFunc(strings.Split(control, ","), func(directive string) bool { return strings.TrimSpace(directive) == "no-store" }):
		why = "The request has cache-control: no-store."
	case len(a.header.Values("Authorization")) > 0:
		why = "The request has an Authorization header and the answer is not public."
	default:
		// With a TTL of 0 the next request asks the origin again.
		next.expires = next.filled.Add(time.Duration(seconds) * time.Second)
		e.cache.put(next, epoch)
		return next, miss, "", nil
	}
	return next, uncached, why, nil
}

// fill asks the origin of the route and then its failover origins. An answer
// that makes another attempt is not returned to the client.
func (e *Engine) fill(ctx context.Context, c *chosen, path string) (answer, string, error) {
	path = c.rewrite(path)
	id, why, attempts := last(c.rule.Origin), "", 0
	for id != "" {
		var o origin
		if _, err := e.read(ctx, origins, id, &o); err != nil {
			return answer{}, "", err
		}
		for range min(max(o.MaxAttempts, 1), maxAttempts-attempts) {
			attempts++
			got, err := e.ask(ctx, &o, path)
			if err != nil {
				return answer{}, "", err
			}
			if why = "The origin " + id + " answered with a status that its retryConditions name."; got.status == 0 {
				why = "The origin " + id + " is not a bucket of the simulator, which contacts no other origin."
			} else if !o.retries(got.status) {
				got.origin = id
				return got, "", nil
			}
			if !o.retries(got.status) {
				return answer{}, why, nil
			}
		}
		if attempts == maxAttempts {
			break
		}
		id = last(o.FailoverOrigin)
	}
	return answer{}, why, nil
}

// ask reads an object as Cloud Storage serves it. The status is 0 if the
// origin is not a bucket: the simulator does not contact it.
func (e *Engine) ask(ctx context.Context, o *origin, path string) (answer, error) {
	bucket, local := o.bucket()
	if !local {
		return answer{}, nil
	}
	name, err := url.PathUnescape(strings.TrimPrefix(path, "/"))
	if err == nil && name != "" {
		object, err := e.config.Object(ctx, bucket, name)
		if !errors.Is(err, ErrNoObject) {
			return answer{Object: object, status: http.StatusOK}, err
		}
	}
	text := "<?xml version='1.0' encoding='UTF-8'?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>"
	return answer{Object: Object{Data: []byte(text), ContentType: "application/xml; charset=UTF-8"}, status: http.StatusNotFound}, nil
}
