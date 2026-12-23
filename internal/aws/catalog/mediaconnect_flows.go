package catalog

// AWS Elemental MediaConnect flows, their sources and their outputs (issue
// #220). A flow is a stored configuration, and the simulator carries no media.
// The stored status is therefore only ever STANDBY or ERROR: StartFlow puts a
// flow in ERROR, DescribeFlow states the reason in Messages, and StopFlow
// returns it to STANDBY. No flow reports ACTIVE, no ingest or egress address
// is assigned and nothing is received or delivered. Flows, sources and outputs
// are rows of the shared catalog table, so TagResource, UntagResource and
// ListTagsForResource address them by ARN like every other MediaConnect row.

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
)

const (
	mcMaxFlows        = 20 // flows per Region: the documented default quota
	mcMaxSources      = 2  // sources per transport stream flow: documented, not adjustable
	mcMaxOutputs      = 50 // outputs per transport stream flow: documented, not adjustable
	mcDefaultPage     = 10 // ListFlows page size when MaxResults is omitted (documented)
	mcMaxPort         = 65535
	mcFlowKind        = "flow"
	mcSourceKind      = "source"
	mcOutputKind      = "output"
	mcStandby         = "STANDBY"
	mcError           = "ERROR"
	mcNoTransport     = "The simulator carries no media, so this flow is not running: no source receives a stream and no output sends one. StopFlow returns the flow to STANDBY."
	mcRouterDisabled  = "DISABLED"
	mcOutputEnabled   = "ENABLED"
	mcOwnedSourceType = "OWNED"
)

// mcProtocols are the transport stream protocols the simulator stores for a
// source or an output. CDI and ST 2110 JPEG XS need VPC interfaces and media
// streams, NDI needs an NDI configuration and a LARGE flow, and the API
// reference says Fujitsu QoS is no longer supported.
var mcProtocols = []string{"zixi-push", "zixi-pull", "rtp", "rtp-fec", "rist", "srt-listener", "srt-caller", "udp"}

var mcMaintenanceHour = regexp.MustCompile(`^([01][0-9]|2[0-3]):00$`)

// Request members the simulator stores, and those it refuses because
// nothing in the simulator would apply them.
var (
	mcSourceMembers = []string{"Description", "IngestPort", "MaxBitrate", "MaxLatency", "MaxSyncBuffer", "MinLatency", "Name", "Protocol",
		"SenderControlPort", "SenderIpAddress", "SourceListenerAddress", "SourceListenerPort", "StreamId", "WhitelistCidr", "RouterIntegrationState"}
	mcSourceRefused = []string{"Decryption", "EntitlementArn", "MediaStreamSourceConfigurations", "VpcInterfaceName", "GatewayBridgeSource",
		"RouterIntegrationTransitDecryption"}
	mcOutputMembers = []string{"CidrAllowList", "Description", "Destination", "MaxLatency", "MinLatency", "Name", "Port", "Protocol", "RemoteId",
		"SenderControlPort", "SenderIpAddress", "SmoothingLatency", "StreamId", "OutputStatus", "RouterIntegrationState"}
	mcOutputRefused = []string{"Encryption", "MediaStreamOutputConfigurations", "VpcInterfaceAttachment", "NdiSpeedHqQuality", "NdiProgramName",
		"RouterIntegrationTransitEncryption"}
	mcFlowMembers       = []string{"AvailabilityZone", "Name", "Outputs", "Source", "Sources", "SourceFailoverConfig", "Maintenance", "FlowSize", "FlowTags"}
	mcFlowRefused       = []string{"Entitlements", "MediaStreams", "VpcInterfaces", "SourceMonitoringConfig", "NdiConfig"}
	mcUpdateFlowMembers = []string{"FlowArn", "SourceFailoverConfig", "Maintenance", "FlowSize"}
	mcUpdateFlowRefused = []string{"SourceMonitoringConfig", "NdiConfig"}
	mcPorts             = []string{"IngestPort", "SenderControlPort", "SourceListenerPort", "Port"}
	mcDurations         = []string{"MaxBitrate", "MaxLatency", "MaxSyncBuffer", "MinLatency", "SmoothingLatency", "RecoveryWindow"}
)

func mcBad(format string, args ...any) error {
	return Failure("BadRequestException", fmt.Sprintf(format, args...))
}

func mcNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "NotFoundException", message: fmt.Sprintf(format, args...)}
}

func mcLimit(format string, args ...any) error {
	return &fault{kind: "limit", message: fmt.Sprintf(format, args...)}
}

func (q *request) mcARN(kind, id, name string) string {
	return "arn:aws:mediaconnect:" + q.region + ":" + q.e.cfg.Account + ":" + kind + ":" + id + ":" + name
}

