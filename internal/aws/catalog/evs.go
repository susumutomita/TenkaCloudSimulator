package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Amazon Elastic VMware Service (evs): environment requests stored as
// configuration metadata. Creating an environment in AWS validates DNS,
// provisions VLAN subnets and bare-metal ESX hosts and deploys VMware Cloud
// Foundation over several hours. The simulator does none of that, so every
// environment stays CREATING, no host or VLAN is provisioned, and the list
// operations on hosts and VLANs answer the documented ValidationException for
// an environment that is still initializing. docs/aws-evs.md lists every rule,
// where it comes from and which rules could not be checked.
const evsModel = "evs"

const evsSchema = `
CREATE TABLE IF NOT EXISTS aws_evs_environments(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, name TEXT, document TEXT NOT NULL,
 hosts TEXT NOT NULL, vlans TEXT NOT NULL, tags TEXT NOT NULL,
 created_ms INTEGER NOT NULL, modified_ms INTEGER NOT NULL, seq INTEGER NOT NULL UNIQUE,
 UNIQUE(region,name));
CREATE TABLE IF NOT EXISTS aws_evs_host_names(
 region TEXT NOT NULL, host_name TEXT NOT NULL,
 environment TEXT NOT NULL REFERENCES aws_evs_environments(id) ON DELETE CASCADE,
 PRIMARY KEY(region,host_name));
CREATE INDEX IF NOT EXISTS aws_evs_host_names_by_environment ON aws_evs_host_names(environment);`

const (
	// Documented default quota (Amazon EVS endpoints and quotas, General
	// Reference): environments per account and Region.
	evsMaxEnvironments = 3
	// TooManyTagsException documents "more than 200 tags" per resource.
	evsMaxTags = 200
	// Simulator choice: the page size when maxResults is omitted.
	evsDefaultPage = 100
	// The model documents that a pagination token expires after 24 hours.
	evsTokenLifetime = 24 * time.Hour
	// Reported for every environment: the simulator deploys nothing.
	evsStateDetails = "The simulator stores this environment request as configuration metadata. It does not validate DNS, provision VLAN subnets or ESX hosts, or deploy VMware Cloud Foundation, so the environment stays CREATING."
)

var (
	evsEnvironmentID = regexp.MustCompile(`^env-[a-zA-Z0-9]{10}$`)
	evsNameStart     = regexp.MustCompile(`^[a-zA-Z0-9]`)
	// The nine required members of VcfHostnames, in model order.
	evsAppliances     = []string{"vCenter", "nsx", "nsxManager1", "nsxManager2", "nsxManager3", "nsxEdge1", "nsxEdge2", "sddcManager", "cloudBuilder"}
	evsEnvironmentARN = regexp.MustCompile(`^arn:aws:evs:([a-z]{2}-[a-z]+-[0-9]):([0-9]{12}):environment/([a-zA-Z0-9_-]+)$`)
	// The ten initial VLAN members of InitialVlans, in model order.
	evsVlanMembers = []string{"vmkManagement", "vmManagement", "vMotion", "vSan", "vTep", "edgeVTep", "nsxUplink", "hcx", "expansionVlan1", "expansionVlan2"}
	// Environment members echoed from the request as stored.
	evsEchoed = []string{"environmentName", "vpcId", "serviceAccessSubnetId", "vcfVersion", "termsAccepted", "licenseInfo", "siteId", "connectivityInfo", "vcfHostnames", "kmsKeyId", "serviceAccessSecurityGroups"}
)

type evsQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type evsEnvironment struct {
	ID                  string
	Document            map[string]any
	Tags                map[string]string
	CreatedMS, Modified int64
}

// evsValidation refuses input that breaks a documented rule; the model
// requires a reason on ValidationException.
func evsValidation(format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...), fields: map[string]any{"reason": "fieldValidationFailed"}}
}

// evsStateRefusal refuses a well-formed request that the environment's state
// or a quota does not allow.
func evsStateRefusal(kind, format string, args ...any) error {
	return &fault{kind: kind, code: "ValidationException", message: fmt.Sprintf(format, args...), fields: map[string]any{"reason": "other"}}
}

// evsNotFound carries the members the model requires on
// ResourceNotFoundException. The resourceType value is the simulator's
// choice; AWS does not document its values.
func evsNotFound(resourceID, message string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: message, fields: map[string]any{"resourceId": resourceID, "resourceType": "environment"}}
}

