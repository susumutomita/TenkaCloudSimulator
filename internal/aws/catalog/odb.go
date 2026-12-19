package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Oracle Database@AWS resources live in Oracle Cloud Infrastructure (OCI),
// which the simulator does not have. ODB networks and Exadata
// infrastructures stay generic catalog rows; Exadata VM clusters and
// Autonomous VM clusters are served here, stored as catalog rows (kinds
// cloudVmCluster and cloudAutonomousVmCluster) so that the generic tag
// operations reach them by ARN. Nothing is ever provisioned: every resource
// is recorded FAILED with odbNotProvisioned as its statusReason, so no
// Oracle engine success is ever reported.
const (
	odbModel = "odb"
	// odbNotProvisioned is the statusReason of every ODB resource.
	odbNotProvisioned = "Not provisioned: the simulator has no Oracle Cloud Infrastructure backend, so no OCI resource was created."
	// Simulator choices: AWS does not set quotas for Oracle Database@AWS
	// ("Quotas for Oracle Database@AWS": quotas are enforced by OCI).
	odbClustersPerRegion = 10
	// The documented default page size of the List operations.
	odbDefaultPage = 10
	// odbDefaultScanPort is the documented default SCAN listener port.
	odbDefaultScanPort = 1521
)

var (
	// The model's ResourceDisplayName pattern is [a-zA-Z_](?!.*--)[a-zA-Z0-9_-]*;
	// Go's RE2 cannot express the lookahead, so the catalog drops it.
	odbDisplayNamePattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]*$`)
	// SCAN ports the API reference excludes from 1024-8999.
	odbExcludedScanPorts = []int64{2484, 6100, 6200, 7060, 7070, 7085, 7879}
)

// odbKinds maps a native resource kind to its ARN type, ID prefix and the
// member names of its official shape.
type odbKind struct {
	kind, arnType, prefix, idMember, arnMember, shape string
}

var (
	odbVmCluster = odbKind{"cloudVmCluster", "cloud-vm-cluster", "vmc_", "cloudVmClusterId", "cloudVmClusterArn", "cloudVmCluster"}
	odbAvmc      = odbKind{"cloudAutonomousVmCluster", "cloud-autonomous-vm-cluster", "avmc_", "cloudAutonomousVmClusterId", "cloudAutonomousVmClusterArn", "cloudAutonomousVmCluster"}
)

func odbValidation(format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"reason": "fieldValidationFailed"}}
}

func odbNotFound(kind, id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The %s %s does not exist.", kind, id),
		fields: map[string]any{"resourceId": id, "resourceType": kind}}
}

func odbConflict(kind, id, format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"resourceId": id, "resourceType": kind}}
}

// odbErrorFields gives every ODB refusal the members its modeled exception
// requires: reason on ValidationException, resourceId and resourceType on
// ResourceNotFoundException and ConflictException, and quotaCode too on
// ServiceQuotaExceededException.
func (q *request) odbErrorFields(err error) error {
	var f *fault
	if err == nil || !errors.As(err, &f) || f.fields != nil {
		return err
	}
	id := ""
	for _, member := range []string{q.op.Lookup, "resourceArn", "cloudExadataInfrastructureId", "odbNetworkId"} {
		if text, ok := q.input[member].(string); ok && member != "" {
			id = text
			break
		}
	}
	kind := q.op.Resource
	switch {
	case strings.Contains(q.op.Name, "AutonomousVmCluster"):
		kind = odbAvmc.kind
	case strings.Contains(q.op.Name, "VmCluster"):
		kind = odbVmCluster.kind
	case kind == "":
		kind = "resource"
	}
	switch f.kind {
	case "notfound", "conflict", "dependents", "mismatch", "stale":
		f.fields = map[string]any{"resourceId": id, "resourceType": kind}
	case "limit", "tags":
		f.fields = map[string]any{"resourceId": id, "resourceType": kind, "quotaCode": "simulator-limit"}
	case "validation", "unsupported", "token":
		f.fields = map[string]any{"reason": "fieldValidationFailed"}
	}
	return err
}

// odbDisplayName restores the ResourceDisplayName rule the catalog cannot
// compile: a letter or underscore first, then letters, digits, underscores
// and hyphens, never two hyphens in a row.
func odbDisplayName(input map[string]any) error {
	name, ok := input["displayName"].(string)
	if !ok {
		return nil
	}
	if !odbDisplayNamePattern.MatchString(name) || strings.Contains(name, "--") {
		return Failure("ValidationException", "displayName must begin with a letter or underscore, hold only letters, digits, underscores and hyphens, and not contain two consecutive hyphens.")
	}
	return nil
}

// odbText refuses control characters in every string the request carries.
func odbText(value any, path string) error {
	switch v := value.(type) {
	case string:
		for _, r := range v {
			if r < 0x20 || r == 0x7f {
				return odbValidation("%s must not contain control characters.", path)
			}
		}
	case []any:
		for i, item := range v {
			if err := odbText(item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case map[string]any:
		for key, item := range v {
			if err := odbText(key, path+" key"); err != nil {
				return err
			}
			if err := odbText(item, path+"."+key); err != nil {
				return err
			}
		}
	}
	return nil
}

// odbSubnetSize applies the documented subnet sizes: a client subnet is /27
// to /16 and a backup subnet /28 to /16.
func odbSubnetSize(member string, block *net.IPNet, smallest int) error {
	ones, bits := block.Mask.Size()
	if bits != 32 || ones < 16 || ones > smallest {
		return Failure("ValidationException", fmt.Sprintf("%s must be an IPv4 range from /16 to /%d.", member, smallest))
	}
	return nil
}

// odbARN is the ARN a caller-supplied ID or ARN names, for authorization.
func (q *request) odbARN(arnType, identifier string) string {
	if strings.HasPrefix(identifier, "arn:") {
		return identifier
	}
	return fmt.Sprintf("arn:aws:odb:%s:%s:%s/%s", q.region, q.e.cfg.Account, arnType, identifier)
}

// odbRow reads a live resource of this Region by its ID or ARN.
func (q *request) odbRow(db querier, kind, identifier string) (row, error) {
	r, err := findIdentity(db, odbModel, q.region, kind, "", identifier)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, odbNotFound(kind, identifier)
	}
	return r, err
}

// odbSameZone applies "You can deploy a VM cluster only into the AZ where you
// created your ODB network and Oracle Exadata infrastructure." Zones are
// compared by AZ ID when both carry one and by AZ name when both carry one;
// an AZ name and an AZ ID cannot be compared without the account's mapping.
func odbSameZone(network, infrastructure row) bool {
	for _, member := range []string{"availabilityZoneId", "availabilityZone"} {
		a, okA := network.Document[member].(string)
		b, okB := infrastructure.Document[member].(string)
		if okA && okB && a != b {
			return false
		}
	}
	return true
}

// odbClusterInput validates a VM cluster or Autonomous VM cluster request
// before anything is authorized or read.
func (q *request) odbClusterInput(k odbKind) error {
	if err := odbText(q.input, "input"); err != nil {
		return err
	}
	if err := odbDisplayName(q.input); err != nil {
		return err
	}
	if _, ok := q.input["dbServers"]; ok {
		return odbValidation("dbServers cannot be used: the simulator has no Exadata database servers.")
	}
	if k == odbVmCluster {
		hostname, _ := q.input["hostname"].(string)
		lower := strings.ToLower(hostname)
		if lower == "localhost" || lower == "hostname" || strings.Contains(lower, "-version") {
			return odbValidation("hostname can't be localhost or hostname and can't contain -version.")
		}
		if port, ok := Number(q.input["scanListenerPortTcp"]); ok && slices.Contains(odbExcludedScanPorts, int64(port)) {
			return odbValidation("scanListenerPortTcp %d is reserved; use 1024-8999 except 2484, 6100, 6200, 7060, 7070, 7085 and 7879.", int64(port))
		}
	}
	return nil
}

// odbClusterOperation serves the VM cluster and Autonomous VM cluster
// operations.
func (q *request) odbClusterOperation() (map[string]any, error) {
	k := odbVmCluster
	if strings.Contains(q.op.Name, "Autonomous") {
		k = odbAvmc
	}
	var out map[string]any
	var err error
	switch {
	case strings.HasPrefix(q.op.Name, "Create"):
		out, err = q.odbCreateCluster(k)
	case strings.HasPrefix(q.op.Name, "Get"):
		out, err = q.odbGetCluster(k)
	case strings.HasPrefix(q.op.Name, "List"):
		out, err = q.odbListClusters(k)
	default:
		out, err = q.odbDeleteCluster(k)
	}
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode Oracle Database@AWS output")
	}
	return raw.(map[string]any), nil
}

// odbClusterDocument stores the members the request supplied and the
// documented defaults, with the FAILED status every ODB resource carries.
func (q *request) odbClusterDocument(k odbKind, id, arn string, infrastructure, network row) map[string]any {
	document := map[string]any{}
	for key, value := range q.input {
		switch key {
		case "clientToken", "tags", "cloudExadataInfrastructureId", "odbNetworkId", "scanListenerPortTcp":
		default:
			document[key] = value
		}
	}
	document[k.idMember], document[k.arnMember] = id, arn
	document["cloudExadataInfrastructureId"], document["odbNetworkId"] = infrastructure.ID, network.ID
	document["status"], document["statusReason"] = "FAILED", odbNotProvisioned
	document["createdAt"] = q.now().Format(time.RFC3339Nano)
	if _, ok := document["licenseModel"]; !ok && k == odbVmCluster {
		document["licenseModel"] = "LICENSE_INCLUDED"
	}
	if _, ok := document["timeZone"]; !ok && k == odbVmCluster {
		document["timeZone"] = "UTC"
	}
	if k == odbVmCluster {
		document["listenerPort"] = int64(odbDefaultScanPort)
		if port, ok := Number(q.input["scanListenerPortTcp"]); ok {
			document["listenerPort"] = int64(port)
		}
	}
	return document
}

func odbTags(value any) map[string]string {
	tags := map[string]string{}
	m, _ := value.(map[string]any)
	for key, v := range m {
		tags[key], _ = v.(string)
	}
	return tags
}

// odbReplay returns the cluster a clientToken already created, or refuses
// the token reused with other parameters.
func (q *request) odbReplay(tx *sql.Tx, kind string) (string, bool, error) {
	token, ok := q.input["clientToken"].(string)
	if !ok {
		return "", false, nil
	}
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		odbModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if previous != fingerprint(q.input, "clientToken") {
		return "", false, odbConflict(kind, token, "The clientToken was already used with different parameters.")
	}
	return arn, true, nil
}

func (q *request) odbRemember(tx *sql.Tx, arn string) error {
	token, ok := q.input["clientToken"].(string)
	if !ok {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "The simulator idempotency token budget is exhausted.",
			fields: map[string]any{"resourceId": token, "resourceType": "clientToken", "quotaCode": "simulator-limit"}}
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		odbModel, q.region, q.op.Name, token, fingerprint(q.input, "clientToken"), arn, q.now().Unix()))
}

func odbCreated(k odbKind, r row) map[string]any {
	return map[string]any{k.idMember: r.ID, "displayName": r.Document["displayName"], "status": r.Document["status"], "statusReason": r.Document["statusReason"]}
}

func (q *request) odbCreateCluster(k odbKind) (map[string]any, error) {
	if err := q.odbClusterInput(k); err != nil {
		return nil, err
	}
	infraID, _ := q.input["cloudExadataInfrastructureId"].(string)
	networkID, _ := q.input["odbNetworkId"].(string)
	id, err := newID("alnum:10:"+k.prefix, "")
	if err != nil {
		return nil, err
	}
	arn := q.odbARN(k.arnType, id)
	// The service authorization reference lists the create action on the
	// Exadata infrastructure and the ODB network, CreateDbNode for an Exadata
	// VM cluster, and TagResource when the request carries tags.
	if err := q.authorize(q.odbARN("cloud-exadata-infrastructure", infraID)); err != nil {
		return nil, err
	}
	if err := q.authorize(q.odbARN("odb-network", networkID)); err != nil {
		return nil, err
	}
	if k == odbVmCluster {
		if err := q.authorizeAction("odb:CreateDbNode", q.odbARN("db-node", "*")); err != nil {
			return nil, err
		}
	}
	if _, ok := q.input["tags"]; ok {
		if err := q.authorizeAction("odb:TagResource", arn); err != nil {
			return nil, err
		}
	}
	var created row
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.odbReplay(tx, k.kind); err != nil || replay {
			if err != nil {
				return err
			}
			r, err := findARN(tx, odbModel, previous)
			if errors.Is(err, sql.ErrNoRows) {
				return odbConflict(k.kind, previous, "The %s created with this clientToken no longer exists.", k.kind)
			}
			created = r
			return err
		}
		infrastructure, err := q.odbRow(tx, "cloudExadataInfrastructure", infraID)
		if err != nil {
			return err
		}
		network, err := q.odbRow(tx, "odbNetwork", networkID)
		if err != nil {
			return err
		}
		if !odbSameZone(network, infrastructure) {
			return odbValidation("The ODB network and the Exadata infrastructure are in different Availability Zones; a VM cluster can be deployed only into the AZ of both.")
		}
		count, err := countKind(tx, odbModel, q.region, k.kind, "")
		if err != nil {
			return err
		}
		if count >= odbClustersPerRegion {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A Region holds at most %d %s resources in the simulator.", odbClustersPerRegion, k.kind),
				fields: map[string]any{"resourceId": id, "resourceType": k.kind, "quotaCode": "simulator-limit"}}
		}
		if k == odbVmCluster {
			// "The hostname must be unique within the subnet"; host names are
			// compared without regard to case, as DNS names are.
			hostname := strings.ToLower(dataText(q.input["hostname"]))
			others, err := list(tx, odbModel, q.region, k.kind, "")
			if err != nil {
				return err
			}
			for _, other := range others {
				if other.Document["odbNetworkId"] == network.ID && strings.ToLower(dataText(other.Document["hostname"])) == hostname {
					return odbConflict(k.kind, other.ID, "The hostname %s is already used by the VM cluster %s in this ODB network.", dataText(q.input["hostname"]), other.ID)
				}
			}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		created = row{Service: odbModel, Region: q.region, Kind: k.kind, ID: id, Name: dataText(q.input["displayName"]), ARN: arn,
			Document: q.odbClusterDocument(k, id, arn, infrastructure, network), Tags: odbTags(q.input["tags"]), Seq: seq}
		if err := insertRow(tx, created); err != nil {
			return err
		}
		return q.odbRemember(tx, arn)
	})
	if err != nil {
		return nil, err
	}
	return odbCreated(k, created), nil
}

func (q *request) odbGetCluster(k odbKind) (map[string]any, error) {
	id, _ := q.input[k.idMember].(string)
	if err := q.authorize(q.odbARN(k.arnType, id)); err != nil {
		return nil, err
	}
	r, err := q.odbRow(q.e.store.db, k.kind, id)
	if err != nil {
		return nil, err
	}
	return map[string]any{k.shape: r.Document}, nil
}

func (q *request) odbListClusters(k odbKind) (map[string]any, error) {
	infraID, filtered := q.input["cloudExadataInfrastructureId"].(string)
	target := "*"
	if filtered {
		target = q.odbARN("cloud-exadata-infrastructure", infraID)
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	limit := odbDefaultPage
	if n, ok := Number(q.input["maxResults"]); ok {
		limit = int(n)
	}
	scope := ""
	if filtered {
		scope = infraID
	}
	var after int64
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, odbValidation("The nextToken is not valid for this request.")
		}
	}
	// The infrastructure and the clusters are read in one transaction.
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	parent := ""
	if filtered {
		infrastructure, err := q.odbRow(tx, "cloudExadataInfrastructure", infraID)
		if err != nil {
			return nil, err
		}
		parent = infrastructure.ID
	}
	rows, err := list(tx, odbModel, q.region, k.kind, "")
	if err != nil {
		return nil, err
	}
	items := []any{}
	listMember := k.shape + "s"
	out := map[string]any{}
	var last int64
	for _, r := range rows {
		if r.Seq <= after || filtered && r.Document["cloudExadataInfrastructureId"] != parent {
			continue
		}
		if len(items) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		items = append(items, r.Document)
		last = r.Seq
	}
	out[listMember] = items
	return out, nil
}

func (q *request) odbDeleteCluster(k odbKind) (map[string]any, error) {
	id, _ := q.input[k.idMember].(string)
	if err := q.authorize(q.odbARN(k.arnType, id)); err != nil {
		return nil, err
	}
	// The service authorization reference lists odb:DeleteDbNode as a
	// dependent action of DeleteCloudVmCluster.
	if k == odbVmCluster {
		if err := q.authorizeAction("odb:DeleteDbNode", q.odbARN("db-node", "*")); err != nil {
			return nil, err
		}
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.odbRow(tx, k.kind, id)
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
	return map[string]any{}, err
}

// odbInUse refuses deleting an ODB network or an Exadata infrastructure
// that a VM cluster or an Autonomous VM cluster still uses. The user guide
// documents both rules ("You can't delete an ODB network that is currently in
// use by a VM cluster"; DeleteCloudExadataInfrastructure: "make sure to
// delete all of the VM clusters that are hosted on this Exadata
// infrastructure").
func odbInUse(member string) func(*request, querier, row) error {
	return func(q *request, tx querier, target row) error {
		for _, kind := range []string{"cloudVmCluster", "cloudAutonomousVmCluster"} {
			clusters, err := list(tx, odbModel, target.Region, kind, "")
			if err != nil {
				return err
			}
			for _, c := range clusters {
				if c.Document[member] == target.ID {
					message := fmt.Sprintf("The %s %s is used by %s %s; delete the cluster first.", q.op.Resource, target.ID, kind, c.ID)
					if member == "odbNetworkId" {
						// DeleteOdbNetwork models no ConflictException.
						return &fault{kind: "validation", code: "ValidationException", message: message, fields: map[string]any{"reason": "other"}}
					}
					return odbConflict(q.op.Resource, target.ID, "%s", message)
				}
			}
		}
		return nil
	}
}

// odbStatus reports every stored network or infrastructure as FAILED. Rows
// that an earlier release stored as PROVISIONING were never provisioned
// either, so they are reported the same way without being rewritten.
func odbStatus(document map[string]any) {
	document["status"], document["statusReason"] = "FAILED", odbNotProvisioned
}
