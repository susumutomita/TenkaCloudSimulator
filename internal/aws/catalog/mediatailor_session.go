package catalog

import (
	"bufio"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// The MediaTailor playback data plane: ad insertion sessions and HLS
// manifest rewriting. AWS serves it on the playback endpoints of a
// configuration; the simulator serves the same paths on its own origin
// (mtEndpointBase) to requests routed to mediatailor.
//
// The rewrite is deterministic and local. Origin manifests are read only
// from same-Region objects of the simulator's own S3 store, after
// s3:GetObject is authorized for the caller. The ad decision server is
// never contacted: AWS inserts only ads it has transcoded, the simulator
// transcodes nothing, so every avail keeps the underlying content, which is
// what the guide documents when no ad can be inserted and no slate is used.

const mtSessionSchema = `CREATE TABLE IF NOT EXISTS aws_mediatailor_sessions(
	region TEXT NOT NULL, id TEXT NOT NULL, config TEXT NOT NULL, config_seq INTEGER NOT NULL,
	asset TEXT NOT NULL, mode TEXT NOT NULL CHECK(mode IN ('server','client')),
	variants TEXT NOT NULL, created_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL,
	PRIMARY KEY(region, id))`

// mtSessionsPerRegion bounds stored sessions; a simulator limit that tests
// lower to reach it.
var mtSessionsPerRegion = 1000

const (
	// mtManifestLimit is the documented 2 MB manifest size quota.
	mtManifestLimit = 2 << 20
	// mtFirstLife is how long a session lives before its first media
	// playlist gives it a manifest duration; a simulator choice.
	mtFirstLife = 10 * time.Minute
	// mtVariantLimit bounds the renditions of one multivariant playlist; a
	// simulator limit.
	mtVariantLimit = 64
	// mtBodyLimit bounds a session initialization body; a simulator limit.
	mtBodyLimit = 64 << 10
)

var (
	mtDataPath     = regexp.MustCompile(`^/v1/(master|session|manifest|tracking|dash)/([^/]+)/([^/]+)/(.*)$`)
	mtVariantPath  = regexp.MustCompile(`^([0-9a-f]{32})/([0-9]{1,3})\.m3u8$`)
	mtTrackingPath = regexp.MustCompile(`^([0-9a-f]{32})$`)
	mtVirtualHost  = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])\.s3(?:[.-]([a-z]{2}(?:-[a-z]+)+-[0-9]))?\.amazonaws\.com$`)
	mtPathHost     = regexp.MustCompile(`^s3(?:[.-]([a-z]{2}(?:-[a-z]+)+-[0-9]))?\.amazonaws\.com$`)
	mtAttributeURI = regexp.MustCompile(`URI="([^"]+)"(?:,|$)`)
)

// mtFailure is one data plane refusal.
type mtFailure struct {
	status  int
	code    string
	message string
}

func (f *mtFailure) Error() string { return f.message }

func mtFail(status int, code, format string, args ...any) *mtFailure {
	return &mtFailure{status: status, code: code, message: fmt.Sprintf(format, args...)}
}

func (e *Engine) mtBinding() *binding {
	for _, b := range e.bySigning[mtModel] {
		if b.spec.Model == mtModel {
			return b
		}
	}
	return nil
}

