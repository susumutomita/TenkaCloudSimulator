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
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Amazon Elastic VMware Service (evs). With vcfVersion SELF_DEPLOYED, AWS
// provisions only the VLAN subnets, which the simulator's EC2 store can hold:
// such an environment is CREATED (evs_selfdeployed.go). With a VCF version, AWS
// also provisions bare-metal ESX hosts and deploys VMware Cloud Foundation over
// several hours. The simulator does none of that, so such an environment stays
// CREATING, and the operations on its hosts and VLANs answer the documented
// ValidationException for an environment that is still initializing.
// docs/aws-evs.md lists every rule, where it comes from and which rules could
// not be checked.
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
	// Reported for every environment with a VCF version: nothing is deployed.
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
	// Hosts and Vlans are the outputs that a SELF_DEPLOYED environment stores.
	// The other environments store the hosts and VLANs of their request.
	Hosts, Vlans []any
}

func (env evsEnvironment) selfDeployed() bool { return env.Document["vcfVersion"] == evsSelfDeployed }

// state is derived, so that a row of an earlier version keeps its meaning.
func (env evsEnvironment) state() string {
	if env.selfDeployed() {
		return "CREATED"
	}
	return "CREATING"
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
	if err := evsCheckMode(input); err != nil {
		return err
	}
	// VcfHostnames: "Each hostname must be unique" (compared without case,
	// as DNS names are).
	appliances, _ := input["vcfHostnames"].(map[string]any)
	used := map[string]string{}
	for _, member := range evsAppliances {
		name, given := appliances[member].(string)
		if !given {
			break // SELF_DEPLOYED names no appliances
		}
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
		if input["vcfVersion"] == evsSelfDeployed && slices.Contains([]string{"vMotion", "vSan", "vTep"}, member) && prefix.Bits() != prefixes[0].Bits() {
			return evsValidation("initialVlans.%s.cidr %s must have the size of initialVlans.vmkManagement.cidr.", member, text)
		}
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

func evsNewID() string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return "env-" + string(b)
}

// evsLoad reads one environment of the request's Region by its ID.
func (q *request) evsLoad(db evsQuerier, id string) (evsEnvironment, error) {
	env := evsEnvironment{ID: id}
	var document, tags, hosts, vlans string
	err := db.QueryRowContext(q.ctx, "SELECT document,tags,hosts,vlans,created_ms,modified_ms FROM aws_evs_environments WHERE id=? AND region=?", id, q.region).
		Scan(&document, &tags, &hosts, &vlans, &env.CreatedMS, &env.Modified)
	if errors.Is(err, sql.ErrNoRows) {
		return env, evsNotFound(id, "Environment "+id+" was not found.")
	}
	if err != nil {
		return env, err
	}
	if json.Unmarshal([]byte(document), &env.Document) != nil || env.Document == nil || json.Unmarshal([]byte(tags), &env.Tags) != nil || env.Tags == nil ||
		env.selfDeployed() && (json.Unmarshal([]byte(hosts), &env.Hosts) != nil || json.Unmarshal([]byte(vlans), &env.Vlans) != nil) {
		return env, errors.New("stored Amazon EVS environment is damaged")
	}
	return env, nil
}

// evsDescribe is the Environment of a stored environment in a given state.
func (q *request) evsDescribe(env evsEnvironment, state string, modified int64) map[string]any {
	out := map[string]any{"environmentId": env.ID, "environmentArn": q.evsARN(env.ID), "environmentState": state,
		"stateDetails": evsStateDetails, "createdAt": evsTime(env.CreatedMS), "modifiedAt": evsTime(modified)}
	if env.selfDeployed() {
		out["stateDetails"], out["environmentStatus"] = evsSelfDeployedDetails, "UNKNOWN"
	}
	for _, member := range evsEchoed {
		if value, ok := env.Document[member]; ok {
			out[member] = value
		}
	}
	return out
}

func (q *request) evsSummary(env evsEnvironment) map[string]any {
	out := map[string]any{"environmentId": env.ID, "environmentArn": q.evsARN(env.ID), "environmentState": env.state(),
		"createdAt": evsTime(env.CreatedMS), "modifiedAt": evsTime(env.Modified)}
	if env.selfDeployed() {
		out["environmentStatus"] = "UNKNOWN"
	}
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
		return q.evsProject(map[string]any{"environment": q.evsDescribe(env, env.state(), env.Modified)})
	case "DeleteEnvironment":
		return q.evsDelete(id)
	case "CreateEnvironmentHost":
		return q.evsCreateHost(id)
	case "DeleteEnvironmentHost":
		return q.evsDeleteHost(id)
	default: // ListEnvironmentHosts, ListEnvironmentVlans
		return q.evsListParts(id)
	}
}