// evsCheckTags refuses tag keys that begin with aws:, which AWS reserves for
// its own use; the model's TagKey pattern does not exclude them.
func evsCheckTags(input map[string]any) error {
	tags, _ := input["tags"].(map[string]any)
	for key := range tags {
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return evsValidation("Tag key %s uses the reserved aws: prefix.", key)
		}
	}
	return nil
}

// evsCheckHost holds the documented rule of HostInfoForCreate that the shape
// cannot express.
func evsCheckHost(host map[string]any) error {
	_, dedicated := host["dedicatedHostId"]
	_, placement := host["placementGroupId"]
	if dedicated && placement {
		return evsValidation("dedicatedHostId and placementGroupId cannot be used together for host %v.", host["hostName"])
	}
	return nil
}

// evsCheckCreate validates the documented CreateEnvironment rules that the
// official shapes cannot express. It reads no state.
func evsCheckCreate(input map[string]any) error {
	if err := evsCheckTags(input); err != nil {
		return err
	}
	// The name must start with an alphanumeric character; the model pattern
	// alone admits a leading hyphen or underscore.
	if name, ok := input["environmentName"].(string); ok && !evsNameStart.MatchString(name) {
		return evsValidation("environmentName %s must start with an alphanumeric character.", name)
	}
	// VcfHostnames: "Each hostname must be unique" (compared without case,
	// as DNS names are).
	appliances, _ := input["vcfHostnames"].(map[string]any)
	used := map[string]string{}
	for _, member := range evsAppliances {
		name, _ := appliances[member].(string)
		if other, ok := used[strings.ToLower(name)]; ok {
			return evsValidation("vcfHostnames.%s %s repeats vcfHostnames.%s; each VCF hostname must be unique.", member, name, other)
		}
		used[strings.ToLower(name)] = member
	}
	hosts, _ := input["hosts"].([]any)
	seen := map[string]bool{}
	for _, item := range hosts {
		host := item.(map[string]any)
		if err := evsCheckHost(host); err != nil {
			return err
		}
		name, _ := host["hostName"].(string)
		if seen[strings.ToLower(name)] {
			return evsValidation("Host name %s is given more than once; host DNS hostnames must be unique.", name)
		}
		seen[strings.ToLower(name)] = true
	}
	vlans, _ := input["initialVlans"].(map[string]any)
	prefixes := make([]netip.Prefix, 0, len(evsVlanMembers))
	names := make([]string, 0, len(evsVlanMembers))
	for _, member := range evsVlanMembers {
		vlan, _ := vlans[member].(map[string]any)
		text, _ := vlan["cidr"].(string)
		prefix, err := netip.ParsePrefix(text)
		if err != nil || !prefix.Addr().Is4() {
			return evsValidation("initialVlans.%s.cidr %q is not an IPv4 CIDR block.", member, text)
		}
		if prefix.Bits() < 24 || prefix.Bits() > 28 {
			return evsValidation("initialVlans.%s.cidr %s must be from /24 to /28: Amazon EVS VLAN subnets have a minimum CIDR block size of /28 and a maximum size of /24.", member, text)
		}
		prefix = prefix.Masked()
		for i, other := range prefixes {
			if prefix.Overlaps(other) {
				return evsValidation("initialVlans.%s.cidr %s overlaps initialVlans.%s.cidr; each VLAN subnet needs a non-overlapping CIDR block.", member, text, names[i])
			}
		}
		prefixes, names = append(prefixes, prefix), append(names, member)
	}
	if public, _ := vlans["isHcxPublic"].(bool); public {
		if _, ok := vlans["hcxNetworkAclId"]; !ok {
			return evsValidation("initialVlans.hcxNetworkAclId is required when isHcxPublic is true.")
		}
		if prefixes[7].Bits() != 28 {
			return evsValidation("initialVlans.hcx.cidr %s must have a /28 netmask for a public HCX VLAN.", prefixes[7])
		}
	}
	return nil
}

func evsCheckCreateHost(input map[string]any) error {
	host, _ := input["host"].(map[string]any)
	return evsCheckHost(host)
}

func (q *request) evsARN(id string) string {
	return "arn:aws:evs:" + q.region + ":" + q.e.cfg.Account + ":environment/" + id
}

func evsTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func evsNewID() (string, error) {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return "env-" + string(b), nil
}

// evsLoad reads one environment of the request's Region by its ID.
func (q *request) evsLoad(db evsQuerier, id string) (evsEnvironment, error) {
	env := evsEnvironment{ID: id}
	var document, tags string
	err := db.QueryRowContext(q.ctx, "SELECT document,tags,created_ms,modified_ms FROM aws_evs_environments WHERE id=? AND region=?", id, q.region).
		Scan(&document, &tags, &env.CreatedMS, &env.Modified)
	if errors.Is(err, sql.ErrNoRows) {
		return env, evsNotFound(id, "Environment "+id+" was not found.")
	}
	if err != nil {
		return env, err
	}
	if json.Unmarshal([]byte(document), &env.Document) != nil || env.Document == nil || json.Unmarshal([]byte(tags), &env.Tags) != nil || env.Tags == nil {
		return env, errors.New("stored Amazon EVS environment is damaged")
	}
	return env, nil
}

// evsDescribe is the Environment of a stored environment in a given state.
func (q *request) evsDescribe(env evsEnvironment, state string, modified int64) map[string]any {
	out := map[string]any{"environmentId": env.ID, "environmentArn": q.evsARN(env.ID), "environmentState": state,
		"stateDetails": evsStateDetails, "createdAt": evsTime(env.CreatedMS), "modifiedAt": evsTime(modified)}
	for _, member := range evsEchoed {
		if value, ok := env.Document[member]; ok {
			out[member] = value
		}
	}
	return out
}

func (q *request) evsSummary(env evsEnvironment) map[string]any {
	out := map[string]any{"environmentId": env.ID, "environmentArn": q.evsARN(env.ID), "environmentState": "CREATING",
		"createdAt": evsTime(env.CreatedMS), "modifiedAt": evsTime(env.Modified)}
	for _, member := range []string{"environmentName", "vcfVersion"} {
		if value, ok := env.Document[member]; ok {
			out[member] = value
		}
	}
	return out
}

func (q *request) evsProject(value map[string]any) (map[string]any, error) {
	// Values are maps, slices, strings, numbers and booleans built here or
	// decoded from stored JSON, so the round trip cannot fail.
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	_ = decoder.Decode(&normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Amazon EVS output")
	}
	return out.(map[string]any), nil
}

// evs serves every bound operation of Amazon EVS.
func (q *request) evs() (map[string]any, error) {
	switch q.op.Name {
	case "CreateEnvironment":
		return q.evsCreate()
	case "ListEnvironments":
		return q.evsList()
	case "TagResource", "UntagResource", "ListTagsForResource":
		return q.evsTags()
	}
	id, _ := q.input["environmentId"].(string)
	if err := q.authorize(q.evsARN(id)); err != nil {
		return nil, err
	}
	switch q.op.Name {
	case "GetEnvironment":
		env, err := q.evsLoad(q.e.store.db, id)
		if err != nil {
			return nil, err
		}
		return q.evsProject(map[string]any{"environment": q.evsDescribe(env, "CREATING", env.Modified)})
	case "DeleteEnvironment":
		return q.evsDelete(id)
	case "CreateEnvironmentHost":
		// The model declares no ResourceNotFoundException for this operation, so
		// a missing environment resolves to its ValidationException.
		if _, err := q.evsLoad(q.e.store.db, id); err != nil {
			return nil, err
		}
		return nil, evsStateRefusal("validation", "Environment %s is not deployed: CreateEnvironmentHost can only be used after the environment is deployed, and the simulator never deploys VMware Cloud Foundation.", id)
	default: // ListEnvironmentHosts, ListEnvironmentVlans
		if _, err := q.evsLoad(q.e.store.db, id); err != nil {
			return nil, err
		}
		return nil, evsStateRefusal("validation", "Environment %s is still initializing (CREATING); its hosts and VLANs cannot be listed until it is deployed, which the simulator never does.", id)
	}
}