// mcAuthorize evaluates each action on each resource once; a deny on any
// of them refuses the request before anything is read or written.
func (q *request) mcAuthorize(pairs ...[2]string) error {
	seen := map[[2]string]bool{}
	for _, pair := range pairs {
		if seen[pair] {
			continue
		}
		seen[pair] = true
		if err := q.authorizeAction("mediaconnect:"+pair[0], pair[1]); err != nil {
			return err
		}
	}
	return nil
}

// mcSent reports whether a request member carries a value; an empty list or
// map asks for nothing.
func mcSent(value any) bool {
	switch v := value.(type) {
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// mcMembers refuses every sent member that is not stored, so no request
// member is silently ignored. A test checks that the stored and refused
// lists together cover every member of the official request shapes.
func mcMembers(in map[string]any, what string, allowed []string) error {
	keys := make([]string, 0, len(in))
	for key := range in {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if !mcSent(in[key]) || slices.Contains(allowed, key) {
			continue
		}
		// The engine refuses members outside the official model, so every
		// member that reaches here is one of the refused ones.
		return mcBad("%s %s is not supported by the simulator, which carries no media and has no %s.", what, key, mcRefusalReason(key))
	}
	return nil
}

func mcRefusalReason(key string) string {
	switch {
	case strings.Contains(key, "crypt"):
		return "encryption keys, roles or secrets"
	case strings.Contains(key, "Entitlement"):
		return "entitlements"
	case strings.Contains(key, "MediaStream"):
		return "media streams"
	case strings.Contains(key, "Vpc"):
		return "VPC interfaces"
	case strings.Contains(key, "Ndi"):
		return "NDI configuration"
	case key == "GatewayBridgeSource":
		return "bridges"
	}
	return "source monitoring"
}

// mcTags validates a tag map of a create request: reserved aws: keys, in
// any letter case, are refused.
func mcTags(value any, member string) (map[string]string, error) {
	tags := map[string]string{}
	raw, _ := value.(map[string]any)
	if len(raw) > maxTagsPerResource {
		return nil, mcBad("%s holds at most %d tags.", member, maxTagsPerResource)
	}
	for key, v := range raw {
		if err := mcTagKey(key, member); err != nil {
			return nil, err
		}
		text, _ := v.(string)
		tags[key] = text
	}
	return tags, nil
}

func mcTagKey(key, member string) error {
	if key == "" || strings.HasPrefix(strings.ToLower(key), "aws:") {
		return mcBad("%s keys must be non-empty and must not start with the reserved prefix aws:.", member)
	}
	return nil
}

// mcTagCheck guards TagResource and TagGlobalResource and the tags of
// CreateRouterNetworkInterface.
func mcTagCheck(member string) func(map[string]any) error {
	return func(input map[string]any) error {
		raw, _ := input[member].(map[string]any)
		for key := range raw {
			if err := mcTagKey(key, member); err != nil {
				return err
			}
		}
		return nil
	}
}

func mcIPv4(value any) bool {
	text, _ := value.(string)
	ip := net.ParseIP(text)
	return ip != nil && ip.To4() != nil && !strings.Contains(text, ":")
}

// mcScalars validates ports, latencies and addresses common to sources and
// outputs.
func mcScalars(in map[string]any, what string) error {
	for _, key := range mcPorts {
		if n, ok := in[key].(int64); ok && (n < 1 || n > mcMaxPort) {
			return mcBad("%s %s must be a port from 1 to %d.", what, key, mcMaxPort)
		}
	}
	for _, key := range mcDurations {
		if n, ok := in[key].(int64); ok && n < 0 {
			return mcBad("%s %s must not be negative.", what, key)
		}
	}
	if protocol, ok := in["Protocol"].(string); ok && !slices.Contains(mcProtocols, protocol) {
		return mcBad("%s protocol %s is not supported by the simulator; use one of %s.", what, protocol, strings.Join(mcProtocols, ", "))
	}
	if address, ok := in["SenderIpAddress"]; ok && !mcIPv4(address) {
		return mcBad("%s SenderIpAddress must be an IPv4 address.", what)
	}
	if state, ok := in["RouterIntegrationState"].(string); ok && state != mcRouterDisabled {
		return mcBad("%s RouterIntegrationState ENABLED is not supported by the simulator, which has no routers.", what)
	}
	return nil
}

// mcSourceSettings validates the stored members of a new source or of a
// source update and returns them.
func mcSourceSettings(in map[string]any) (map[string]any, error) {
	if err := mcMembers(in, "Source", append(slices.Clone(mcSourceMembers), "SourceTags")); err != nil {
		return nil, err
	}
	if err := mcScalars(in, "Source"); err != nil {
		return nil, err
	}
	if cidr, ok := in["WhitelistCidr"]; ok && !ipv4CIDR(cidr) {
		return nil, mcBad("Source WhitelistCidr must be an IPv4 CIDR range.")
	}
	settings := map[string]any{}
	for _, key := range mcSourceMembers {
		if value, ok := in[key]; ok {
			settings[key] = value
		}
	}
	return settings, nil
}

// mcSourceComplete checks a source as it will be stored.
func mcSourceComplete(settings map[string]any) error {
	if name, _ := settings["Name"].(string); name == "" {
		return mcBad("A source needs a Name.")
	}
	protocol, _ := settings["Protocol"].(string)
	if protocol == "" {
		return mcBad("Source %s needs a Protocol; entitlement sources are not supported by the simulator.", settings["Name"])
	}
	if port, ok := settings["IngestPort"].(int64); ok && strings.HasPrefix(protocol, "zixi") && port != 2088 {
		return mcBad("The IngestPort of a Zixi source must be 2088.")
	}
	return nil
}

func mcOutputSettings(in map[string]any) (map[string]any, error) {
	if err := mcMembers(in, "Output", append(slices.Clone(mcOutputMembers), "OutputTags")); err != nil {
		return nil, err
	}
	if err := mcScalars(in, "Output"); err != nil {
		return nil, err
	}
	if destination, ok := in["Destination"]; ok && !mcIPv4(destination) {
		return nil, mcBad("Output Destination must be an IPv4 address.")
	}
	if list, ok := in["CidrAllowList"].([]any); ok {
		for _, cidr := range list {
			if !ipv4CIDR(cidr) {
				return nil, mcBad("Output CidrAllowList entries must be IPv4 CIDR ranges.")
			}
		}
	}
	settings := map[string]any{}
	for _, key := range mcOutputMembers {
		if value, ok := in[key]; ok {
			settings[key] = value
		}
	}
	return settings, nil
}

func mcOutputComplete(settings map[string]any) error {
	if name, _ := settings["Name"].(string); name == "" {
		return mcBad("An output needs a Name.")
	}
	if protocol, _ := settings["Protocol"].(string); protocol == "" {
		return mcBad("Output %s needs a Protocol.", settings["Name"])
	}
	if _, ok := settings["OutputStatus"]; !ok {
		settings["OutputStatus"] = mcOutputEnabled // documented default
	}
	return nil
}

// mcChild is a source or an output prepared for insertion.
type mcChild struct {
	kind, id, name, arn string
	settings            map[string]any
	tags                map[string]string
}

func (q *request) mcNewChildren(items []any, kind string) ([]mcChild, error) {
	out := []mcChild{}
	names := map[string]bool{}
	for _, item := range items {
		in, _ := item.(map[string]any)
		var settings map[string]any
		var err error
		tagMember := "SourceTags"
		if kind == mcSourceKind {
			settings, err = mcSourceSettings(in)
			if err == nil {
				err = mcSourceComplete(settings)
			}
		} else {
			tagMember = "OutputTags"
			settings, err = mcOutputSettings(in)
			if err == nil {
				err = mcOutputComplete(settings)
			}
		}
		if err != nil {
			return nil, err
		}
		tags, err := mcTags(in[tagMember], tagMember)
		if err != nil {
			return nil, err
		}
		name := settings["Name"].(string)
		if names[name] {
			return nil, mcBad("The %s name %s is used twice in this request.", kind, name)
		}
		names[name] = true
		id, err := newID("alnum:12", "")
		if err != nil {
			return nil, err
		}
		out = append(out, mcChild{kind: kind, id: id, name: name, arn: q.mcARN(kind, id, name), settings: settings, tags: tags})
	}
	return out, nil
}

// mcChildPairs lists the actions a new child needs: the add action on the
// flow and on the child, and TagResource on a tagged child.
func mcChildPairs(flowARN, action string, children []mcChild) [][2]string {
	var pairs [][2]string
	for _, c := range children {
		pairs = append(pairs, [2]string{action, flowARN}, [2]string{action, c.arn})
		if len(c.tags) > 0 {
			pairs = append(pairs, [2]string{"TagResource", c.arn})
		}
	}
	return pairs
}

// mcFailover validates a failover configuration against the flow's source
// names and merges it into the stored one.
func mcFailover(stored, in map[string]any, sources []string) (map[string]any, error) {
	merged := map[string]any{}
	for key, value := range stored {
		merged[key] = value
	}
	// The engine has already checked the FailoverMode and State enums and
	// that no member outside the official shape is present.
	for key, value := range in {
		switch key {
		case "RecoveryWindow":
			if n, _ := value.(int64); n < 0 {
				return nil, mcBad("RecoveryWindow must not be negative.")
			}
		case "SourcePriority":
			priority, _ := value.(map[string]any)
			if primary, ok := priority["PrimarySource"].(string); ok && !slices.Contains(sources, primary) {
				return nil, mcBad("PrimarySource %s is not a source of this flow.", primary)
			}
		}
		merged[key] = value
	}
	return merged, nil
}

// mcMaintenance validates a maintenance window and merges it.
func mcMaintenance(stored, in map[string]any, create bool) (map[string]any, error) {
	merged := map[string]any{}
	for key, value := range stored {
		merged[key] = value
	}
	// The engine has already checked the MaintenanceDay enum.
	for key, value := range in {
		switch key {
		case "MaintenanceDay":
		case "MaintenanceStartHour":
			if !mcMaintenanceHour.MatchString(fmt.Sprint(value)) {
				return nil, mcBad("MaintenanceStartHour must use the 24-hour HH:MM format with minutes 00.")
			}
		default:
			return nil, mcBad("Maintenance %s is not supported by the simulator, which schedules no maintenance.", key)
		}
		merged[key] = value
	}
	if create && (merged["MaintenanceDay"] == nil || merged["MaintenanceStartHour"] == nil) {
		return nil, mcBad("Maintenance needs MaintenanceDay and MaintenanceStartHour.")
	}
	return merged, nil
}

// mcFlowSize accepts the MEDIUM size only: LARGE enables NDI, which the
// simulator does not serve.
func mcFlowSize(value any) error {
	if value != nil && value != "MEDIUM" {
		return mcBad("FlowSize %v is not supported by the simulator; only MEDIUM flows are stored.", value)
	}
	return nil
}

func mcSourceNames(sources []mcChild) []string {
	names := []string{}
	for _, s := range sources {
		names = append(names, s.name)
	}
	return names
}

// mcSourcesFit checks the documented source count and that every source of
// a two-source flow uses a protocol that supports source failover.
func mcSourcesFit(protocols []string) error {
	if len(protocols) > mcMaxSources {
		return mcBad("A flow has at most %d sources.", mcMaxSources)
	}
	if len(protocols) > 1 && slices.Contains(protocols, "zixi-pull") {
		return mcBad("A flow with a Zixi pull source cannot have a second source.")
	}
	return nil
}

func mcProtocolsOf(children []mcChild) []string {
	out := []string{}
	for _, c := range children {
		out = append(out, c.settings["Protocol"].(string))
	}
	return out
}

func mcCreateFlow(q *request) (map[string]any, error) {
	if err := mcMembers(q.input, "CreateFlow", mcFlowMembers); err != nil {
		return nil, err
	}
	name, _ := q.input["Name"].(string)
	if name == "" {
		return nil, mcBad("A flow needs a Name.")
	}
	zone := q.region + "a"
	if requested, ok := q.input["AvailabilityZone"].(string); ok && requested != zone {
		return nil, mcBad("AvailabilityZone must be %s, the simulator's only Availability Zone in %s.", zone, q.region)
	}
	if err := mcFlowSize(q.input["FlowSize"]); err != nil {
		return nil, err
	}
	sourceItems, _ := q.input["Sources"].([]any)
	if single, ok := q.input["Source"].(map[string]any); ok {
		if len(sourceItems) > 0 {
			return nil, mcBad("Send Source or Sources, not both.")
		}
		sourceItems = []any{single}
	}
	if len(sourceItems) == 0 {
		return nil, mcBad("A flow needs one source; entitlement sources are not supported by the simulator.")
	}
	sources, err := q.mcNewChildren(sourceItems, mcSourceKind)
	if err != nil {
		return nil, err
	}
	if err := mcSourcesFit(mcProtocolsOf(sources)); err != nil {
		return nil, err
	}
	outputItems, _ := q.input["Outputs"].([]any)
	if len(outputItems) > mcMaxOutputs {
		return nil, mcLimit("A flow has at most %d outputs.", mcMaxOutputs)
	}
	outputs, err := q.mcNewChildren(outputItems, mcOutputKind)
	if err != nil {
		return nil, err
	}
	tags, err := mcTags(q.input["FlowTags"], "FlowTags")
	if err != nil {
		return nil, err
	}
	doc := map[string]any{"Name": name, "AvailabilityZone": zone, "Status": mcStandby}
	if size, ok := q.input["FlowSize"]; ok {
		doc["FlowSize"] = size
	}
	if failover, ok := q.input["SourceFailoverConfig"].(map[string]any); ok {
		if doc["SourceFailoverConfig"], err = mcFailover(nil, failover, mcSourceNames(sources)); err != nil {
			return nil, err
		}
	}
	if maintenance, ok := q.input["Maintenance"].(map[string]any); ok {
		if doc["Maintenance"], err = mcMaintenance(nil, maintenance, true); err != nil {
			return nil, err
		}
	}
	id, err := newID("alnum:12", "")
	if err != nil {
		return nil, err
	}
	flowARN := q.mcARN(mcFlowKind, id, name)
	pairs := [][2]string{{"CreateFlow", flowARN}}
	if len(tags) > 0 {
		pairs = append(pairs, [2]string{"TagResource", flowARN})
	}
	pairs = append(pairs, mcChildPairs(flowARN, "AddFlowSources", sources)...)
	pairs = append(pairs, mcChildPairs(flowARN, "AddFlowOutputs", outputs)...)
	if err := q.mcAuthorize(pairs...); err != nil {
		return nil, err
	}
	flow := row{Service: q.b.spec.Model, Region: q.region, Kind: mcFlowKind, ID: id, Name: name, ARN: flowARN, Document: doc, Tags: tags}
	if err := q.commit(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=?", flow.Service, q.region, mcFlowKind).Scan(&n); err != nil {
			return err
		}
		if n >= mcMaxFlows {
			return mcLimit("The simulator stores at most %d flows per Region, the default AWS quota.", mcMaxFlows)
		}
		if flow.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, flow); err != nil {
			return err
		}
		return q.mcInsertChildren(tx, flow, append(sources, outputs...))
	}); err != nil {
		return nil, err
	}
	rendered, err := q.mcRenderFlow(q.e.store.db, flow)
	if err != nil {
		return nil, err
	}
	return q.mcProject(map[string]any{"Flow": rendered})
}