// serveMediaTailorPlayback answers the playback paths of mediatailor.
func (e *Engine) serveMediaTailorPlayback(w http.ResponseWriter, r *http.Request) bool {
	if restService(r) != mtModel || r.Header.Get("X-Amz-Target") != "" || !strings.HasPrefix(r.URL.Path, "/v1/") {
		return false
	}
	b := e.mtBinding()
	if b == nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	region, err := e.region(r, b)
	if err != nil {
		var f *fault
		if errors.As(err, &f) && f.kind == "denied" {
			mtWrite(w, mtFail(http.StatusForbidden, "AccessDeniedException", "%s", f.message))
		} else {
			mtWrite(w, mtFail(http.StatusBadRequest, "BadRequestException", "%s", err.Error()))
		}
		return true
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	q := &request{e: e, b: b, region: region, principal: principal, ctx: r.Context(), header: r.Header, w: w}
	if err := q.mtPlay(w, r); err != nil {
		var refused *mtFailure
		var f *fault
		switch {
		case errors.As(err, &refused):
			mtWrite(w, refused)
		case errors.As(err, &f) && f.kind == "denied":
			mtWrite(w, mtFail(http.StatusForbidden, "AccessDeniedException", "%s", f.message))
		default:
			mtWrite(w, mtFail(http.StatusInternalServerError, "InternalServerError", "Simulator playback state operation failed."))
		}
	}
	return true
}

func mtWrite(w http.ResponseWriter, f *mtFailure) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", f.code)
	w.WriteHeader(f.status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": f.message})
}

// mtPlay routes one playback request.
func (q *request) mtPlay(w http.ResponseWriter, r *http.Request) error {
	match := mtDataPath.FindStringSubmatch(r.URL.EscapedPath())
	if match == nil {
		return mtFail(http.StatusNotFound, "NotFoundException", "No playback resource is served at this path.")
	}
	kind, hash, rest := match[1], match[2], match[4]
	// EscapedPath is always validly escaped, so unescaping cannot fail.
	name, _ := url.PathUnescape(match[3])
	if kind == "dash" {
		return mtFail(http.StatusNotImplemented, "UnknownOperationException", "The simulator serves HLS playback only; DASH manifests are not rewritten.")
	}
	method := http.MethodGet
	if kind == "session" {
		method = http.MethodPost
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		return mtFail(http.StatusMethodNotAllowed, "MethodNotAllowedException", "Use %s on this path.", method)
	}
	if hash != mtAccountHash(q.e.cfg.Account) {
		return mtFail(http.StatusNotFound, "NotFoundException", "No playback configuration is served at this path.")
	}
	config, err := find(q.e.store.db, mtModel, q.region, "playbackConfiguration", "", name)
	if errors.Is(err, sql.ErrNoRows) || err == nil && config.Name != name {
		return mtFail(http.StatusNotFound, "NotFoundException", "Playback configuration %s does not exist.", name)
	}
	if err != nil {
		return err
	}
	switch kind {
	case "master":
		return q.mtMaster(w, r, config, rest)
	case "session":
		return q.mtInitialize(w, r, config, rest)
	case "manifest":
		return q.mtVariant(w, r, config, rest)
	}
	return q.mtTracking(w, r, config, rest)
}

// mtAsset checks the asset path a player appends to a prefix.
func mtAsset(escaped string) (string, error) {
	asset, _ := url.PathUnescape(escaped)
	if asset == "" || !strings.HasSuffix(asset, ".m3u8") || !utf8.ValidString(asset) || strings.ContainsFunc(asset, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return "", mtFail(http.StatusBadRequest, "BadRequestException", "The asset must be an HLS manifest path ending in .m3u8.")
	}
	return asset, nil
}

// mtQuery refuses query parameters the simulator cannot honour: ads.*
// parameters go to an ad decision server it never contacts, and origin
// parameters would change an S3 object read.
func mtQuery(r *http.Request, allowed ...string) error {
	for key := range r.URL.Query() {
		if strings.HasPrefix(key, "ads.") {
			return mtFail(http.StatusBadRequest, "BadRequestException", "Parameter %s is for the ad decision server, which the simulator never contacts.", key)
		}
		known := false
		for _, a := range allowed {
			known = known || key == a
		}
		if !known {
			return mtFail(http.StatusBadRequest, "BadRequestException", "Parameter %s is not supported: the simulator reads origins from its S3 store without query parameters.", key)
		}
	}
	return nil
}

// mtSession is one stored playback session.
type mtSession struct {
	ID, Config, Asset, Mode string
	ConfigSeq               int64
	Variants                []string
	CreatedMS, ExpiresMS    int64
}

// mtLoadSession returns a live session of this configuration. A session of
// a deleted or re-created configuration is gone; an expired one is refused
// with HTTP 400, as the quotas page documents.
func (q *request) mtLoadSession(tx querier, config row, id string) (mtSession, error) {
	var s mtSession
	var variants string
	err := tx.QueryRow("SELECT id, config, config_seq, asset, mode, variants, created_ms, expires_ms FROM aws_mediatailor_sessions WHERE region=? AND id=?", q.region, id).
		Scan(&s.ID, &s.Config, &s.ConfigSeq, &s.Asset, &s.Mode, &variants, &s.CreatedMS, &s.ExpiresMS)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (s.Config != config.Name || s.ConfigSeq != config.Seq) {
		return s, mtFail(http.StatusNotFound, "NotFoundException", "Session %s does not exist.", id)
	}
	if err != nil {
		return s, err
	}
	if q.now().UnixMilli() >= s.ExpiresMS {
		return s, mtFail(http.StatusBadRequest, "BadRequestException", "Session %s has expired.", id)
	}
	if err := json.Unmarshal([]byte(variants), &s.Variants); err != nil {
		return s, errors.New("a stored playback session is damaged")
	}
	return s, nil
}

// mtNewSession stores a session, removing expired ones first.
func (q *request) mtNewSession(tx *sql.Tx, config row, asset, mode string, variants []string) (mtSession, error) {
	now := q.now().UnixMilli()
	if _, err := tx.Exec("DELETE FROM aws_mediatailor_sessions WHERE region=? AND expires_ms<=?", q.region, now); err != nil {
		return mtSession{}, err
	}
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM aws_mediatailor_sessions WHERE region=?", q.region).Scan(&count); err != nil {
		return mtSession{}, err
	}
	if count >= mtSessionsPerRegion {
		return mtSession{}, mtFail(http.StatusTooManyRequests, "TooManyRequestsException", "The Region already holds the simulator limit of %d playback sessions.", mtSessionsPerRegion)
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return mtSession{}, err
	}
	s := mtSession{ID: hex.EncodeToString(raw[:]), Config: config.Name, ConfigSeq: config.Seq, Asset: asset, Mode: mode, Variants: variants,
		CreatedMS: now, ExpiresMS: now + mtFirstLife.Milliseconds()}
	encoded, _ := json.Marshal(variants)
	_, err := tx.Exec("INSERT INTO aws_mediatailor_sessions VALUES(?,?,?,?,?,?,?,?,?)", q.region, s.ID, s.Config, s.ConfigSeq, s.Asset, s.Mode, string(encoded), s.CreatedMS, s.ExpiresMS)
	return s, err
}

