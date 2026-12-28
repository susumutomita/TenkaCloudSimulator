package aws

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/browserroute"
)

// BrowserEndpoints contains only resource identities observed in one local
// emulator. Never resolve a request Host or interpret it as an upstream URL.
type BrowserEndpoints struct {
	pools                    map[string]string
	receipts                 *browserroute.Receipts
	emulator                 *localEmulator
	apis, domains, discovery map[string]string
	origins                  map[string]string
	signIn                   string
	sites                    map[string]string // the distributions by their names
}

const browserRegion = "us-east-1"
const discoveryHost = "cognito-idp." + browserRegion + ".amazonaws.com"

// The zones of the names of APIs and of the sign-in domains of user pools.
const (
	apiZone    = ".execute-api." + browserRegion + ".amazonaws.com"
	signInZone = ".auth." + browserRegion + ".amazoncognito.com"
)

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
	viewers, err := e.viewerInventory(ctx, r.naming())
	if err != nil {
		return nil, errInventory
	}
	b := &BrowserEndpoints{emulator: e, apis: map[string]string{}, domains: map[string]string{}, discovery: map[string]string{}, origins: viewers, pools: map[string]string{}, receipts: &r.browserReceipts, signIn: r.signInOrigin}
	if r.namesDistributions() {
		b.sites = maps.Clone(viewers)
		maps.DeleteFunc(b.sites, func(name, _ string) bool { return !named(name) })
	}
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
			b.apis[id+apiZone] = id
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
	// The inventory does not wait while a sign-in has reserved the pools. It
	// reads only their names and domains, which a sign-in never changes, and one
	// pool without its MFA requirement must not close every API.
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
			host := d + signInZone
			if b.domains[host] != "" {
				return nil, errInventory
			}
			b.domains[host] = d
			b.pools[host] = id
		}
	}
	return b, nil
}

// Pages returns the addresses of the distributions, in a fixed order.
func (b *BrowserEndpoints) Pages() (pages []string) {
	for name := range b.origins {
		pages = append(pages, "https://"+name+"/")
	}
	slices.Sort(pages)
	return pages
}

func (b *BrowserEndpoints) Names() []string {
	var result []string
	for k := range b.apis {
		result = append(result, k)
	}
	for k := range b.domains {
		result = append(result, k)
	}
	for k := range b.sites {
		result = append(result, k)
	}
	if len(b.discovery) > 0 {
		result = append(result, discoveryHost)
	}
	return result
}

func (b *BrowserEndpoints) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if id := b.sites[r.Host]; id != "" && r.TLS != nil && r.TLS.ServerName == r.Host {
		b.emulator.site(r.Host, id).ServeHTTP(w, r)
		return
	}
	h := browserroute.Handler{
		Pools: b.pools, Receipts: b.receipts,
		Host: b.emulator.host, Transport: b.emulator.transport, ResponseLimit: routeObjectLimit,
		DiscoveryHost: discoveryHost, APIs: b.apis, Domains: b.domains, Discovery: b.discovery, Origins: b.origins, SignIn: b.signIn,
		Admit: b.emulator.pools.read,
	}
	h.ServeHTTP(w, r)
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