func (q *request) mcInsertChildren(tx *sql.Tx, flow row, children []mcChild) error {
	for _, c := range children {
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := insertRow(tx, row{Service: flow.Service, Region: flow.Region, Kind: c.kind, Parent: flow.ID, ID: c.id, Name: c.name, ARN: c.arn,
			Document: c.settings, Tags: c.tags, Seq: seq}); err != nil {
			return err
		}
	}
	return nil
}

// mcFlow reads the flow a request names, in this Region.
func (q *request) mcFlow(db querier) (row, error) {
	arn, _ := q.input["FlowArn"].(string)
	flow, err := findARN(db, q.b.spec.Model, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (flow.Kind != mcFlowKind || flow.Region != q.region) {
		return row{}, mcNotFound("The flow %s does not exist.", arn)
	}
	return flow, err
}

// mcChildOf reads a source or an output of the flow.
func (q *request) mcChildOf(db querier, flow row, kind, arn string) (row, error) {
	child, err := findARN(db, q.b.spec.Model, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (child.Kind != kind || child.Parent != flow.ID || child.Region != q.region) {
		return row{}, mcNotFound("The %s %s does not exist on the flow %s.", kind, arn, flow.ARN)
	}
	return child, err
}

func (q *request) mcChildren(db querier, flow row, kind string) ([]row, error) {
	return list(db, flow.Service, flow.Region, kind, flow.ID)
}

func mcSourceView(r row) map[string]any {
	s := mcSettings(r)
	out := map[string]any{"Name": r.Name, "SourceArn": r.ARN}
	for _, key := range []string{"Description", "IngestPort", "SenderControlPort", "SenderIpAddress", "WhitelistCidr", "RouterIntegrationState"} {
		if value, ok := s[key]; ok {
			out[key] = value
		}
	}
	transport := map[string]any{}
	for _, key := range []string{"Protocol", "MaxBitrate", "MaxLatency", "MaxSyncBuffer", "MinLatency", "SenderControlPort", "SenderIpAddress", "SourceListenerAddress", "SourceListenerPort", "StreamId"} {
		if value, ok := s[key]; ok {
			transport[key] = value
		}
	}
	out["Transport"] = transport
	return out
}

func mcOutputView(r row) map[string]any {
	s := mcSettings(r)
	out := map[string]any{"Name": r.Name, "OutputArn": r.ARN}
	for _, key := range []string{"Description", "Destination", "Port", "OutputStatus", "RouterIntegrationState"} {
		if value, ok := s[key]; ok {
			out[key] = value
		}
	}
	transport := map[string]any{}
	for _, key := range []string{"Protocol", "CidrAllowList", "MaxLatency", "MinLatency", "RemoteId", "SenderControlPort", "SenderIpAddress", "SmoothingLatency", "StreamId"} {
		if value, ok := s[key]; ok {
			transport[key] = value
		}
	}
	out["Transport"] = transport
	return out
}

// mcSettings returns the stored document of a source or an output.
func mcSettings(r row) map[string]any { return r.Document }

func (q *request) mcRenderFlow(db querier, flow row) (map[string]any, error) {
	sources, err := q.mcChildren(db, flow, mcSourceKind)
	if err != nil {
		return nil, err
	}
	outputs, err := q.mcChildren(db, flow, mcOutputKind)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"FlowArn": flow.ARN, "Entitlements": []any{}}
	for key, value := range flow.Document {
		out[key] = value
	}
	views := []any{}
	for _, s := range sources {
		views = append(views, mcSourceView(s))
	}
	if len(views) > 0 {
		out["Source"] = views[0]
	}
	out["Sources"] = views
	outs := []any{}
	for _, o := range outputs {
		outs = append(outs, mcOutputView(o))
	}
	out["Outputs"] = outs
	return out, nil
}

// mcProject passes a native value through the official output shape.
func (q *request) mcProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid AWS Elemental MediaConnect output")
	}
	return projected.(map[string]any), nil
}