// mtOrigin resolves an origin URL to an object of the simulator's S3 store
// in this Region: virtual-hosted or path-style S3 URLs only.
func (q *request) mtOrigin(raw string) (bucket, key string, err error) {
	u, perr := url.Parse(raw)
	if perr != nil || u.Scheme != "http" && u.Scheme != "https" || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", mtFail(http.StatusBadGateway, "BadGatewayException", "The origin URL %q is not an S3 object URL of this simulator.", raw)
	}
	region := ""
	if m := mtVirtualHost.FindStringSubmatch(u.Hostname()); m != nil {
		bucket, key, region = m[1], strings.TrimPrefix(u.Path, "/"), m[2]
	} else if m := mtPathHost.FindStringSubmatch(u.Hostname()); m != nil {
		bucket, key, _ = strings.Cut(strings.TrimPrefix(u.Path, "/"), "/")
		region = m[1]
	} else {
		return "", "", mtFail(http.StatusBadGateway, "BadGatewayException", "The simulator reads origin manifests only from its own S3 buckets; %s is not contacted.", u.Hostname())
	}
	if region == "" {
		region = "us-east-1"
	}
	if region != q.region || bucket == "" || key == "" {
		return "", "", mtFail(http.StatusBadGateway, "BadGatewayException", "The origin %q must be an object in a bucket of %s.", raw, q.region)
	}
	return bucket, key, nil
}

