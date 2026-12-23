package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// gaRoutePath asks which endpoint a listener would select for one new
// connection. It is a control of this simulator: AWS has no such operation.
// GET /_globalaccelerator/route?listener={ListenerArn}&client={IPv4}:{port}&port={listener port}&nearest={Region},{Region}
// The request names the client's nearest Regions because AWS takes them from
// the edge location the client reaches, and the simulator has no network.
const gaRoutePath = "/_globalaccelerator/route"

const gaRouteNotice = "Computed by a rule of this simulator from stored configuration: no address exists, no connection was opened and no traffic was moved. AWS does not publish its hash, so a real accelerator can select another endpoint for the same client. An endpoint in HealthState INITIAL was never checked and counts as available here."

// gaRoute is the answer of one selection.
type gaRoute struct {
	ListenerARN  string `json:"listenerArn"`
	Client       string `json:"client"`
	ListenerPort int    `json:"listenerPort"`
	// Selection is WEIGHT, FAILOVER, FAIL_OPEN or NONE.
	Selection    string   `json:"selection"`
	GroupARN     string   `json:"endpointGroupArn,omitempty"`
	Region       string   `json:"endpointGroupRegion,omitempty"`
	EndpointID   string   `json:"endpointId,omitempty"`
	EndpointPort int      `json:"endpointPort,omitempty"`
	HealthState  string   `json:"healthState,omitempty"`
	Steps        []string `json:"steps"`
	TrafficMoved bool     `json:"trafficMoved"` // never set: nothing here moves traffic
	Notice       string   `json:"notice"`
}

// gaRouteBinding is the Global Accelerator binding when r asks for a route,
// and nil otherwise. The service speaks JSON 1.1 and owns requests by
// X-Amz-Target alone, so this one path is claimed here.
func (e *Engine) gaRouteBinding(r *http.Request) *binding {
	if r.URL.Path != gaRoutePath || restService(r) != gaModel || r.Header.Get("X-Amz-Target") != "" {
		return nil
	}
	return e.byTarget["GlobalAccelerator_V20180706"]
}

// serveGlobalAcceleratorRoute answers gaRoutePath behind the local token
// perimeter. Nothing is written.
func (e *Engine) serveGlobalAcceleratorRoute(w http.ResponseWriter, r *http.Request) bool {
	b := e.gaRouteBinding(r)
	if b == nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, b.model, "InvalidArgumentException", http.StatusMethodNotAllowed, "Use GET.")
		return true
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	// The selection reads what DescribeListener and ListEndpointGroups
	// disclose, so it needs both permissions and refuses as they do.
	q := &request{e: e, b: b, op: b.ops["DescribeListener"], principal: principal, ctx: r.Context(), header: r.Header, w: w}
	var route gaRoute
	var err error
	if q.region, err = e.region(r, b); err == nil {
		route, err = q.gaRoute(r.URL.RawQuery)
	}
	if err != nil {
		e.fail(w, b, q.op, err)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(route)
	return true
}

func (q *request) gaRoute(raw string) (gaRoute, error) {
	var route gaRoute
	query, err := url.ParseQuery(raw)
	valid := err == nil && len(query) == 4
	for _, name := range []string{"listener", "client", "port", "nearest"} {
		valid = valid && len(query[name]) == 1
	}
	if !valid {
		return route, gaInvalid("Send listener, client, port and nearest, each exactly once.")
	}
	client, err := netip.ParseAddrPort(query.Get("client"))
	if err != nil || !client.Addr().Is4() || client.Port() == 0 {
		return route, gaInvalid("client must be the IPv4 address and source port of the connection, such as 203.0.113.10:50000.")
	}
	port, err := strconv.ParseUint(query.Get("port"), 10, 16)
	if err != nil {
		return route, gaInvalid("port must be a listener port.")
	}
	nearest := strings.Split(query.Get("nearest"), ",")
	for i, region := range nearest {
		if !slices.Contains(q.e.cfg.Regions, region) || slices.Contains(nearest[:i], region) {
			return route, gaInvalid("nearest must list different Regions of this simulator (%s), the one nearest to the client first.", strings.Join(q.e.cfg.Regions, ", "))
		}
	}
	q.input = map[string]any{"ListenerArn": query.Get("listener")}
	arn, err := q.gaListenerTarget()
	if err != nil {
		return route, err
	}
	if err := q.authorizeAction(gaModel+":ListEndpointGroups", arn); err != nil {
		return route, err
	}
	err = q.gaRead(func(tx *sql.Tx) error {
		l, err := gaReadListener(tx, arn)
		if err != nil {
			return err
		}
		if !gaCovers(l.Ranges, int(port)) {
			return gaInvalid("Port %d is not in a port range of the listener.", port)
		}
		groups, err := gaGroupsOf(tx, "listener_arn", arn)
		if err != nil {
			return err
		}
		health := map[string]string{}
		for _, g := range groups {
			if !slices.Contains(nearest, g.Region) {
				return gaInvalid("nearest must also place %s, the Region of an endpoint group of the listener.", g.Region)
			}
			for _, e := range g.Endpoints {
				if health[e.EndpointID], err = q.gaHealth(tx, e.EndpointID); err != nil {
					return err
				}
			}
		}
		slices.SortFunc(groups, func(a, b gaGroup) int {
			return slices.Index(nearest, a.Region) - slices.Index(nearest, b.Region)
		})
		route = gaSelect(l, groups, health, client, int(port))
		return nil
	})
	return route, err
}