func (q *request) mcFlowARNInput() string {
	arn, _ := q.input["FlowArn"].(string)
	return arn
}

func mcDescribeFlow(q *request) (map[string]any, error) {
	if err := q.mcAuthorize([2]string{"DescribeFlow", q.mcFlowARNInput()}); err != nil {
		return nil, err
	}
	db := q.e.store.db
	flow, err := q.mcFlow(db)
	if err != nil {
		return nil, err
	}
	rendered, err := q.mcRenderFlow(db, flow)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Flow": rendered}
	// The API reference omits Messages when a flow has no errors.
	if flow.Document["Status"] == mcError {
		out["Messages"] = map[string]any{"Errors": []any{mcNoTransport}}
	}
	return q.mcProject(out)
}

// mcSwitch serves StartFlow and StopFlow: it moves a flow from one stored
// status to the other and answers, as documented, with the status the flow has
// when the process begins.
func mcSwitch(from, begins, to string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		if err := q.mcAuthorize([2]string{q.op.Name, q.mcFlowARNInput()}); err != nil {
			return nil, err
		}
		flow, err := q.mcFlow(q.e.store.db)
		if err != nil {
			return nil, err
		}
		if err := q.mcInStatus(flow, from); err != nil {
			return nil, err
		}
		flow.Document["Status"] = to
		if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, flow) }); err != nil {
			return nil, err
		}
		return q.mcProject(map[string]any{"FlowArn": flow.ARN, "Status": begins})
	}
}