// mtPolicy takes one view of the caller's policy before the playback
// transaction opens. The stored policy is read from the team database, whose
// only connection the transaction would hold, so origin reads are decided
// from this view and never query the policy inside the transaction.
func (q *request) mtPolicy() (func(action, resource string) string, error) {
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("MediaTailor playback requires a policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("MediaTailor playback received an empty policy snapshot")
	}
	return decide, nil
}

// mtReadOrigin authorizes s3:GetObject for the caller and reads one origin
// manifest. Authorization comes first, so a denied caller learns nothing
// about the object.
func (q *request) mtReadOrigin(tx *sql.Tx, decide func(action, resource string) string, raw string) (string, error) {
	bucket, key, err := q.mtOrigin(raw)
	if err != nil {
		return "", err
	}
	if err := q.checkDecision(decide("s3:GetObject", "arn:aws:s3:::"+bucket+"/"+key)); err != nil {
		return "", err
	}
	if q.e.cfg.MediaTailorOrigin == nil {
		return "", mtFail(http.StatusBadGateway, "BadGatewayException", "This provider has no S3 store for origin manifests.")
	}
	data, err := q.e.cfg.MediaTailorOrigin(q.ctx, tx, q.region, bucket, key, mtManifestLimit)
	if errors.Is(err, sql.ErrNoRows) {
		return "", mtFail(http.StatusBadGateway, "BadGatewayException", "The origin manifest %s/%s is missing or larger than the 2 MB manifest quota.", bucket, key)
	}
	if err != nil {
		return "", err
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	header, _, _ := strings.Cut(text, "\n")
	if !utf8.ValidString(text) || strings.TrimSuffix(header, "\r") != "#EXTM3U" {
		return "", mtFail(http.StatusBadGateway, "BadGatewayException", "The origin object %s/%s is not an HLS playlist.", bucket, key)
	}
	return text, nil
}

// mtRequireConfigGeneration confirms the detached lookup still identifies
// the config inside the transaction that uses its playback state.
func (q *request) mtRequireConfigGeneration(tx *sql.Tx, captured row) error {
	current, err := find(tx, mtModel, q.region, "playbackConfiguration", "", captured.Name)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (current.Name != captured.Name || current.Seq != captured.Seq) {
		return mtFail(http.StatusNotFound, "NotFoundException", "Playback configuration %s does not exist.", captured.Name)
	}
	return err
}

// mtSource is the content origin of a configuration.
func mtSource(config row) (string, error) {
	source, _ := config.Document["VideoContentSourceUrl"].(string)
	if source == "" {
		return "", mtFail(http.StatusBadRequest, "BadRequestException", "Playback configuration %s has no VideoContentSourceUrl.", config.Name)
	}
	if strings.ContainsAny(source, "[]") {
		return "", mtFail(http.StatusBadRequest, "BadRequestException", "Dynamic variables in VideoContentSourceUrl are not supported by the simulator.")
	}
	// A valid origin may contain just the host. Treat it as a root directory,
	// keeping the exact escaped form of any non-empty path.
	if parsed, err := url.Parse(source); err == nil && parsed.Host != "" && parsed.EscapedPath() == "" && !parsed.ForceQuery && parsed.RawQuery == "" && parsed.Fragment == "" {
		source += "/"
	}
	return source, nil
}

// mtResolve resolves a playlist URI against the playlist's own URL.
func mtResolve(base, ref string) (string, error) {
	// base is an origin URL that mtOrigin or an earlier resolution parsed.
	b, _ := url.Parse(base)
	r, err := url.Parse(ref)
	if err != nil {
		return "", mtFail(http.StatusBadGateway, "BadGatewayException", "The origin playlist names an invalid URI %q.", ref)
	}
	return b.ResolveReference(r).String(), nil
}

// mtRewriteURI changes only the URI attribute. A quoted attribute such as
// NAME can itself contain commas and the text "URI=".
func mtRewriteURI(base, line string, required bool, rewrite func(string) string) (string, error) {
	bad := func() (string, error) {
		return "", mtFail(http.StatusBadGateway, "BadGatewayException", "The origin playlist has an invalid URI attribute.")
	}
	first, last := -1, -1
	start := strings.IndexByte(line, ':') + 1
	quoted := false
	for i := start; i <= len(line); i++ {
		if i < len(line) {
			if line[i] == '"' {
				quoted = !quoted
			}
			if quoted || line[i] != ',' {
				continue
			}
		}
		field := line[start:i]
		if strings.HasPrefix(field, "URI=") {
			m := mtAttributeURI.FindStringSubmatchIndex(field)
			if first >= 0 || m == nil || m[0] != 0 || m[1] != len(field) {
				return bad()
			}
			first, last = start+m[2], start+m[3]
		}
		start = i + 1
	}
	if quoted || (first < 0 && required) {
		return bad()
	}
	if first < 0 {
		return line, nil
	}
	resolved, err := mtResolve(base, line[first:last])
	if err != nil {
		return "", err
	}
	return line[:first] + rewrite(resolved) + line[last:], nil
}

// mtLines splits a playlist into lines without the line endings.
func mtLines(text string) []string {
	var out []string
	scanner := bufio.NewScanner(strings.NewReader(text))
	scanner.Buffer(make([]byte, 0, 64<<10), mtManifestLimit)
	for scanner.Scan() {
		out = append(out, strings.TrimRight(scanner.Text(), "\r"))
	}
	return out
}

// mtIsMultivariant reports whether a playlist lists variant streams.
func mtIsMultivariant(lines []string) bool {
	for _, line := range lines {
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF") {
			return true
		}
		if strings.HasPrefix(line, "#EXTINF") {
			return false
		}
	}
	return false
}

