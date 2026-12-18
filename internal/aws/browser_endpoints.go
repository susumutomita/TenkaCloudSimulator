package aws

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// BrowserEndpoints contains only resource identities observed in one local
// emulator. Never resolve a request Host or interpret it as an upstream URL.
type BrowserEndpoints struct {
	emulator                 *localEmulator
	apis, domains, discovery map[string]string
	origins                  map[string]string
}

const browserRegion = "us-east-1"
const discoveryHost = "cognito-idp." + browserRegion + ".amazonaws.com"

var apiIDPattern = regexp.MustCompile("^[a-z0-9]{6,32}$")
var poolIDPattern = regexp.MustCompile("^us-east-1_[A-Za-z0-9]{1,64}$")
var poolDomainPattern = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")
var errInventory = errors.New("incomplete local service inventory")

func (r *ServiceRoutes) BrowserEnabled() bool { return r != nil && r.browser }

func (e *localEmulator) browserAPIs(ctx context.Context, endpoint string, result any) error {
	resp, err := e.invoke(ctx, browserRegion, "apigateway", http.MethodGet, endpoint, "", "", nil)
	if err != nil {
		return errInventory
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil || resp.StatusCode != http.StatusOK || len(data) == 1<<20 || json.Unmarshal(data, result) != nil {
		return errInventory
	}
	return nil
}

func (r *ServiceRoutes) BrowserInventory(ctx context.Context) (*BrowserEndpoints, error) {
	if !r.BrowserEnabled() {
		return nil, errInventory
	}
	e := r.emulator
	viewers, err := e.viewerInventory(ctx)
	if err != nil {
		return nil, errInventory
	}
	b := &BrowserEndpoints{e, map[string]string{}, map[string]string{}, map[string]string{}, viewers}
	var rest struct {
		Item []struct {
			ID                        string
			DisableExecuteApiEndpoint bool
		}
		Position string
	}
	var v2 struct {
		Items []struct {
			ApiID                     string
			ProtocolType              string
			DisableExecuteApiEndpoint bool
		}
		NextToken string
	}
	if e.browserAPIs(ctx, "/restapis", &rest) != nil || rest.Position != "" || rest.Item == nil || len(rest.Item) > 32 ||
		e.browserAPIs(ctx, "/v2/apis", &v2) != nil || v2.NextToken != "" || v2.Items == nil || len(v2.Items)+len(rest.Item) > 32 {
		return nil, errInventory
	}
	// The two inventories share a hostname namespace. Reject collisions
	// even if one entry is disabled or uses a different protocol.
	seen := make(map[string]bool)
	register := func(id string, enabled bool) bool {
		if !apiIDPattern.MatchString(id) || seen[id] {
			return false
		}
		seen[id] = true
		if enabled {
			b.apis[id+".execute-api."+browserRegion+".amazonaws.com"] = id
		}
		return true
	}
	for _, api := range rest.Item {
		if !register(api.ID, !api.DisableExecuteApiEndpoint) {
			return nil, errInventory
		}
	}
	for _, api := range v2.Items {
		if (api.ProtocolType != "HTTP" && api.ProtocolType != "WEBSOCKET") || !register(api.ApiID, api.ProtocolType == "HTTP" && !api.DisableExecuteApiEndpoint) {
			return nil, errInventory
		}
	}
	pools, err := e.poolOperation(ctx, browserRegion, "ListUserPools", map[string]any{"MaxResults": 32})
	if err != nil || pools["NextToken"] != nil {
		return nil, errInventory
	}
	items, ok := pools["UserPools"].([]any)
	if !ok || len(items) > 32 {
		return nil, errInventory
	}
	for _, v := range items {
		item, _ := v.(map[string]any)
		id, _ := item["Id"].(string)
		if !poolIDPattern.MatchString(id) {
			return nil, errInventory
		}
		result, err := e.poolOperation(ctx, browserRegion, "DescribeUserPool", map[string]any{"UserPoolId": id})
		pool, _ := result["UserPool"].(map[string]any)
		if err != nil || pool["Id"] != id {
			return nil, errInventory
		}
		b.discovery["/"+id+"/.well-known/openid-configuration"] = id
		if d, _ := pool["Domain"].(string); d != "" {
			if !poolDomainPattern.MatchString(d) {
				return nil, errInventory
			}
			b.domains[d+".auth."+browserRegion+".amazoncognito.com"] = d
		}
	}
	return b, nil
}

func (b *BrowserEndpoints) Names() []string {
	var result []string
	for k := range b.apis {
		result = append(result, k)
	}
	for k := range b.domains {
		result = append(result, k)
	}
	if len(b.discovery) > 0 {
		result = append(result, discoveryHost)
	}
	return result
}

// Only anonymous reads, preflight and a navigation into the local hosted
// service are available. No management credentials or cookies cross planes.
func (b *BrowserEndpoints) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u := r.URL
	if r.TLS == nil || r.TLS.ServerName != r.Host || u.IsAbs() || u.Host != "" || u.RawPath != "" || !strings.HasPrefix(u.Path, "/") || strings.TrimSuffix(u.Path, "/") != strings.TrimSuffix(path.Clean(u.Path), "/") || strings.ContainsAny(u.Path, "\\%\r\n\x00") || len(r.RequestURI) > 8192 || r.ContentLength != 0 || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Amz-Target") != "" || len(r.Header.Values("Origin")) > 1 {
		w.WriteHeader(400)
		return
	}
	origin := r.Header.Get("Origin")
	if origin != "" && (!strings.HasPrefix(origin, "https://") || b.origins[strings.TrimPrefix(origin, "https://")] == "") {
		w.WriteHeader(403)
		return
	}
	if r.Method != "GET" && r.Method != "OPTIONS" {
		w.WriteHeader(405)
		return
	}
	dest := url.URL{Scheme: "https", Host: b.emulator.host, Path: u.Path, RawQuery: u.RawQuery}
	switch {
	case b.apis[r.Host] != "":
		dest.Path = "/_aws/execute-api/" + b.apis[r.Host] + u.Path
	case r.Host == discoveryHost && b.discovery[u.Path] != "" && u.RawQuery == "" && r.Method == "GET":
	case b.domains[r.Host] != "" && u.Path == "/oauth2/authorize" && r.Method == "GET":
		redirect, err := url.Parse(u.Query().Get("redirect_uri"))
		if err != nil || redirect.Scheme != "https" || redirect.User != nil || b.origins[redirect.Host] == "" || len(u.Query()["redirect_uri"]) != 1 {
			w.WriteHeader(400)
			return
		}
		dest.Path = "/" + b.domains[r.Host] + u.Path
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", dest.String())
		w.WriteHeader(307)
		return
	default:
		w.WriteHeader(404)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, dest.String(), nil)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	for _, k := range []string{"Origin", "Access-Control-Request-Headers", "Access-Control-Request-Method", "Accept"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := b.emulator.transport.RoundTrip(req)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, routeObjectLimit+1))
	if err != nil || len(data) > routeObjectLimit || resp.StatusCode >= 300 && resp.StatusCode < 400 {
		w.WriteHeader(502)
		return
	}
	for _, k := range []string{"Content-Type", "Content-Encoding", "Cache-Control", "Access-Control-Allow-Origin", "Access-Control-Allow-Headers", "Access-Control-Allow-Methods", "Vary"} {
		for _, v := range resp.Header.Values(k) {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

// BrowserBackendLeaf obtains the ephemeral leaf from the same pinned numeric
// backend used by the SDK. The private key never leaves the emulator.
func (r *ServiceRoutes) BrowserBackendLeaf(ctx context.Context) ([]byte, error) {
	if !r.BrowserEnabled() {
		return nil, errInventory
	}
	d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 3 * time.Second}, Config: r.emulator.transport.TLSClientConfig.Clone()}
	c, err := d.DialContext(ctx, "tcp4", r.emulator.host)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.(*tls.Conn).ConnectionState().PeerCertificates[0].Raw, nil
}