// mcInStatus refuses the request when the flow has another status than the
// operation needs. The write that follows is bound to the generation read
// here, so a concurrent start or stop cannot pass between the two.
func (q *request) mcInStatus(flow row, status string) error {
	if flow.Document["Status"] == status {
		return nil
	}
	return mcBad("%s needs a flow in %s; this flow is in %v.", q.op.Name, status, flow.Document["Status"])
}

func mcListFlows(q *request) (map[string]any, error) {
	if err := q.mcAuthorize([2]string{"ListFlows", "*"}); err != nil {
		return nil, err
	}
	limit := int64(mcDefaultPage)
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = n
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, ""); !valid {
			return nil, mcBad("The NextToken does not belong to this request.")
		}
	}
	rows, err := q.e.store.db.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND seq>? ORDER BY seq LIMIT ?",
		q.b.spec.Model, q.region, mcFlowKind, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	flows := []any{}
	var last int64
	more := false
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		if int64(len(flows)) == limit {
			more = true
			break
		}
		listed := map[string]any{"AvailabilityZone": r.Document["AvailabilityZone"], "Description": "", "FlowArn": r.ARN, "Name": r.Name,
			"SourceType": mcOwnedSourceType, "Status": r.Document["Status"]}
		if maintenance, ok := r.Document["Maintenance"]; ok {
			listed["Maintenance"] = maintenance
		}
		flows = append(flows, listed)
		last = r.Seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"Flows": flows}
	if more {
		out["NextToken"] = pageToken(q.op.Name, q.region, "", last)
	}
	return q.mcProject(out)
}