// gaSelect applies the documented rules to the groups of a listener, ordered
// nearest to the client first, for one new connection:
//   - Each group keeps the share of its traffic dial of the connections that
//     reach it and the next nearest group gets the rest. The farthest group
//     with a dial above 0 takes what every dial turned away.
//   - Inside a group the endpoints share the connections by weight. Weight 0
//     and an endpoint observed UNHEALTHY take none.
//   - A group left without such an endpoint fails over to the nearest of up to
//     three other groups that has one, whatever their dials.
//   - If none has one, any endpoint of the nearest group is taken (fail open).
//
// Where a rule needs chance, SHA-256 over the documented flow properties
// replaces the hash AWS does not publish, so equal questions get equal answers.
func gaSelect(l gaListener, nearestFirst []gaGroup, health map[string]string, client netip.AddrPort, port int) gaRoute {
	route := gaRoute{ListenerARN: l.ARN, Client: client.String(), ListenerPort: port, Selection: "NONE", Steps: []string{}, Notice: gaRouteNotice}
	// The accelerator stands for the destination address it does not have.
	flow := fmt.Sprint(client, " ", l.AcceleratorARN, " ", port, " ", l.Protocol)
	if l.Affinity == "SOURCE_IP" {
		flow = fmt.Sprint(client.Addr(), " ", l.AcceleratorARN)
	}
	draw := func(purpose string, n int) int {
		sum := sha256.Sum256([]byte(flow + " " + purpose))
		return int(binary.BigEndian.Uint64(sum[:8]) % uint64(n))
	}
	step := func(format string, args ...any) {
		route.Steps = append(route.Steps, fmt.Sprintf(format, args...))
	}
	choose := func(selection string, g gaGroup, e gaEndpoint) gaRoute {
		route.Selection, route.GroupARN, route.Region = selection, g.ARN, g.Region
		route.EndpointID, route.EndpointPort, route.HealthState = e.EndpointID, port, health[e.EndpointID]
		for _, o := range g.Overrides {
			if o.ListenerPort == port {
				route.EndpointPort = o.EndpointPort
			}
		}
		return route
	}

	original, reason := -1, "is the farthest with a traffic dial above 0 and takes what every dial turned away"
	for i, g := range nearestFirst {
		if g.Dial > 0 {
			original = i
			if draw("dial "+g.Region, 1_000_000) < int(g.Dial*10_000) {
				reason = fmt.Sprintf("takes the connection within its traffic dial of %g percent", g.Dial)
				break
			}
		}
		step("%s: the traffic dial of %g percent turned the connection away.", g.Region, g.Dial)
	}
	if original < 0 {
		step("No endpoint group has a traffic dial above 0.")
		return route
	}
	step("%s: the endpoint group %s.", nearestFirst[original].Region, reason)

	others := slices.Delete(slices.Clone(nearestFirst), original, original+1)
	tries := append([]gaGroup{nearestFirst[original]}, others[:min(3, len(others))]...)
	for i, g := range tries {
		total := 0
		usable := slices.DeleteFunc(slices.Clone(g.Endpoints), func(e gaEndpoint) bool { return health[e.EndpointID] == gaUnhealthy })
		for _, e := range usable {
			total += e.Weight
		}
		if total == 0 {
			step("%s: no endpoint has a weight above 0 without being UNHEALTHY.", g.Region)
			continue
		}
		selection := "WEIGHT"
		if i > 0 {
			selection = "FAILOVER"
			step("%s: the nearest endpoint group with an available endpoint takes over, whatever its traffic dial.", g.Region)
		}
		at, ticket := 0, draw("weight "+g.Region, total)
		for ticket >= usable[at].Weight {
			ticket -= usable[at].Weight
			at++
		}
		step("%s: %s is selected with weight %d of %d.", g.Region, usable[at].EndpointID, usable[at].Weight, total)
		return choose(selection, g, usable[at])
	}
	nearest := nearestFirst[0]
	if len(nearest.Endpoints) == 0 {
		step("%s: the nearest endpoint group has no endpoint to fail open to.", nearest.Region)
		return route
	}
	step("%s: the nearest endpoint group fails open to any of its endpoints.", nearest.Region)
	return choose("FAIL_OPEN", nearest, nearest.Endpoints[draw("open "+nearest.Region, len(nearest.Endpoints))])
}