// mtMaster serves GET /v1/master: it starts a server-side session, or with
// aws.sessionId continues a client-side one, and returns the multivariant
// playlist with every variant pointing at the session's manifests.
func (q *request) mtMaster(w http.ResponseWriter, r *http.Request, config row, escaped string) error {
	asset, err := mtAsset(escaped)
	if err != nil {
		return err
	}
	if err := mtQuery(r, "aws.sessionId"); err != nil {
		return err
	}
	source, err := mtSource(config)
	if err != nil {
		return err
	}
	// mtOrigin parses the URL and decodes the S3 key. Keep reserved
	// characters in the asset escaped until that point.
	originURL := source + escaped
	decide, err := q.mtPolicy()
	if err != nil {
		return err
	}
	var body, redirect string
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.mtRequireConfigGeneration(tx, config); err != nil {
			return err
		}
		text, err := q.mtReadOrigin(tx, decide, originURL)
		if err != nil {
			return err
		}
		lines := mtLines(text)
		var session mtSession
		if id := r.URL.Query().Get("aws.sessionId"); id != "" {
			if session, err = q.mtLoadSession(tx, config, id); err != nil {
				return err
			}
			if session.Asset != asset {
				return mtFail(http.StatusBadRequest, "BadRequestException", "Session %s was initialized for another asset.", id)
			}
		}
		if !mtIsMultivariant(lines) {
			// A media playlist at the asset path is the only variant. It is
			// checked here so a refused playlist stores no session; a new
			// session then redirects to its session manifest so that
			// playlist reloads refresh that session instead of starting
			// another.
			fresh := session.ID == ""
			if fresh {
				if session, err = q.mtNewSession(tx, config, asset, "server", []string{originURL}); err != nil {
					return err
				}
			}
			if body, err = q.mtMedia(tx, config, session, lines, originURL, source); err != nil {
				return err
			}
			if fresh {
				redirect = q.mtVariantURL(config, session.ID, 0)
			}
			return nil
		}
		var variants []string
		var out []string
		expectURI := false
		for _, line := range lines {
			switch {
			case strings.HasPrefix(line, "#EXT-X-STREAM-INF"):
				if expectURI {
					return mtFail(http.StatusBadGateway, "BadGatewayException", "The origin playlist is missing a variant URI.")
				}
				expectURI = true
				out = append(out, line)
			case strings.HasPrefix(line, "#EXT-X-MEDIA:"), strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:"):
				iframe := strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:")
				updated, err := mtRewriteURI(originURL, line, iframe, func(resolved string) string {
					if iframe {
						return q.mtContentURL(config, resolved, source)
					}
					variants = append(variants, resolved)
					return q.mtVariantURL(config, "%SESSION%", len(variants)-1)
				})
				if err != nil {
					return err
				}
				out = append(out, updated)
			case strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"), strings.HasPrefix(line, "#EXT-X-SESSION-DATA:"):
				// Session-level keys and data name content of the origin.
				// Their URI is optional (METHOD=NONE, or a VALUE instead).
				updated, err := mtRewriteURI(originURL, line, false, func(resolved string) string {
					return q.mtContentURL(config, resolved, source)
				})
				if err != nil {
					return err
				}
				out = append(out, updated)
			case expectURI && line != "" && !strings.HasPrefix(line, "#"):
				resolved, err := mtResolve(originURL, line)
				if err != nil {
					return err
				}
				variants = append(variants, resolved)
				out = append(out, q.mtVariantURL(config, "%SESSION%", len(variants)-1))
				expectURI = false
			default:
				out = append(out, line)
			}
		}
		if expectURI {
			return mtFail(http.StatusBadGateway, "BadGatewayException", "The origin playlist is missing a variant URI.")
		}
		if len(variants) == 0 || len(variants) > mtVariantLimit {
			return mtFail(http.StatusBadGateway, "BadGatewayException", "The origin multivariant playlist must list 1 to %d renditions.", mtVariantLimit)
		}
		if session.ID == "" {
			if session, err = q.mtNewSession(tx, config, asset, "server", variants); err != nil {
				return err
			}
		} else if _, err := tx.Exec("UPDATE aws_mediatailor_sessions SET variants=? WHERE region=? AND id=?", mtJSON(variants), q.region, session.ID); err != nil {
			return err
		}
		body = strings.ReplaceAll(strings.Join(out, "\n")+"\n", "%SESSION%", session.ID)
		return nil
	})
	if err != nil {
		return err
	}
	if redirect != "" {
		w.Header().Set("Location", redirect)
		w.WriteHeader(http.StatusFound)
		return nil
	}
	mtPlaylist(w, body)
	return nil
}