func mcUpdateFlow(q *request) (map[string]any, error) {
	if err := mcMembers(q.input, "UpdateFlow", mcUpdateFlowMembers); err != nil {
		return nil, err
	}
	if err := mcFlowSize(q.input["FlowSize"]); err != nil {
		return nil, err
	}
	if err := q.mcAuthorize([2]string{"UpdateFlow", q.mcFlowARNInput()}); err != nil {
		return nil, err
	}
	db := q.e.store.db
	flow, err := q.mcFlow(db)
	if err != nil {
		return nil, err
	}
	sources, err := q.mcChildren(db, flow, mcSourceKind)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, s := range sources {
		names = append(names, s.Name)
	}
	if failover, ok := q.input["SourceFailoverConfig"].(map[string]any); ok {
		stored, _ := flow.Document["SourceFailoverConfig"].(map[string]any)
		if flow.Document["SourceFailoverConfig"], err = mcFailover(stored, failover, names); err != nil {
			return nil, err
		}
	}
	if maintenance, ok := q.input["Maintenance"].(map[string]any); ok {
		stored, _ := flow.Document["Maintenance"].(map[string]any)
		if flow.Document["Maintenance"], err = mcMaintenance(stored, maintenance, stored == nil); err != nil {
			return nil, err
		}
	}
	if size, ok := q.input["FlowSize"]; ok {
		flow.Document["FlowSize"] = size
	}
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, flow) }); err != nil {
		return nil, err
	}
	flow.Generation++
	rendered, err := q.mcRenderFlow(db, flow)
	if err != nil {
		return nil, err
	}
	return q.mcProject(map[string]any{"Flow": rendered})
}

