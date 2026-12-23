package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// AWS Global Accelerator listeners and endpoint groups of standard
// accelerators keep their own state in two SQLite tables. Accelerators stay
// generic catalog rows (kind "accelerator") as earlier releases stored them.
// Nothing here allocates an address, probes an endpoint or routes traffic:
// the tables hold the configuration the official API describes, and
// globalaccelerator_route.go answers which endpoint it would select.
const (
	gaModel = "globalaccelerator"
	// The only Region of the Global Accelerator API endpoint.
	gaRegion = "us-west-2"

	// Documented quotas of "Quotas for AWS Global Accelerator" in the developer
	// guide and the Global Accelerator endpoints and quotas page.
	// The quota of 42 endpoint groups per accelerator is not checked: one
	// endpoint group per listener and Region over the simulator's Regions
	// stays below it.
	gaListenersPerAccelerator = 10
	gaEndpointsPerGroup       = 10

	// Documented defaults of the API reference and the developer guide.
	gaDefaultPage      = 10
	gaDefaultWeight    = 128
	gaDefaultDial      = 100.0
	gaDefaultInterval  = 30
	gaDefaultThreshold = 3
	gaDefaultProtocol  = "TCP"
	gaDefaultAffinity  = "NONE"
	// HealthState values. INITIAL is an endpoint nothing here has checked.
	gaInitial   = "INITIAL"
	gaHealthy   = "HEALTHY"
	gaUnhealthy = "UNHEALTHY"
)

const gaSchema = `
CREATE TABLE IF NOT EXISTS aws_ga_listeners(
 arn TEXT PRIMARY KEY, accelerator_arn TEXT NOT NULL,
 protocol TEXT NOT NULL CHECK(protocol IN ('TCP','UDP')),
 client_affinity TEXT NOT NULL CHECK(client_affinity IN ('NONE','SOURCE_IP')),
 port_ranges TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE);
CREATE INDEX IF NOT EXISTS aws_ga_listeners_accelerator ON aws_ga_listeners(accelerator_arn);
CREATE TABLE IF NOT EXISTS aws_ga_endpoint_groups(
 arn TEXT PRIMARY KEY, listener_arn TEXT NOT NULL REFERENCES aws_ga_listeners(arn),
 accelerator_arn TEXT NOT NULL, region TEXT NOT NULL,
 traffic_dial REAL NOT NULL CHECK(traffic_dial BETWEEN 0 AND 100),
 health_port INTEGER CHECK(health_port IS NULL OR health_port BETWEEN 1 AND 65535),
 health_protocol TEXT NOT NULL CHECK(health_protocol IN ('TCP','HTTP','HTTPS')),
 health_path TEXT, interval_seconds INTEGER NOT NULL CHECK(interval_seconds IN (10,30)),
 threshold INTEGER NOT NULL CHECK(threshold BETWEEN 1 AND 10),
 port_overrides TEXT NOT NULL, endpoints TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 UNIQUE(listener_arn, region));
CREATE INDEX IF NOT EXISTS aws_ga_groups_accelerator ON aws_ga_endpoint_groups(accelerator_arn);`