func (q *request) evsCreate() (map[string]any, error) {
	id, err := evsNewID()
	if err != nil {
		return nil, err
	}
	arn := q.evsARN(id)
	tags := map[string]string{}
	if raw, ok := q.input["tags"].(map[string]any); ok {
		for key, value := range raw {
			tags[key] = value.(string)
		}
	}
	// The service authorization reference lists no resource for
	// CreateEnvironment and evs:TagResource as an authorized action beside it.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction(q.b.spec.IAMPrefix+":TagResource", arn); err != nil {
			return nil, err
		}
	}
	document := map[string]any{}
	for _, member := range evsEchoed {
		if value, ok := q.input[member]; ok {
			document[member] = value
		}
	}
	documentText, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	hostsText, _ := json.Marshal(q.input["hosts"])
	vlansText, _ := json.Marshal(q.input["initialVlans"])
	name, hasName := q.input["environmentName"].(string)
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_evs_environments WHERE region=?", q.region).Scan(&count); err != nil {
			return err
		}
		if count >= evsMaxEnvironments {
			return evsStateRefusal("limit", "This account already has %d Amazon EVS environments in %s, the default quota (Environment count per AWS account).", evsMaxEnvironments, q.region)
		}
		if hasName {
			var taken int
			if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_evs_environments WHERE region=? AND name=?", q.region, name).Scan(&taken); err != nil {
				return err
			}
			if taken > 0 {
				return evsValidation("An environment named %s already exists in this Region.", name)
			}
		}
		hosts, _ := q.input["hosts"].([]any)
		for _, item := range hosts {
			host, _ := item.(map[string]any)["hostName"].(string)
			var owner string
			err := tx.QueryRowContext(q.ctx, "SELECT environment FROM aws_evs_host_names WHERE region=? AND host_name=?", q.region, strings.ToLower(host)).Scan(&owner)
			if err == nil {
				return evsValidation("Host name %s is already used by environment %s; host DNS hostnames must be unique across Amazon EVS environments.", host, owner)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		var stored any
		if hasName {
			stored = name
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_evs_environments(id,region,name,document,hosts,vlans,tags,created_ms,modified_ms,seq) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			id, q.region, stored, string(documentText), string(hostsText), string(vlansText), jsonMarshalTags(tags), now, now, seq)); err != nil {
			return err
		}
		for _, item := range hosts {
			host, _ := item.(map[string]any)["hostName"].(string)
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_evs_host_names(region,host_name,environment) VALUES(?,?,?)", q.region, strings.ToLower(host), id)); err != nil {
				return err
			}
		}
		env := evsEnvironment{ID: id, Document: document, CreatedMS: now, Modified: now}
		out, err = q.evsProject(map[string]any{"environment": q.evsDescribe(env, "CREATING", now)})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// evsDelete removes an environment at once. It has no host, VLAN or secret
// to tear down, so it is reported DELETED and is gone from later reads.
func (q *request) evsDelete(id string) (map[string]any, error) {
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		env, err := q.evsLoad(tx, id)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_evs_environments WHERE id=? AND region=?", id, q.region)); err != nil {
			return err
		}
		out, err = q.evsProject(map[string]any{"environment": q.evsDescribe(env, "DELETED", q.now().UnixMilli())})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// evsPageScope binds a token to the request members other than the page
// members, as the model asks for all other arguments unchanged.
func (q *request) evsPageScope() string {
	states := []string{}
	if list, ok := q.input["state"].([]any); ok {
		for _, state := range list {
			states = append(states, state.(string))
		}
	}
	sort.Strings(states)
	sum := sha256.Sum256([]byte(q.op.Name + "\x00" + q.region + "\x00" + q.principal + "\x00" + strings.Join(states, ",")))
	return hex.EncodeToString(sum[:8])
}

// evsToken is <scope><after><issued ms>, each part fixed-width hexadecimal.
func (q *request) evsToken(after int64) string {
	return q.evsPageScope() + fmt.Sprintf("%016x%016x", after, q.now().UnixMilli())
}

func (q *request) evsAfter(token string) (int64, error) {
	expired := &fault{kind: "missing", code: "InvalidToken", message: "The pagination token is not valid for this request or has expired (tokens expire after 24 hours)."}
	if len(token) != 48 || token[:16] != q.evsPageScope() {
		return 0, expired
	}
	after, err1 := strconv.ParseUint(token[16:32], 16, 63)
	issued, err2 := strconv.ParseUint(token[32:], 16, 63)
	if err1 != nil || err2 != nil || token[16:] != fmt.Sprintf("%016x%016x", after, issued) {
		return 0, expired
	}
	age := q.now().Sub(time.UnixMilli(int64(issued)))
	if age < 0 || age >= evsTokenLifetime {
		return 0, expired
	}
	return int64(after), nil
}