func mcDeleteFlow(q *request) (map[string]any, error) {
	if err := q.mcAuthorize([2]string{"DeleteFlow", q.mcFlowARNInput()}); err != nil {
		return nil, err
	}
	db := q.e.store.db
	flow, err := q.mcFlow(db)
	if err != nil {
		return nil, err
	}
	sources, err := q.mcChildren(db, flow, mcSourceKind)
	if err != nil {
		return nil, err
	}
	outputs, err := q.mcChildren(db, flow, mcOutputKind)
	if err != nil {
		return nil, err
	}
	// The service authorization reference lists RemoveFlowSource and
	// RemoveFlowOutput as dependent actions of DeleteFlow.
	var pairs [][2]string
	for _, s := range sources {
		pairs = append(pairs, [2]string{"RemoveFlowSource", s.ARN})
	}
	for _, o := range outputs {
		pairs = append(pairs, [2]string{"RemoveFlowOutput", o.ARN})
	}
	if err := q.mcAuthorize(pairs...); err != nil {
		return nil, err
	}
	// Documented: a flow must be stopped before it can be deleted.
	if err := q.mcInStatus(flow, mcStandby); err != nil {
		return nil, err
	}
	if err := q.commit(func(tx *sql.Tx) error {
		for _, child := range append(sources, outputs...) {
			if err := deleteRow(tx, child); err != nil {
				return err
			}
		}
		if err := mcNoNewChildren(tx, flow); err != nil {
			return err
		}
		return deleteRow(tx, flow)
	}); err != nil {
		return nil, err
	}
	return q.mcProject(map[string]any{"FlowArn": flow.ARN, "Status": flow.Document["Status"]})
}

// mcNoNewChildren refuses a deletion that raced with an added source or
// output, whose removal was never authorized.
func mcNoNewChildren(tx *sql.Tx, flow row) error {
	n, err := countChildren(tx, flow.Service, flow.Region, flow.ID, []string{mcSourceKind, mcOutputKind})
	if err != nil {
		return err
	}
	if n > 0 {
		return &fault{kind: "conflict", message: "The flow changed concurrently; read it again before retrying."}
	}
	return nil
}

// mcFlowAlive rechecks inside a write that the flow still exists.
func mcFlowAlive(tx *sql.Tx, flow row) error {
	if _, err := findARN(tx, flow.Service, flow.ARN); errors.Is(err, sql.ErrNoRows) {
		return mcNotFound("The flow %s does not exist.", flow.ARN)
	} else if err != nil {
		return err
	}
	return nil
}

func (q *request) mcAddChildren(kind, action, member string, limit int) (map[string]any, error) {
	items, _ := q.input[member].([]any)
	if len(items) == 0 {
		return nil, mcBad("%s needs at least one entry.", member)
	}
	if len(items) > limit {
		return nil, mcLimit("A flow has at most %d %ss.", limit, kind)
	}
	children, err := q.mcNewChildren(items, kind)
	if err != nil {
		return nil, err
	}
	flowARN := q.mcFlowARNInput()
	if err := q.mcAuthorize(mcChildPairs(flowARN, action, children)...); err != nil {
		return nil, err
	}
	db := q.e.store.db
	flow, err := q.mcFlow(db)
	if err != nil {
		return nil, err
	}
	if err := q.commit(func(tx *sql.Tx) error {
		if err := mcFlowAlive(tx, flow); err != nil {
			return err
		}
		existing, err := q.mcChildren(tx, flow, kind)
		if err != nil {
			return err
		}
		if len(existing)+len(children) > limit {
			return mcLimit("A flow has at most %d %ss.", limit, kind)
		}
		protocols := mcProtocolsOf(children)
		for _, e := range existing {
			for _, c := range children {
				if e.Name == c.name {
					return mcBad("The flow already has a %s named %s.", kind, c.name)
				}
			}
			protocols = append(protocols, fmt.Sprint(mcSettings(e)["Protocol"]))
		}
		if kind == mcSourceKind {
			if err := mcSourcesFit(protocols); err != nil {
				return err
			}
		}
		return q.mcInsertChildren(tx, flow, children)
	}); err != nil {
		return nil, err
	}
	views := []any{}
	for _, c := range children {
		r := row{Name: c.name, ARN: c.arn, Document: c.settings}
		if kind == mcSourceKind {
			views = append(views, mcSourceView(r))
		} else {
			views = append(views, mcOutputView(r))
		}
	}
	return q.mcProject(map[string]any{"FlowArn": flow.ARN, member: views})
}