func mtJSON(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func mtPlaylist(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, body)
}

// mtVariantURL is the session manifest of one rendition.
func (q *request) mtVariantURL(config row, session string, index int) string {
	return fmt.Sprintf("%s/v1/manifest/%s/%s/%s/%d.m3u8", mtEndpointBase, mtAccountHash(q.e.cfg.Account), url.PathEscape(config.Name), session, index)
}

// mtContentURL places a content URI under the configuration's CDN content
// segment prefix when one is set; otherwise it is the absolute origin URL.
func (q *request) mtContentURL(config row, absolute, source string) string {
	cdn, _ := config.Document["CdnConfiguration"].(map[string]any)
	prefix, _ := cdn["ContentSegmentUrlPrefix"].(string)
	if prefix == "" {
		return absolute
	}
	if rest, ok := strings.CutPrefix(absolute, source); ok {
		return strings.TrimSuffix(prefix, "/") + "/" + rest
	}
	return absolute
}

// mtVariant serves GET /v1/manifest: one rendition of a live session.
func (q *request) mtVariant(w http.ResponseWriter, r *http.Request, config row, rest string) error {
	match := mtVariantPath.FindStringSubmatch(rest)
	if match == nil {
		return mtFail(http.StatusNotFound, "NotFoundException", "No session manifest is served at this path.")
	}
	if err := mtQuery(r); err != nil {
		return err
	}
	source, err := mtSource(config)
	if err != nil {
		return err
	}
	index, _ := strconv.Atoi(match[2])
	decide, err := q.mtPolicy()
	if err != nil {
		return err
	}
	var body string
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.mtRequireConfigGeneration(tx, config); err != nil {
			return err
		}
		session, err := q.mtLoadSession(tx, config, match[1])
		if err != nil {
			return err
		}
		if index >= len(session.Variants) {
			return mtFail(http.StatusNotFound, "NotFoundException", "Session %s has no rendition %d.", session.ID, index)
		}
		text, err := q.mtReadOrigin(tx, decide, session.Variants[index])
		if err != nil {
			return err
		}
		body, err = q.mtMedia(tx, config, session, mtLines(text), session.Variants[index], source)
		return err
	})
	if err != nil {
		return err
	}
	mtPlaylist(w, body)
	return nil
}