var (
	gaAcceleratorARN = regexp.MustCompile(`^arn:aws:globalaccelerator::[0-9]{12}:accelerator/[A-Za-z0-9-]{1,64}$`)
	gaListenerARN    = regexp.MustCompile(`^(arn:aws:globalaccelerator::[0-9]{12}:accelerator/[A-Za-z0-9-]{1,64})/listener/[A-Za-z0-9]{1,64}$`)
	gaGroupARN       = regexp.MustCompile(`^(arn:aws:globalaccelerator::[0-9]{12}:accelerator/[A-Za-z0-9-]{1,64})/listener/[A-Za-z0-9]{1,64}/endpoint-group/[A-Za-z0-9]{1,64}$`)

	// Endpoint identifiers of standard accelerators: an Application or Network
	// Load Balancer ARN, an Elastic IP address allocation ID or an EC2 instance ID.
	gaLoadBalancerARN = regexp.MustCompile(`^arn:aws:elasticloadbalancing:([a-z0-9-]+):([0-9]{12}):loadbalancer/(app|net)/[A-Za-z0-9-]{1,32}/[0-9a-f]{16}$`)
	gaAllocationID    = regexp.MustCompile(`^eipalloc-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)
	gaInstanceID      = regexp.MustCompile(`^i-(?:[0-9a-f]{8}|[0-9a-f]{17})$`)
)

type gaPortRange struct {
	FromPort int `json:"FromPort"`
	ToPort   int `json:"ToPort"`
}

type gaPortOverride struct {
	ListenerPort int `json:"ListenerPort"`
	EndpointPort int `json:"EndpointPort"`
}

type gaEndpoint struct {
	EndpointID       string `json:"EndpointId"`
	Weight           int    `json:"Weight"`
	ClientIPPreserve *bool  `json:"ClientIPPreservationEnabled,omitempty"`
}

type gaListener struct {
	ARN, AcceleratorARN, Protocol, Affinity string
	Ranges                                  []gaPortRange
	Seq                                     int64
}

type gaGroup struct {
	ARN, ListenerARN, AcceleratorARN, Region string
	Dial                                     float64
	HealthPort                               sql.NullInt64
	HealthProtocol                           string
	HealthPath                               sql.NullString
	Interval, Threshold                      int64
	Overrides                                []gaPortOverride
	Endpoints                                []gaEndpoint
	Seq                                      int64
}

const gaListenerColumns = "arn,accelerator_arn,protocol,client_affinity,port_ranges,seq"
const gaGroupColumns = "arn,listener_arn,accelerator_arn,region,traffic_dial,health_port,health_protocol,health_path,interval_seconds,threshold,port_overrides,endpoints,seq"

func gaListenerFields(l *gaListener, ranges *string) []any {
	return []any{&l.ARN, &l.AcceleratorARN, &l.Protocol, &l.Affinity, ranges, &l.Seq}
}

func gaListenerFinish(l *gaListener, ranges string) error {
	if err := gaDecode(ranges, &l.Ranges); err != nil || len(l.Ranges) == 0 {
		return errors.New("global accelerator listener port ranges are corrupt; preserved for explicit repair")
	}
	return nil
}

func gaScanListener(s scanner) (gaListener, error) {
	var l gaListener
	var ranges string
	if err := s.Scan(gaListenerFields(&l, &ranges)...); err != nil {
		return l, err
	}
	return l, gaListenerFinish(&l, ranges)
}

func gaGroupFields(g *gaGroup, overrides, endpoints *string) []any {
	return []any{&g.ARN, &g.ListenerARN, &g.AcceleratorARN, &g.Region, &g.Dial, &g.HealthPort, &g.HealthProtocol,
		&g.HealthPath, &g.Interval, &g.Threshold, overrides, endpoints, &g.Seq}
}

func gaGroupFinish(g *gaGroup, overrides, endpoints string) error {
	if gaDecode(overrides, &g.Overrides) != nil || gaDecode(endpoints, &g.Endpoints) != nil {
		return errors.New("global accelerator endpoint group is corrupt; preserved for explicit repair")
	}
	return nil
}

func gaScanGroup(s scanner) (gaGroup, error) {
	var g gaGroup
	var overrides, endpoints string
	if err := s.Scan(gaGroupFields(&g, &overrides, &endpoints)...); err != nil {
		return g, err
	}
	return g, gaGroupFinish(&g, overrides, endpoints)
}

// gaPrefixed qualifies a column list with a table alias.
func gaPrefixed(alias, columns string) string {
	return alias + "." + strings.ReplaceAll(columns, ",", ","+alias+".")
}

// gaDecode reads one stored JSON array and refuses trailing data.
func gaDecode(text string, into any) error {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return err
	}
	// The value is complete only when nothing but white space follows it.
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

func gaEncode(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

func gaListenerByARN(db querier, arn string) (gaListener, error) {
	return gaScanListener(db.QueryRow("SELECT "+gaListenerColumns+" FROM aws_ga_listeners WHERE arn=?", arn))
}

func gaGroupByARN(db querier, arn string) (gaGroup, error) {
	return gaScanGroup(db.QueryRow("SELECT "+gaGroupColumns+" FROM aws_ga_endpoint_groups WHERE arn=?", arn))
}

func gaListenersOf(db querier, accelerator string) ([]gaListener, error) {
	rows, err := db.Query("SELECT "+gaListenerColumns+" FROM aws_ga_listeners WHERE accelerator_arn=? ORDER BY seq", accelerator)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []gaListener
	for rows.Next() {
		l, err := gaScanListener(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func gaGroupsOf(db querier, column, value string) ([]gaGroup, error) {
	return gaScanGroups(db.Query("SELECT "+gaGroupColumns+" FROM aws_ga_endpoint_groups WHERE "+column+"=? ORDER BY seq", value))
}

// gaScanGroups reads every group of a query result.
func gaScanGroups(rows *sql.Rows, err error) ([]gaGroup, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []gaGroup
	for rows.Next() {
		g, err := gaScanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// gaAccelerator reads a live standard accelerator inside the caller's view.
// A custom routing accelerator has its own listener operations, so it is
// not found here.
func gaAccelerator(db querier, arn string) error {
	r, err := findARN(db, gaModel, arn)
	if err == nil && r.Kind != "accelerator" {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		return gaNotFound("AcceleratorNotFoundException", "accelerator", arn)
	}
	return err
}

func gaNotFound(code, kind, arn string) error {
	return &fault{kind: "notfound", code: code, message: fmt.Sprintf("The %s %s does not exist.", kind, arn)}
}

func gaExpect(member, arn string, pattern *regexp.Regexp, kind string) error {
	if !pattern.MatchString(arn) {
		return &fault{kind: "validation", code: "InvalidArgumentException", message: fmt.Sprintf("%s must be the ARN of a Global Accelerator %s.", member, kind)}
	}
	return nil
}

func gaInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidArgumentException", message: fmt.Sprintf(format, args...)}
}

func gaPortError(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidPortRangeException", message: fmt.Sprintf(format, args...)}
}

func gaLimit(format string, args ...any) error {
	return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf(format, args...)}
}

// globalAcceleratorOperation serves the listener and endpoint group operations
// of standard accelerators.
func (q *request) globalAcceleratorOperation() (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "CreateListener":
		out, err = q.gaCreateListener()
	case "DescribeListener":
		out, err = q.gaDescribeListener()
	case "ListListeners":
		out, err = q.gaListListeners()
	case "UpdateListener":
		out, err = q.gaUpdateListener()
	case "DeleteListener":
		out, err = q.gaDeleteListener()
	case "CreateEndpointGroup":
		out, err = q.gaCreateGroup()
	case "DescribeEndpointGroup":
		out, err = q.gaDescribeGroup()
	case "ListEndpointGroups":
		out, err = q.gaListGroups()
	case "UpdateEndpointGroup":
		out, err = q.gaUpdateGroup()
	case "DeleteEndpointGroup":
		out, err = q.gaDeleteGroup()
	case "AddEndpoints":
		out, err = q.gaAddEndpoints()
	default: // RemoveEndpoints, the last operation bound to this handler
		out, err = q.gaRemoveEndpoints()
	}
	if err != nil || q.official.Output == "" {
		return out, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode Global Accelerator output")
	}
	return raw.(map[string]any), nil
}

// ----- input parsing -----

func gaInt(value any) (int, bool) {
	n, ok := Number(value)
	if !ok || n != float64(int(n)) {
		return 0, false
	}
	return int(n), true
}

// gaRanges parses PortRanges: each range needs both ports, FromPort at most
// ToPort, and no two ranges of the list may share a port.
func gaRanges(value any) ([]gaPortRange, error) {
	items, _ := value.([]any)
	ranges := make([]gaPortRange, 0, len(items))
	for _, item := range items {
		m, _ := item.(map[string]any)
		from, okFrom := gaInt(m["FromPort"])
		to, okTo := gaInt(m["ToPort"])
		if !okFrom || !okTo {
			return nil, gaPortError("Each port range needs FromPort and ToPort.")
		}
		if from > to {
			return nil, gaPortError("FromPort %d is greater than ToPort %d.", from, to)
		}
		candidate := gaPortRange{from, to}
		for _, other := range ranges {
			if gaOverlap(candidate, other) {
				return nil, gaPortError("The port ranges %d-%d and %d-%d overlap.", from, to, other.FromPort, other.ToPort)
			}
		}
		ranges = append(ranges, candidate)
	}
	return ranges, nil
}

func gaOverlap(a, b gaPortRange) bool { return a.FromPort <= b.ToPort && b.FromPort <= a.ToPort }

func gaCovers(ranges []gaPortRange, port int) bool {
	for _, r := range ranges {
		if r.FromPort <= port && port <= r.ToPort {
			return true
		}
	}
	return false
}

func gaOverrides(value any) ([]gaPortOverride, error) {
	items, _ := value.([]any)
	out := make([]gaPortOverride, 0, len(items))
	for _, item := range items {
		m, _ := item.(map[string]any)
		listener, okL := gaInt(m["ListenerPort"])
		endpoint, okE := gaInt(m["EndpointPort"])
		if !okL || !okE {
			return nil, gaInvalid("Each port override needs ListenerPort and EndpointPort.")
		}
		for _, other := range out {
			if other.ListenerPort == listener {
				return nil, gaInvalid("Listener port %d has more than one port override.", listener)
			}
		}
		out = append(out, gaPortOverride{listener, endpoint})
	}
	return out, nil
}

// gaEndpointKind classifies a standard accelerator endpoint identifier for the
// endpoint group's Region, or refuses it.
func (q *request) gaEndpointKind(id, region string) (string, error) {
	if m := gaLoadBalancerARN.FindStringSubmatch(id); m != nil {
		if m[1] != region {
			return "", gaInvalid("The load balancer %s is not in the endpoint group Region %s.", id, region)
		}
		if m[2] != q.e.cfg.Account {
			return "", gaInvalid("The load balancer %s belongs to another account; cross-account endpoints are not supported.", id)
		}
		return m[3], nil
	}
	if gaAllocationID.MatchString(id) {
		return "eip", nil
	}
	if gaInstanceID.MatchString(id) {
		return "instance", nil
	}
	return "", gaInvalid("EndpointId %q must be an Application or Network Load Balancer ARN, an Elastic IP address allocation ID or an EC2 instance ID.", id)
}

// gaEndpoints parses EndpointConfigurations. Weight defaults to 128 and
// client IP address preservation to true for Application Load Balancers.
func (q *request) gaEndpoints(value any, region string) ([]gaEndpoint, error) {
	items, _ := value.([]any)
	out := make([]gaEndpoint, 0, len(items))
	for _, item := range items {
		m, _ := item.(map[string]any)
		if _, ok := m["AttachmentArn"]; ok {
			return nil, gaInvalid("Cross-account endpoints (AttachmentArn) are not supported.")
		}
		id, _ := m["EndpointId"].(string)
		if id == "" {
			return nil, gaInvalid("Each endpoint configuration needs an EndpointId.")
		}
		kind, err := q.gaEndpointKind(id, region)
		if err != nil {
			return nil, err
		}
		for _, other := range out {
			if other.EndpointID == id {
				return nil, gaInvalid("The endpoint %s is listed more than once.", id)
			}
		}
		endpoint := gaEndpoint{EndpointID: id, Weight: gaDefaultWeight}
		if w, ok := m["Weight"]; ok {
			endpoint.Weight, _ = gaInt(w)
		}
		if preserve, ok := m["ClientIPPreservationEnabled"].(bool); ok {
			endpoint.ClientIPPreserve = &preserve
		} else if kind == "app" {
			preserve := true
			endpoint.ClientIPPreserve = &preserve
		}
		out = append(out, endpoint)
	}
	return out, nil
}

// ----- idempotency -----

// gaReplay returns the resource an IdempotencyToken already created, or
// refuses the token reused with other parameters.
func (q *request) gaReplay(tx *sql.Tx) (string, bool, error) {
	token, _ := q.input["IdempotencyToken"].(string)
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		gaModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if previous != fingerprint(q.input, "IdempotencyToken") {
		return "", false, gaInvalid("The IdempotencyToken was already used with different parameters.")
	}
	return arn, true, nil
}

func (q *request) gaRemember(tx *sql.Tx, arn string) error {
	token, _ := q.input["IdempotencyToken"].(string)
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return gaLimit("The simulator idempotency token budget is exhausted.")
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		gaModel, q.region, q.op.Name, token, fingerprint(q.input, "IdempotencyToken"), arn, q.now().Unix()))
}

// ----- paging -----

func (q *request) gaPaging(scope string) (int, int64, error) {
	limit := gaDefaultPage
	if v, ok := q.input["MaxResults"]; ok {
		limit, _ = gaInt(v)
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, &fault{kind: "token", code: "InvalidNextTokenException", message: "The NextToken is not valid for this request."}
		}
	}
	return limit, after, nil
}

// ----- listeners -----

func gaListenerDocument(l gaListener) map[string]any {
	ranges := make([]any, len(l.Ranges))
	for i, r := range l.Ranges {
		ranges[i] = map[string]any{"FromPort": r.FromPort, "ToPort": r.ToPort}
	}
	return map[string]any{"ListenerArn": l.ARN, "PortRanges": ranges, "Protocol": l.Protocol, "ClientAffinity": l.Affinity}
}

// gaCheckRanges refuses port ranges that share a port with another listener
// of the accelerator, or that cover an endpoint port of a port override:
// endpoint ports cannot overlap listener port ranges.
func gaCheckRanges(tx querier, accelerator, self string, ranges []gaPortRange) error {
	listeners, err := gaListenersOf(tx, accelerator)
	if err != nil {
		return err
	}
	for _, l := range listeners {
		if l.ARN == self {
			continue
		}
		for _, mine := range ranges {
			for _, theirs := range l.Ranges {
				if gaOverlap(mine, theirs) {
					return gaPortError("The port range %d-%d overlaps the listener %s; ports must be unique for this accelerator.", mine.FromPort, mine.ToPort, l.ARN)
				}
			}
		}
	}
	groups, err := gaGroupsOf(tx, "accelerator_arn", accelerator)
	if err != nil {
		return err
	}
	for _, g := range groups {
		for _, o := range g.Overrides {
			if gaCovers(ranges, o.EndpointPort) {
				return gaPortError("The port ranges cover endpoint port %d of a port override in %s; endpoint ports cannot overlap listener port ranges.", o.EndpointPort, g.ARN)
			}
			// A listener keeps every port its own port overrides name.
			if g.ListenerARN == self && !gaCovers(ranges, o.ListenerPort) {
				return gaPortError("The port ranges drop listener port %d, which a port override in %s names; change the override first.", o.ListenerPort, g.ARN)
			}
		}
	}
	return nil
}

func (q *request) gaCreateListener() (map[string]any, error) {
	accelerator, _ := q.input["AcceleratorArn"].(string)
	if err := gaExpect("AcceleratorArn", accelerator, gaAcceleratorARN, "accelerator"); err != nil {
		return nil, err
	}
	ranges, err := gaRanges(q.input["PortRanges"])
	if err != nil {
		return nil, err
	}
	listener := gaListener{AcceleratorARN: accelerator, Protocol: dataText(q.input["Protocol"]), Affinity: gaDefaultAffinity, Ranges: ranges}
	if affinity, ok := q.input["ClientAffinity"].(string); ok {
		listener.Affinity = affinity
	}
	if err := q.authorize(accelerator); err != nil {
		return nil, err
	}
	id, err := newID("hex:8", "")
	if err != nil {
		return nil, err
	}
	listener.ARN = accelerator + "/listener/" + id
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.gaReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			existing, err := gaListenerByARN(tx, previous)
			if errors.Is(err, sql.ErrNoRows) {
				return gaInvalid("The listener created with this IdempotencyToken no longer exists.")
			}
			result = map[string]any{"Listener": gaListenerDocument(existing)}
			return err
		}
		if err := gaAccelerator(tx, accelerator); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_ga_listeners WHERE accelerator_arn=?", accelerator).Scan(&count); err != nil {
			return err
		}
		if count >= gaListenersPerAccelerator {
			return gaLimit("An accelerator has at most %d listeners.", gaListenersPerAccelerator)
		}
		if err := gaCheckRanges(tx, accelerator, "", ranges); err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_ga_listeners("+gaListenerColumns+") VALUES(?,?,?,?,?,?)",
			listener.ARN, accelerator, listener.Protocol, listener.Affinity, gaEncode(ranges), seq)); err != nil {
			return err
		}
		if err := q.gaRemember(tx, listener.ARN); err != nil {
			return err
		}
		result = map[string]any{"Listener": gaListenerDocument(listener)}
		return nil
	})
	return result, err
}

// gaListenerTarget validates and authorizes a listener ARN as supplied.
func (q *request) gaListenerTarget() (string, error) {
	arn, _ := q.input["ListenerArn"].(string)
	if err := gaExpect("ListenerArn", arn, gaListenerARN, "listener"); err != nil {
		return "", err
	}
	return arn, q.authorize(arn)
}

func gaReadListener(db querier, arn string) (gaListener, error) {
	l, err := gaListenerByARN(db, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return l, gaNotFound("ListenerNotFoundException", "listener", arn)
	}
	return l, err
}

func (q *request) gaDescribeListener() (map[string]any, error) {
	arn, err := q.gaListenerTarget()
	if err != nil {
		return nil, err
	}
	l, err := gaReadListener(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	return map[string]any{"Listener": gaListenerDocument(l)}, nil
}

func (q *request) gaListListeners() (map[string]any, error) {
	accelerator, _ := q.input["AcceleratorArn"].(string)
	if err := gaExpect("AcceleratorArn", accelerator, gaAcceleratorARN, "accelerator"); err != nil {
		return nil, err
	}
	if err := q.authorize(accelerator); err != nil {
		return nil, err
	}
	limit, after, err := q.gaPaging(accelerator)
	if err != nil {
		return nil, err
	}
	db := q.e.store.db
	if err := gaAccelerator(db, accelerator); err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT "+gaListenerColumns+" FROM aws_ga_listeners WHERE accelerator_arn=? AND seq>? ORDER BY seq LIMIT ?", accelerator, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	listeners := []any{}
	var last int64
	more := false
	for rows.Next() {
		l, err := gaScanListener(rows)
		if err != nil {
			return nil, err
		}
		if len(listeners) == limit {
			more = true
			break
		}
		listeners = append(listeners, gaListenerDocument(l))
		last = l.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Listeners": listeners}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, accelerator, last)
	}
	return out, nil
}

func (q *request) gaUpdateListener() (map[string]any, error) {
	var ranges []gaPortRange
	_, newRanges := q.input["PortRanges"]
	if newRanges {
		var err error
		if ranges, err = gaRanges(q.input["PortRanges"]); err != nil {
			return nil, err
		}
	}
	arn, err := q.gaListenerTarget()
	if err != nil {
		return nil, err
	}
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		l, err := gaReadListener(tx, arn)
		if err != nil {
			return err
		}
		if newRanges {
			if err := gaCheckRanges(tx, l.AcceleratorARN, l.ARN, ranges); err != nil {
				return err
			}
			l.Ranges = ranges
		}
		if protocol, ok := q.input["Protocol"].(string); ok {
			l.Protocol = protocol
		}
		if affinity, ok := q.input["ClientAffinity"].(string); ok {
			l.Affinity = affinity
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_ga_listeners SET protocol=?, client_affinity=?, port_ranges=? WHERE arn=? AND seq=?",
			l.Protocol, l.Affinity, gaEncode(l.Ranges), l.ARN, l.Seq)); err != nil {
			return err
		}
		result = map[string]any{"Listener": gaListenerDocument(l)}
		return nil
	})
	return result, err
}

func (q *request) gaDeleteListener() (map[string]any, error) {
	arn, err := q.gaListenerTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := gaReadListener(tx, arn); err != nil {
			return err
		}
		var groups int
		if err := tx.QueryRow("SELECT count(*) FROM aws_ga_endpoint_groups WHERE listener_arn=?", arn).Scan(&groups); err != nil {
			return err
		}
		if groups > 0 {
			return &fault{kind: "dependents", code: "AssociatedEndpointGroupFoundException",
				message: "The listener still has endpoint groups; delete them before deleting the listener."}
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_ga_listeners WHERE arn=?", arn))
	})
	return map[string]any{}, err
}

// gaAcceleratorInUse refuses deleting an accelerator that still has listeners.
func gaAcceleratorInUse(_ *request, tx querier, accelerator row) error {
	var listeners int
	if err := tx.QueryRow("SELECT count(*) FROM aws_ga_listeners WHERE accelerator_arn=?", accelerator.ARN).Scan(&listeners); err != nil {
		return err
	}
	if listeners > 0 {
		return &fault{kind: "dependents", code: "AssociatedListenerFoundException",
			message: "The accelerator still has listeners; delete them before deleting the accelerator."}
	}
	return nil
}

// ----- endpoint groups -----

// gaHealth is the HealthState of one endpoint. The only endpoint health this
// simulator observes is that of its own Application Load Balancers, whose
// target groups run health checks; nothing ever checked any other endpoint.
func (q *request) gaHealth(tx *sql.Tx, endpoint string) (string, error) {
	if q.e.cfg.LoadBalancerHealth == nil || !gaLoadBalancerARN.MatchString(endpoint) {
		return gaInitial, nil
	}
	healthy, observed, err := q.e.cfg.LoadBalancerHealth(q.ctx, tx, endpoint)
	switch {
	case err != nil || !observed:
		return gaInitial, err
	case healthy:
		return gaHealthy, nil
	}
	return gaUnhealthy, nil
}

// gaGroupOutput is the output of the operations that return one group.
func (q *request) gaGroupOutput(tx *sql.Tx, g gaGroup, listener gaListener) (map[string]any, error) {
	doc, err := q.gaGroupDocument(tx, g, listener)
	return map[string]any{"EndpointGroup": doc}, err
}

func (q *request) gaGroupDocument(tx *sql.Tx, g gaGroup, listener gaListener) (map[string]any, error) {
	endpoints := make([]any, len(g.Endpoints))
	for i, e := range g.Endpoints {
		health, err := q.gaHealth(tx, e.EndpointID)
		if err != nil {
			return nil, err
		}
		description := map[string]any{"EndpointId": e.EndpointID, "Weight": e.Weight, "HealthState": health}
		if e.ClientIPPreserve != nil {
			description["ClientIPPreservationEnabled"] = *e.ClientIPPreserve
		}
		endpoints[i] = description
	}
	overrides := make([]any, len(g.Overrides))
	for i, o := range g.Overrides {
		overrides[i] = map[string]any{"ListenerPort": o.ListenerPort, "EndpointPort": o.EndpointPort}
	}
	doc := map[string]any{"EndpointGroupArn": g.ARN, "EndpointGroupRegion": g.Region, "EndpointDescriptions": endpoints,
		"TrafficDialPercentage": g.Dial, "HealthCheckProtocol": g.HealthProtocol, "HealthCheckIntervalSeconds": g.Interval,
		"ThresholdCount": g.Threshold, "PortOverrides": overrides}
	// The documented default health check port is the first port of the listener.
	if g.HealthPort.Valid {
		doc["HealthCheckPort"] = g.HealthPort.Int64
	} else {
		doc["HealthCheckPort"] = listener.Ranges[0].FromPort
	}
	if g.HealthPath.Valid {
		doc["HealthCheckPath"] = g.HealthPath.String
	} else if g.HealthProtocol != "TCP" {
		doc["HealthCheckPath"] = "/"
	}
	return doc, nil
}

// gaGroupSettings applies the supplied health check, traffic dial, override
// and endpoint members of a create or update request onto g.
func (q *request) gaGroupSettings(g *gaGroup) error {
	if v, ok := q.input["TrafficDialPercentage"]; ok {
		g.Dial, _ = Number(v)
	}
	if v, ok := q.input["HealthCheckPort"]; ok {
		port, _ := gaInt(v)
		g.HealthPort = sql.NullInt64{Int64: int64(port), Valid: true}
	}
	if v, ok := q.input["HealthCheckProtocol"].(string); ok {
		g.HealthProtocol = v
	}
	if v, ok := q.input["HealthCheckPath"].(string); ok {
		g.HealthPath = sql.NullString{String: v, Valid: true}
	}
	if v, ok := q.input["HealthCheckIntervalSeconds"]; ok {
		interval, _ := gaInt(v)
		if interval != 10 && interval != 30 {
			return gaInvalid("HealthCheckIntervalSeconds must be 10 or 30.")
		}
		g.Interval = int64(interval)
	}
	if v, ok := q.input["ThresholdCount"]; ok {
		threshold, _ := gaInt(v)
		g.Threshold = int64(threshold)
	}
	if v, ok := q.input["PortOverrides"]; ok {
		overrides, err := gaOverrides(v)
		if err != nil {
			return err
		}
		g.Overrides = overrides
	}
	if v, ok := q.input["EndpointConfigurations"]; ok {
		endpoints, err := q.gaEndpoints(v, g.Region)
		if err != nil {
			return err
		}
		g.Endpoints = endpoints
	}
	return nil
}

// gaCheckGroup validates a group against the rest of its accelerator inside
// the write transaction: endpoint and override bounds, and the documented
// port override rules.
func gaCheckGroup(tx querier, g gaGroup) error {
	if len(g.Endpoints) > gaEndpointsPerGroup {
		return gaLimit("An endpoint group has at most %d endpoints.", gaEndpointsPerGroup)
	}
	listeners, err := gaListenersOf(tx, g.AcceleratorARN)
	if err != nil {
		return err
	}
	for _, o := range g.Overrides {
		for _, l := range listeners {
			// An override names a port its own listener receives traffic on.
			if l.ARN == g.ListenerARN && !gaCovers(l.Ranges, o.ListenerPort) {
				return gaInvalid("Listener port %d of a port override is not a port of the listener %s.", o.ListenerPort, l.ARN)
			}
			if gaCovers(l.Ranges, o.EndpointPort) {
				return gaInvalid("Endpoint port %d overlaps a port range of the listener %s; endpoint ports cannot overlap listener port ranges.", o.EndpointPort, l.ARN)
			}
		}
	}
	groups, err := gaGroupsOf(tx, "accelerator_arn", g.AcceleratorARN)
	if err != nil {
		return err
	}
	used := map[int]int{} // endpoint port -> listener port
	// The stored version of the group being replaced is left out.
	groups = slices.DeleteFunc(groups, func(other gaGroup) bool { return other.ARN == g.ARN })
	for _, other := range append(groups, g) {
		for _, o := range other.Overrides {
			if previous, ok := used[o.EndpointPort]; ok && previous != o.ListenerPort {
				return gaInvalid("Endpoint port %d is already the target of listener port %d in this accelerator.", o.EndpointPort, previous)
			}
			used[o.EndpointPort] = o.ListenerPort
		}
	}
	return nil
}

func (q *request) gaCreateGroup() (map[string]any, error) {
	listenerARN, _ := q.input["ListenerArn"].(string)
	if err := gaExpect("ListenerArn", listenerARN, gaListenerARN, "listener"); err != nil {
		return nil, err
	}
	region, _ := q.input["EndpointGroupRegion"].(string)
	if !slices.Contains(q.e.cfg.Regions, region) {
		return nil, gaInvalid("EndpointGroupRegion %q is not a Region this simulator serves (%s).", region, strings.Join(q.e.cfg.Regions, ", "))
	}
	g := gaGroup{ListenerARN: listenerARN, Region: region, Dial: gaDefaultDial, HealthProtocol: gaDefaultProtocol,
		Interval: gaDefaultInterval, Threshold: gaDefaultThreshold, Overrides: []gaPortOverride{}, Endpoints: []gaEndpoint{}}
	if err := q.gaGroupSettings(&g); err != nil {
		return nil, err
	}
	if err := q.authorize(listenerARN); err != nil {
		return nil, err
	}
	id, err := newID("hex:12", "")
	if err != nil {
		return nil, err
	}
	g.ARN = listenerARN + "/endpoint-group/" + id
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.gaReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			existing, err := gaGroupByARN(tx, previous)
			if errors.Is(err, sql.ErrNoRows) {
				return gaInvalid("The endpoint group created with this IdempotencyToken no longer exists.")
			}
			if err != nil {
				return err
			}
			l, err := gaListenerByARN(tx, existing.ListenerARN)
			if err != nil {
				return err
			}
			result, err = q.gaGroupOutput(tx, existing, l)
			return err
		}
		l, err := gaReadListener(tx, listenerARN)
		if err != nil {
			return err
		}
		g.AcceleratorARN = l.AcceleratorARN
		var inListener int
		if err := tx.QueryRow("SELECT count(*) FROM aws_ga_endpoint_groups WHERE listener_arn=? AND region=?", listenerARN, region).Scan(&inListener); err != nil {
			return err
		}
		if inListener > 0 {
			return &fault{kind: "conflict", code: "EndpointGroupAlreadyExistsException",
				message: fmt.Sprintf("The listener already has an endpoint group in %s; a listener has one endpoint group per Region.", region)}
		}
		if err := gaCheckGroup(tx, g); err != nil {
			return err
		}
		if g.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := gaInsertGroup(tx, g); err != nil {
			return err
		}
		if err := q.gaRemember(tx, g.ARN); err != nil {
			return err
		}
		result, err = q.gaGroupOutput(tx, g, l)
		return err
	})
	return result, err
}

func gaInsertGroup(tx *sql.Tx, g gaGroup) error {
	return exactlyOne(tx.Exec("INSERT INTO aws_ga_endpoint_groups("+gaGroupColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)",
		g.ARN, g.ListenerARN, g.AcceleratorARN, g.Region, g.Dial, g.HealthPort, g.HealthProtocol, g.HealthPath,
		g.Interval, g.Threshold, gaEncode(g.Overrides), gaEncode(g.Endpoints), g.Seq))
}

func gaWriteGroup(tx *sql.Tx, g gaGroup) error {
	return exactlyOne(tx.Exec(`UPDATE aws_ga_endpoint_groups SET traffic_dial=?, health_port=?, health_protocol=?, health_path=?,
		interval_seconds=?, threshold=?, port_overrides=?, endpoints=? WHERE arn=? AND seq=?`,
		g.Dial, g.HealthPort, g.HealthProtocol, g.HealthPath, g.Interval, g.Threshold, gaEncode(g.Overrides), gaEncode(g.Endpoints), g.ARN, g.Seq))
}

// gaGroupTarget validates and authorizes an endpoint group ARN as supplied.
func (q *request) gaGroupTarget() (string, error) {
	arn, _ := q.input["EndpointGroupArn"].(string)
	if err := gaExpect("EndpointGroupArn", arn, gaGroupARN, "endpoint group"); err != nil {
		return "", err
	}
	return arn, q.authorize(arn)
}

// gaReadGroup reads a group and its listener for the document.
func gaReadGroup(db querier, arn string) (gaGroup, gaListener, error) {
	// One statement reads the group with its listener, so no delete can fall
	// between the two rows.
	var g gaGroup
	var l gaListener
	var overrides, endpoints, ranges string
	err := db.QueryRow("SELECT "+gaPrefixed("g", gaGroupColumns)+","+gaPrefixed("l", gaListenerColumns)+
		" FROM aws_ga_endpoint_groups g JOIN aws_ga_listeners l ON l.arn=g.listener_arn WHERE g.arn=?", arn).
		Scan(append(gaGroupFields(&g, &overrides, &endpoints), gaListenerFields(&l, &ranges)...)...)
	if errors.Is(err, sql.ErrNoRows) {
		return g, l, gaNotFound("EndpointGroupNotFoundException", "endpoint group", arn)
	}
	if err != nil {
		return g, l, err
	}
	if err := gaGroupFinish(&g, overrides, endpoints); err != nil {
		return g, l, err
	}
	return g, l, gaListenerFinish(&l, ranges)
}

func (q *request) gaDescribeGroup() (map[string]any, error) {
	arn, err := q.gaGroupTarget()
	if err != nil {
		return nil, err
	}
	var out map[string]any
	err = q.gaRead(func(tx *sql.Tx) error {
		g, l, err := gaReadGroup(tx, arn)
		if err != nil {
			return err
		}
		out, err = q.gaGroupOutput(tx, g, l)
		return err
	})
	return out, err
}

// gaRead runs the reads of one answer in one transaction, so a concurrent
// write cannot fall between them.
func (q *request) gaRead(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

func (q *request) gaListGroups() (map[string]any, error) {
	arn, err := q.gaListenerTarget()
	if err != nil {
		return nil, err
	}
	limit, after, err := q.gaPaging(arn)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.gaRead(func(tx *sql.Tx) error {
		l, err := gaReadListener(tx, arn)
		if err != nil {
			return err
		}
		page, err := gaScanGroups(tx.Query("SELECT "+gaGroupColumns+" FROM aws_ga_endpoint_groups WHERE listener_arn=? AND seq>? ORDER BY seq LIMIT ?", arn, after, limit+1))
		if err != nil {
			return err
		}
		if len(page) > limit {
			page = page[:limit]
			out["NextToken"] = pageToken(q.op.Name, q.region, arn, page[limit-1].Seq)
		}
		groups := make([]any, len(page))
		for i, g := range page {
			if groups[i], err = q.gaGroupDocument(tx, g, l); err != nil {
				return err
			}
		}
		out["EndpointGroups"] = groups
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// gaChangeGroup authorizes the group, then applies change to the stored group,
// writes it and describes it inside one transaction.
func (q *request) gaChangeGroup(extraAction string, change func(*gaGroup) error) (map[string]any, error) {
	arn, err := q.gaGroupTarget()
	if err != nil {
		return nil, err
	}
	if extraAction != "" {
		if err := q.authorizeAction(gaModel+":"+extraAction, arn); err != nil {
			return nil, err
		}
	}
	var doc map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		g, l, err := gaReadGroup(tx, arn)
		if err != nil {
			return err
		}
		if err := change(&g); err != nil {
			return err
		}
		if err := gaCheckGroup(tx, g); err != nil {
			return err
		}
		if err := gaWriteGroup(tx, g); err != nil {
			return err
		}
		doc, err = q.gaGroupDocument(tx, g, l)
		return err
	})
	return doc, err
}

func (q *request) gaUpdateGroup() (map[string]any, error) {
	doc, err := q.gaChangeGroup("", q.gaGroupSettings)
	return map[string]any{"EndpointGroup": doc}, err
}

func (q *request) gaDeleteGroup() (map[string]any, error) {
	arn, err := q.gaGroupTarget()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		result, err := tx.Exec("DELETE FROM aws_ga_endpoint_groups WHERE arn=?", arn)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			if err == nil {
				err = gaNotFound("EndpointGroupNotFoundException", "endpoint group", arn)
			}
			return err
		}
		return nil
	})
	return map[string]any{}, err
}

// gaAddEndpoints adds new endpoints; an endpoint already in the group is
// refused. The service authorization reference also lists UpdateEndpointGroup.
func (q *request) gaAddEndpoints() (map[string]any, error) {
	var before int
	doc, err := q.gaChangeGroup("UpdateEndpointGroup", func(g *gaGroup) error {
		endpoints, err := q.gaEndpoints(q.input["EndpointConfigurations"], g.Region)
		if err != nil {
			return err
		}
		for _, e := range endpoints {
			for _, existing := range g.Endpoints {
				if existing.EndpointID == e.EndpointID {
					return gaInvalid("The endpoint %s is already in the endpoint group.", e.EndpointID)
				}
			}
		}
		before = len(g.Endpoints)
		g.Endpoints = append(g.Endpoints, endpoints...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The answer describes the added endpoints only.
	return map[string]any{"EndpointDescriptions": doc["EndpointDescriptions"].([]any)[before:], "EndpointGroupArn": doc["EndpointGroupArn"]}, nil
}

// gaRemoveEndpoints removes endpoints by EndpointId. A supplied
// ClientIPPreservationEnabled must match the endpoint's setting.
func (q *request) gaRemoveEndpoints() (map[string]any, error) {
	_, err := q.gaChangeGroup("UpdateEndpointGroup", func(g *gaGroup) error {
		items, _ := q.input["EndpointIdentifiers"].([]any)
		remove := map[string]bool{}
		for _, item := range items {
			m, _ := item.(map[string]any)
			id, _ := m["EndpointId"].(string)
			if remove[id] {
				return gaInvalid("The endpoint %s is listed more than once.", id)
			}
			index := slices.IndexFunc(g.Endpoints, func(e gaEndpoint) bool { return e.EndpointID == id })
			if index < 0 {
				return gaInvalid("The endpoint %s is not in the endpoint group.", id)
			}
			if preserve, ok := m["ClientIPPreservationEnabled"].(bool); ok {
				current := g.Endpoints[index].ClientIPPreserve
				if current == nil || *current != preserve {
					return gaInvalid("ClientIPPreservationEnabled does not match the endpoint %s.", id)
				}
			}
			remove[id] = true
		}
		g.Endpoints = slices.DeleteFunc(g.Endpoints, func(e gaEndpoint) bool { return remove[e.EndpointID] })
		return nil
	})
	return map[string]any{}, err
}