func mcAddFlowSources(q *request) (map[string]any, error) {
	return q.mcAddChildren(mcSourceKind, "AddFlowSources", "Sources", mcMaxSources)
}

func mcAddFlowOutputs(q *request) (map[string]any, error) {
	return q.mcAddChildren(mcOutputKind, "AddFlowOutputs", "Outputs", mcMaxOutputs)
}

func (q *request) mcRemoveChild(kind, action, member string) (map[string]any, error) {
	arn, _ := q.input[member].(string)
	if err := q.mcAuthorize([2]string{action, q.mcFlowARNInput()}, [2]string{action, arn}); err != nil {
		return nil, err
	}
	db := q.e.store.db
	flow, err := q.mcFlow(db)
	if err != nil {
		return nil, err
	}
	child, err := q.mcChildOf(db, flow, kind, arn)
	if err != nil {
		return nil, err
	}
	if err := q.commit(func(tx *sql.Tx) error {
		if kind == mcSourceKind {
			sources, err := q.mcChildren(tx, flow, mcSourceKind)
			if err != nil {
				return err
			}
			if len(sources) < 2 {
				return mcBad("RemoveFlowSource can be made only when the flow has more than one source.")
			}
			current, err := q.mcFlow(tx)
			if err != nil {
				return err
			}
			if failover, _ := current.Document["SourceFailoverConfig"].(map[string]any); failover != nil {
				if priority, _ := failover["SourcePriority"].(map[string]any); priority != nil && priority["PrimarySource"] == child.Name {
					return mcBad("The source %s is the flow's primary source; change SourcePriority with UpdateFlow first.", child.Name)
				}
			}
		}
		return deleteRow(tx, child)
	}); err != nil {
		return nil, err
	}
	return q.mcProject(map[string]any{"FlowArn": flow.ARN, member: child.ARN})
}

func mcRemoveFlowSource(q *request) (map[string]any, error) {
	return q.mcRemoveChild(mcSourceKind, "RemoveFlowSource", "SourceArn")
}

func mcRemoveFlowOutput(q *request) (map[string]any, error) {
	return q.mcRemoveChild(mcOutputKind, "RemoveFlowOutput", "OutputArn")
}

// mcUpdateChild applies a source or output update. Members that are not
// sent keep their stored value; Name cannot change.
func (q *request) mcUpdateChild(kind, action, member string) (map[string]any, error) {
	arn, _ := q.input[member].(string)
	in := map[string]any{}
	for key, value := range q.input {
		if key != "FlowArn" && key != member {
			in[key] = value
		}
	}
	var changes map[string]any
	var err error
	if kind == mcSourceKind {
		changes, err = mcSourceSettings(in)
	} else {
		changes, err = mcOutputSettings(in)
	}
	if err != nil {
		return nil, err
	}
	if err := q.mcAuthorize([2]string{action, q.mcFlowARNInput()}, [2]string{action, arn}); err != nil {
		return nil, err
	}
	db := q.e.store.db
	flow, err := q.mcFlow(db)
	if err != nil {
		return nil, err
	}
	child, err := q.mcChildOf(db, flow, kind, arn)
	if err != nil {
		return nil, err
	}
	settings := map[string]any{}
	for key, value := range mcSettings(child) {
		settings[key] = value
	}
	for key, value := range changes {
		settings[key] = value
	}
	if kind == mcSourceKind {
		err = mcSourceComplete(settings)
	} else {
		err = mcOutputComplete(settings)
	}
	if err != nil {
		return nil, err
	}
	child.Document = settings
	if err := q.commit(func(tx *sql.Tx) error {
		if kind == mcSourceKind {
			siblings, err := q.mcChildren(tx, flow, mcSourceKind)
			if err != nil {
				return err
			}
			protocols := []string{}
			for _, s := range siblings {
				protocol := fmt.Sprint(mcSettings(s)["Protocol"])
				if s.ARN == child.ARN {
					protocol = settings["Protocol"].(string)
				}
				protocols = append(protocols, protocol)
			}
			if err := mcSourcesFit(protocols); err != nil {
				return err
			}
		}
		return updateRow(tx, child)
	}); err != nil {
		return nil, err
	}
	key, view := "Source", mcSourceView(child)
	if kind == mcOutputKind {
		key, view = "Output", mcOutputView(child)
	}
	return q.mcProject(map[string]any{"FlowArn": flow.ARN, key: view})
}

func mcUpdateFlowSource(q *request) (map[string]any, error) {
	return q.mcUpdateChild(mcSourceKind, "UpdateFlowSource", "SourceArn")
}

func mcUpdateFlowOutput(q *request) (map[string]any, error) {
	return q.mcUpdateChild(mcOutputKind, "UpdateFlowOutput", "OutputArn")
}