// mtAdMarker reports the origin ad markers MediaTailor reads.
func mtAdMarker(line string) bool {
	for _, tag := range []string{"#EXT-X-CUE-OUT", "#EXT-X-CUE-IN", "#EXT-X-SPLICEPOINT-SCTE35"} {
		if line == tag || strings.HasPrefix(line, tag+":") || tag == "#EXT-X-CUE-OUT" && strings.HasPrefix(line, "#EXT-X-CUE-OUT-CONT") {
			return true
		}
	}
	return strings.HasPrefix(line, "#EXT-X-DATERANGE:") && strings.Contains(line, "SCTE35-")
}

// mtPassthrough reports whether ad marker passthrough keeps a marker: the
// guide lists EXT-X-CUE-IN, EXT-X-CUE-OUT and EXT-X-SPLICEPOINT-SCTE35.
func mtPassthrough(config row, line string) bool {
	rules, _ := config.Document["ManifestProcessingRules"].(map[string]any)
	passthrough, _ := rules["AdMarkerPassthrough"].(map[string]any)
	if enabled, _ := passthrough["Enabled"].(bool); !enabled {
		return false
	}
	return !strings.HasPrefix(line, "#EXT-X-DATERANGE")
}

// mtMedia rewrites one media playlist: content URIs become absolute (or
// use the CDN content prefix), ad markers are removed unless passthrough
// keeps them, and the session lives for ten times the playlist duration.
func (q *request) mtMedia(tx *sql.Tx, config row, session mtSession, lines []string, playlistURL, source string) (string, error) {
	if mtIsMultivariant(lines) {
		return "", mtFail(http.StatusBadGateway, "BadGatewayException", "A rendition of the origin is itself a multivariant playlist.")
	}
	var out []string
	var duration float64
	for _, line := range lines {
		switch {
		case mtAdMarker(line):
			if mtPassthrough(config, line) {
				out = append(out, line)
			}
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil || seconds < 0 || math.IsInf(seconds, 0) || math.IsNaN(seconds) {
				return "", mtFail(http.StatusBadGateway, "BadGatewayException", "The origin playlist has an invalid segment duration %q.", value)
			}
			duration += seconds
			out = append(out, line)
		case strings.HasPrefix(line, "#EXT-X-KEY:"), strings.HasPrefix(line, "#EXT-X-MAP:"):
			updated, err := mtRewriteURI(playlistURL, line, strings.HasPrefix(line, "#EXT-X-MAP:"), func(resolved string) string {
				return q.mtContentURL(config, resolved, source)
			})
			if err != nil {
				return "", err
			}
			out = append(out, updated)
		case line != "" && !strings.HasPrefix(line, "#"):
			resolved, err := mtResolve(playlistURL, line)
			if err != nil {
				return "", err
			}
			out = append(out, q.mtContentURL(config, resolved, source))
		default:
			out = append(out, line)
		}
	}
	// The quotas page: a session expires at ten times the manifest duration.
	life := time.Duration(duration * 10 * float64(time.Second))
	if life <= 0 {
		life = mtFirstLife
	}
	expires := q.now().Add(life).UnixMilli()
	if _, err := tx.Exec("UPDATE aws_mediatailor_sessions SET expires_ms=? WHERE region=? AND id=?", expires, q.region, session.ID); err != nil {
		return "", err
	}
	return strings.Join(out, "\n") + "\n", nil
}