func (q *request) evsCreate() (map[string]any, error) {
	id := evsNewID()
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
	if q.input["vcfVersion"] == evsSelfDeployed {
		if err := q.evsAuthorizeSubnets(); err != nil {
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
	env := evsEnvironment{ID: id, Document: document}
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
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		env.CreatedMS, env.Modified = now, now
		hosts, vlans := q.input["hosts"], q.input["initialVlans"]
		if env.selfDeployed() {
			if err := q.evsVPCFree(tx); err != nil {
				return err
			}
			if vlans, err = q.evsProvideVlans(tx, env); err != nil {
				return err
			}
			hosts = []any{}
		}
		hostsText, _ := json.Marshal(hosts)
		vlansText, _ := json.Marshal(vlans)
		var stored any
		if hasName {
			stored = name
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_evs_environments(id,region,name,document,hosts,vlans,tags,created_ms,modified_ms,seq) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			id, q.region, stored, string(documentText), string(hostsText), string(vlansText), jsonMarshalTags(tags), now, now, seq)); err != nil {
			return err
		}
		for _, item := range hosts.([]any) {
			host, _ := item.(map[string]any)["hostName"].(string)
			if err := q.evsTakeHostName(tx, id, host); err != nil {
				return err
			}
		}
		out, err = q.evsProject(map[string]any{"environment": q.evsDescribe(env, "CREATING", now)})
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// evsTakeHostName keeps a host name unique in the Region.
func (q *request) evsTakeHostName(tx *sql.Tx, id, host string) error {
	var owner string
	err := tx.QueryRowContext(q.ctx, "SELECT environment FROM aws_evs_host_names WHERE region=? AND host_name=?", q.region, strings.ToLower(host)).Scan(&owner)
	if err == nil {
		return evsValidation("Host name %s is already used by environment %s; host DNS hostnames must be unique across Amazon EVS environments.", host, owner)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_evs_host_names(region,host_name,environment) VALUES(?,?,?)", q.region, strings.ToLower(host), id))
}

// evsDelete removes an environment at once, with the VLAN subnets that it made,
// so it is reported DELETED and is gone from later reads.
func (q *request) evsDelete(id string) (map[string]any, error) {
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		env, err := q.evsLoad(tx, id)
		if err != nil {
			return err
		}
		if env.selfDeployed() {
			if err := q.evsReleaseVlans(tx, env); err != nil {
				return err
			}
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
	scope := q.op.Name + "\x00" + q.region + "\x00" + q.principal + "\x00" + strings.Join(states, ",")
	if id, ok := q.input["environmentId"].(string); ok {
		scope += "\x00" + id
	}
	sum := sha256.Sum256([]byte(scope))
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

// evsPage reads the size of a page and the position after which it begins.
func (q *request) evsPage() (limit int, after int64, err error) {
	limit = evsDefaultPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	if token, ok := q.input["nextToken"].(string); ok {
		after, err = q.evsAfter(token)
	}
	return limit, after, err
}

func (q *request) evsList() (map[string]any, error) {
	limit, after, err := q.evsPage()
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	// An empty filter list filters nothing.
	states, _ := q.input["state"].([]any)
	wants := func(state string) bool { return len(states) == 0 || slices.Contains(states, any(state)) }
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT id,document,tags,created_ms,modified_ms,seq FROM aws_evs_environments
		WHERE region=? AND seq>? AND iif(coalesce(json_extract(document,'$.vcfVersion'),'')=?,?,?) ORDER BY seq LIMIT ?`,
		q.region, after, evsSelfDeployed, wants("CREATED"), wants("CREATING"), limit+1)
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
		{Name: "DeleteEnvironmentHost", Kind: Native, Handle: (*request).evs},
		{Name: "ListEnvironmentHosts", Kind: Native, Handle: (*request).evs},
		{Name: "ListEnvironmentVlans", Kind: Native, Handle: (*request).evs},
		{Name: "TagResource", Kind: Native, Handle: (*request).evs, Check: evsCheckTags},
		{Name: "UntagResource", Kind: Native, Handle: (*request).evs},
		{Name: "ListTagsForResource", Kind: Native, Handle: (*request).evs},
	},
	Bounds: []string{
		"With vcfVersion SELF_DEPLOYED an environment is CREATED: its ten VLAN subnets are created in the simulator's Amazon EC2 in the same transaction, in the Availability Zone of the service access subnet. The VPC, subnet and security groups must exist and be managed by EC2, and the CIDR blocks must be inside the VPC and free. While the environment exists, EC2 refuses to delete what it uses; DeleteEnvironment deletes the VLAN subnets with their route table associations and is refused while the environment has hosts. A VPC has at most one self-deployed environment. environmentStatus is UNKNOWN, because there is no connector. isHcxPublic true and hcxNetworkAclId are refused, because there is no public block of VPC IPAM. The VLAN IDs 10 to 100 and the use of the initialVlans member names as functionName are simulator choices.",
		"The simulator has no EC2 bare-metal instances, so no ESX host and no VMware software ever runs. CreateEnvironmentHost on a self-deployed environment records the host as CREATE_FAILED with a stateDetails that says so and without an instance, address or network interface; esxVersion is checked for its length only. The default quota of 5 hosts counts none of them; at most 20 are kept per environment (a simulator choice), and each must be deleted before the environment, as documented. KMS keys, key pairs, placement groups and Dedicated Hosts are checked for shape only.",
		"With VCF-5.2.1 or VCF-5.2.2 an environment is a stored request, not a deployment: no DNS record is validated, nothing is created, and it stays CREATING with a stateDetails that says so. Its VPC, subnet, security groups, route server peers and network ACL are checked for shape only, and the licence keys and Broadcom site ID are stored as given. The host and VLAN operations answer ValidationException for it, the documented answer for an environment that is still initializing. An environment that an earlier version of the simulator stored is of this kind.",
		"AssociateEipToVlan, DisassociateEipFromVlan, the connector, entitlement and account settings operations, GetVersions and GetDepotUrl return UnknownOperationException with HTTP 501. ValidationException carries reason (fieldValidationFailed for input, including an environment name or host name another environment of the Region already uses; other for state, quota and EC2 refusals) and no fieldList; ResourceNotFoundException carries resourceId and resourceType environment or host, values the simulator chose because AWS does not document them.",
		"Documented rules enforced on CreateEnvironment: each initial VLAN CIDR is IPv4 from /24 to /28 and the ten blocks do not overlap; isHcxPublic true needs hcxNetworkAclId and a /28 hcx block; environmentName starts with an alphanumeric character and is unique in the Region; at most 3 environments per Region (the default quota). SELF_DEPLOYED refuses licenseInfo, hosts, vcfHostnames, siteId and connectivityInfo and needs vMotion, vSan and vTep of the size of vmkManagement. A VCF version needs those members, exactly 4 hosts of i4i.metal, i7i.metal-24xl or i7i.metal-48xl, 1 licence and 2 route server peers, and unique appliance hostnames. dedicatedHostId and placementGroupId are not used together, and host names are unique across the Region's environments (compared without case, as DNS names). Not verified and accepted: termsAccepted false, a reused licence key, a host name equal to a VCF appliance hostname, an empty host name, a VLAN CIDR with host bits set (the masked network counts), and an environment with a VCF version in a VPC that has another one. The minimum size /22 of the VPC is not checked.",
		"DeleteEnvironment and DeleteEnvironmentHost remove at once and answer DELETED; nothing is retained, so a later read is ResourceNotFoundException and a DELETED state filter matches nothing. clientToken is accepted and has no effect, as the model documents. Tags: at most 200 per environment, refused with ServiceQuotaExceededException; keys beginning with aws: are refused with ValidationException (in any letter case, a simulator choice). Tag operations refuse an ARN of another Region or account with ResourceNotFoundException after authorizing it as given. CreateEnvironment with tags also needs evs:TagResource on the new environment ARN. CreateEnvironment with SELF_DEPLOYED also needs ec2:CreateSubnet on the VPC and on subnet/*, as the policy example of the user guide does; the service authorization reference does not list it, so this is a simulator choice of the narrower reading. No other ec2 permission is needed. The VLAN subnets don't get the tag AmazonEVSManaged, for whose presence the policy example of the user guide tests with the condition operator Null; the simulator's IAM does not support that operator, so the example can't be used as it is. Condition keys such as aws:RequestTag are not evaluated.",
		"The lists return creation order (not documented), 100 per page when maxResults is omitted (a simulator choice), and ListEnvironments filters by state; an empty state list filters nothing. A nextToken is bound to the operation, Region, caller, environment and state filter and expires after 24 hours of the engine clock, as the model documents; an altered or expired token answers the documented HTTP 400 InvalidToken error, which the model defines no shape for.",
	},
}