func (q *request) evsList() (map[string]any, error) {
	limit := evsDefaultPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["nextToken"].(string); ok {
		var err error
		if after, err = q.evsAfter(token); err != nil {
			return nil, err
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	// Every stored environment is CREATING; a state filter that omits it
	// matches nothing. An empty filter list filters nothing.
	if list, ok := q.input["state"].([]any); ok && len(list) > 0 {
		matches := false
		for _, state := range list {
			matches = matches || state == "CREATING"
		}
		if !matches {
			return q.evsProject(map[string]any{"environmentSummaries": []any{}})
		}
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT id,document,tags,created_ms,modified_ms,seq FROM aws_evs_environments WHERE region=? AND seq>? ORDER BY seq LIMIT ?", q.region, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	summaries := []any{}
	token := ""
	var last int64
	for rows.Next() {
		var env evsEnvironment
		var document, tags string
		var seq int64
		if err := rows.Scan(&env.ID, &document, &tags, &env.CreatedMS, &env.Modified, &seq); err != nil {
			return nil, err
		}
		if len(summaries) == limit {
			token = q.evsToken(last)
			break
		}
		if json.Unmarshal([]byte(document), &env.Document) != nil || env.Document == nil {
			return nil, errors.New("stored Amazon EVS environment is damaged")
		}
		summaries = append(summaries, q.evsSummary(env))
		last = seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"environmentSummaries": summaries}
	if token != "" {
		out["nextToken"] = token
	}
	return q.evsProject(out)
}

// evsTags serves the tag operations on an environment ARN. An ARN of another
// Region or account never names a stored environment of this request.
func (q *request) evsTags() (map[string]any, error) {
	arn, _ := q.input["resourceArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	match := evsEnvironmentARN.FindStringSubmatch(arn)
	// An ARN of another Region or account never names an environment of
	// this request, even when its ID matches one: the environment ID alone
	// would otherwise reach this Region's row under another Region's ARN.
	if match == nil || match[1] != q.region || match[2] != q.e.cfg.Account || !evsEnvironmentID.MatchString(match[3]) {
		return nil, evsNotFound(arn, "Resource "+arn+" was not found.")
	}
	id := match[3]
	if q.op.Name == "ListTagsForResource" {
		env, err := q.evsLoad(q.e.store.db, id)
		if err != nil {
			return nil, err
		}
		tags := map[string]any{}
		for key, value := range env.Tags {
			tags[key] = value
		}
		return q.evsProject(map[string]any{"tags": tags})
	}
	err := q.commit(func(tx *sql.Tx) error {
		env, err := q.evsLoad(tx, id)
		if err != nil {
			return err
		}
		if q.op.Name == "TagResource" {
			add, _ := q.input["tags"].(map[string]any)
			for key, value := range add {
				env.Tags[key] = value.(string)
			}
			if len(env.Tags) > evsMaxTags {
				return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("An Amazon EVS resource holds at most %d tags.", evsMaxTags)}
			}
		} else {
			keys, _ := q.input["tagKeys"].([]any)
			for _, key := range keys {
				delete(env.Tags, key.(string))
			}
		}
		return exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_evs_environments SET tags=? WHERE id=? AND region=?", jsonMarshalTags(env.Tags), id, q.region))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

var elasticVMware = &Service{
	Model: evsModel, Title: "Amazon Elastic VMware Service", IAMPrefix: "evs", Issues: []int{230},
	Ops: []Op{
		{Name: "CreateEnvironment", Kind: Native, Handle: (*request).evs, Check: evsCheckCreate},
		{Name: "GetEnvironment", Kind: Native, Handle: (*request).evs},
		{Name: "ListEnvironments", Kind: Native, Handle: (*request).evs},
		{Name: "DeleteEnvironment", Kind: Native, Handle: (*request).evs},
		{Name: "CreateEnvironmentHost", Kind: Native, Handle: (*request).evs, Check: evsCheckCreateHost},
		{Name: "ListEnvironmentHosts", Kind: Native, Handle: (*request).evs},
		{Name: "ListEnvironmentVlans", Kind: Native, Handle: (*request).evs},
		{Name: "TagResource", Kind: Native, Handle: (*request).evs, Check: evsCheckTags},
		{Name: "UntagResource", Kind: Native, Handle: (*request).evs},
		{Name: "ListTagsForResource", Kind: Native, Handle: (*request).evs},
	},
	Bounds: []string{
		"Environments are stored requests, not deployments: no DNS record is validated, no VLAN subnet, ESX host, Elastic IP association or Secrets Manager secret is created, and VMware Cloud Foundation is never deployed. Every environment therefore stays CREATING with a stateDetails that says so; environmentStatus, checks and credentials are never reported, because no check runs and no secret exists. The VPC, subnet, security groups, KMS key, key pairs, placement groups, Dedicated Hosts, route server peers and network ACL are checked for shape only, not against native EC2, KMS or VPC state, and the licence keys and Broadcom site ID are stored as given.",
		"ListEnvironmentHosts and ListEnvironmentVlans answer ValidationException for an existing environment, the documented answer for a list operation on an environment that is still initializing, and CreateEnvironmentHost answers ValidationException because a host can only be added after the environment is deployed; a missing environment is ResourceNotFoundException for the two lists and ValidationException for CreateEnvironmentHost, which models no other error. DeleteEnvironmentHost, AssociateEipToVlan and DisassociateEipFromVlan return UnknownOperationException with HTTP 501: they act on hosts and VLANs that the simulator never provisions. The Common Errors page gives UnknownOperationException HTTP 404; the simulator answers 501 for these bound-but-unserved operations and 400 for operation names the pinned model lacks. ValidationException carries reason (fieldValidationFailed for input, including an environment name or host name another environment of the Region already uses; other for state and quota refusals) and no fieldList; ResourceNotFoundException carries resourceId (the environment ID, or the ARN for tag operations) and resourceType environment, a value the simulator chose because AWS does not document it.",
		"CreateEnvironment follows the pinned model (botocore 1.41.6): every member it marks required, vcfVersion VCF-5.2.1 only and instanceType i4i.metal only, exactly 4 hosts, 1 licence and 2 route server peers. The current API reference also lists VCF-5.2.2, SELF_DEPLOYED and further instance types and makes most members optional; the pinned model refuses them. Documented rules enforced: each initial VLAN CIDR is IPv4 from /24 to /28 and the ten blocks do not overlap; isHcxPublic true needs hcxNetworkAclId and a /28 hcx block; dedicatedHostId and placementGroupId are not used together (also on CreateEnvironmentHost); environmentName starts with an alphanumeric character and is unique in the Region; the nine VCF appliance hostnames are unique (compared without case, as DNS names); host names are unique within the request and across the Region's environments (compared without case, as DNS names); at most 3 environments per Region (the documented default quota, which the simulator does not raise), refused with ValidationException, the only error CreateEnvironment models. termsAccepted false is stored as sent and licence key reuse is not refused (AWS reports reuse through the KEY_REUSE check, which does not run here). Not verified and accepted: a host name equal to a VCF appliance hostname, an empty host name (the model pattern admits it), and a VLAN CIDR with host bits set (overlap is computed on the masked network).",
		"DeleteEnvironment removes the environment at once and answers it with environmentState DELETED; nothing is retained, so a later read is ResourceNotFoundException and a DELETED state filter matches nothing. clientToken is accepted and has no effect, as the model documents. Tags: at most 200 per environment (TooManyTagsException documents more than 200 as the limit), refused with ServiceQuotaExceededException, which the reference names instead of the deprecated TooManyTagsException; tag keys follow the model pattern, and keys beginning with aws:, which the AWS tagging guide reserves for AWS use, are refused with ValidationException (in any letter case, a simulator choice). Tag operations refuse an ARN of another Region or account with ResourceNotFoundException after authorizing it as given. CreateEnvironment with tags also needs evs:TagResource on the new environment ARN.",
		"ListEnvironments returns environments in creation order (the order is not documented), 100 per page when maxResults is omitted (a simulator choice), and filters by state; an empty state list filters nothing. A nextToken is bound to the operation, Region, caller and state filter and expires after 24 hours of the engine clock, as the model documents; an altered or expired token answers the documented HTTP 400 InvalidToken error, which the model defines no shape for.",
	},
}