// mtInitialize serves POST /v1/session: client-side session
// initialization. The body may carry reportingMode; ad parameters are
// refused because the simulator never sends an ad request.
func (q *request) mtInitialize(w http.ResponseWriter, r *http.Request, config row, escaped string) error {
	asset, err := mtAsset(escaped)
	if err != nil {
		return err
	}
	if err := mtQuery(r); err != nil {
		return err
	}
	if _, err := mtSource(config); err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, mtBodyLimit+1))
	if err != nil || len(raw) > mtBodyLimit {
		return mtFail(http.StatusBadRequest, "BadRequestException", "The session initialization body must be a JSON object of at most 64 KiB.")
	}
	mode := "client"
	if len(strings.TrimSpace(string(raw))) > 0 {
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil || body == nil {
			return mtFail(http.StatusBadRequest, "BadRequestException", "The session initialization body must be a JSON object.")
		}
		for key, value := range body {
			switch key {
			case "reportingMode":
				if value != "client" && value != "server" {
					return mtFail(http.StatusBadRequest, "BadRequestException", "reportingMode must be client or server.")
				}
				mode = value.(string)
			case "adsParams":
				if params, ok := value.(map[string]any); !ok || len(params) > 0 {
					return mtFail(http.StatusBadRequest, "BadRequestException", "adsParams go to the ad decision server, which the simulator never contacts; send an empty object or none.")
				}
			default:
				return mtFail(http.StatusBadRequest, "BadRequestException", "Session initialization member %s is not supported by the simulator.", key)
			}
		}
	}
	var session mtSession
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.mtRequireConfigGeneration(tx, config); err != nil {
			return err
		}
		session, err = q.mtNewSession(tx, config, asset, mode, []string{})
		return err
	})
	if err != nil {
		return err
	}
	hash, escapedName := mtAccountHash(q.e.cfg.Account), url.PathEscape(config.Name)
	out := map[string]any{"manifestUrl": fmt.Sprintf("%s/v1/master/%s/%s/%s?aws.sessionId=%s", mtEndpointBase, hash, escapedName, escaped, session.ID)}
	if mode == "client" {
		out["trackingUrl"] = fmt.Sprintf("%s/v1/tracking/%s/%s/%s", mtEndpointBase, hash, escapedName, session.ID)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return json.NewEncoder(w).Encode(out)
}

// mtTracking serves GET /v1/tracking of a client-side session. No ad is
// ever inserted, so the avails list is always empty.
func (q *request) mtTracking(w http.ResponseWriter, r *http.Request, config row, rest string) error {
	match := mtTrackingPath.FindStringSubmatch(rest)
	if match == nil {
		return mtFail(http.StatusNotFound, "NotFoundException", "No tracking resource is served at this path.")
	}
	if err := mtQuery(r); err != nil {
		return err
	}
	if err := q.commit(func(tx *sql.Tx) error {
		if err := q.mtRequireConfigGeneration(tx, config); err != nil {
			return err
		}
		session, err := q.mtLoadSession(tx, config, match[1])
		if err != nil {
			return err
		}
		if session.Mode != "client" {
			return mtFail(http.StatusNotFound, "NotFoundException", "Session %s uses server-side reporting and has no tracking URL.", session.ID)
		}
		return nil
	}); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	return json.NewEncoder(w).Encode(map[string]any{"avails": []any{}})
}
