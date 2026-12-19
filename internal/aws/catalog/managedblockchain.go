package catalog

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Amazon Managed Blockchain control plane for Hyperledger Fabric: networks,
// their members, the peer nodes of each member, and the proposals, votes and
// invitations through which members join or leave (managedblockchain_proposal.go).
// Everything lives in SQLite tables. No ledger, peer, ordering service or certificate
// authority runs, so no transaction can exist; see docs/aws-managed-blockchain.md.
const mbService = "managedblockchain"

const mbSchema = `
CREATE TABLE IF NOT EXISTS aws_mb_networks(
 region TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 name TEXT NOT NULL, description TEXT, framework_version TEXT NOT NULL,
 edition TEXT NOT NULL CHECK(edition IN ('STARTER','STANDARD')),
 voting TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id));
CREATE TABLE IF NOT EXISTS aws_mb_members(
 region TEXT NOT NULL, id TEXT NOT NULL, network_id TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE,
 name TEXT NOT NULL, description TEXT, admin_username TEXT NOT NULL,
 logs TEXT, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,network_id) REFERENCES aws_mb_networks(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_mb_members_network ON aws_mb_members(region,network_id);
CREATE TABLE IF NOT EXISTS aws_mb_nodes(
 region TEXT NOT NULL, id TEXT NOT NULL, network_id TEXT NOT NULL, member_id TEXT NOT NULL,
 seq INTEGER NOT NULL UNIQUE, instance_type TEXT NOT NULL, availability_zone TEXT,
 state_db TEXT NOT NULL CHECK(state_db IN ('LevelDB','CouchDB')),
 logs TEXT, tags TEXT NOT NULL, created_ms INTEGER NOT NULL,
 PRIMARY KEY(region,id),
 FOREIGN KEY(region,member_id) REFERENCES aws_mb_members(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_mb_nodes_member ON aws_mb_nodes(region,member_id);`

const (
	// Documented: networks in which an account can have a member, per edition and Region.
	mbNetworksPerEdition = 6
	// Documented on the Managed Blockchain pricing page.
	mbStarterNodes, mbStandardNodes = 2, 3
	// Simulator choices: the model gives no default page size.
	mbNetworkPage, mbMemberPage, mbNodePage = 10, 20, 20
)

var (
	// The current Fabric guide documents version 2.2 only.
	mbFabricVersions = []string{"2.2"}
	// Standard Edition instance types of the Fabric guide.
	mbStandardTypes = []string{"bc.t3.small", "bc.t3.medium", "bc.t3.large", "bc.t3.xlarge",
		"bc.m5.large", "bc.m5.xlarge", "bc.m5.2xlarge", "bc.m5.4xlarge",
		"bc.c5.large", "bc.c5.xlarge", "bc.c5.2xlarge", "bc.c5.4xlarge"}
	mbIDAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
)

func mbFault(kind, code, format string, args ...any) error {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

func mbNewID(prefix string) (string, error) {
	b := make([]byte, 26)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = mbIDAlphabet[int(b[i])%len(mbIDAlphabet)]
	}
	return prefix + string(b), nil
}

func (q *request) mbNetworkARN(id string) string {
	return "arn:aws:managedblockchain:" + q.region + "::networks/" + id
}
func (q *request) mbMemberARN(id string) string {
	return "arn:aws:managedblockchain:" + q.region + ":" + q.e.cfg.Account + ":members/" + id
}
func (q *request) mbNodeARN(id string) string {
	return "arn:aws:managedblockchain:" + q.region + ":" + q.e.cfg.Account + ":nodes/" + id
}

// mbAuthorizeAny evaluates the same action against every ARN the service
// reference lists for it: an explicit denial on any of them wins, otherwise
// one allowance is enough.
func (q *request) mbAuthorizeAny(arns ...string) error {
	action := mbService + ":" + q.op.action()
	allowed := false
	for _, arn := range arns {
		decision, err := q.e.cfg.Authorize(q.ctx, q.principal, action, arn)
		if err != nil {
			return err
		}
		switch decision {
		case "allowed":
			allowed = true
		case "implicitDeny":
		default:
			return q.checkDecision(decision)
		}
	}
	if allowed {
		return q.checkDecision("allowed")
	}
	return q.checkDecision("implicitDeny")
}

func mbNotFound(kind, id string) error {
	return mbFault("notfound", "", "The %s %s does not exist.", kind, id)
}

func (q *request) mbTags(member string) (map[string]string, error) {
	tags := map[string]string{}
	raw, _ := q.input[member].(map[string]any)
	for k, v := range raw {
		tags[k], _ = v.(string)
	}
	if len(tags) > maxTagsPerResource {
		return nil, mbFault("tags", "", "At most %d tags are supported per resource.", maxTagsPerResource)
	}
	return tags, nil
}

// mbOperation serves every bound Managed Blockchain operation except the
// accessor operations, which stay generic.
func mbOperation(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "CreateNetwork":
		out, err = q.mbCreateNetwork()
	case "GetNetwork":
		out, err = q.mbGetNetwork()
	case "ListNetworks":
		out, err = q.mbListNetworks()
	case "GetMember":
		out, err = q.mbGetMember()
	case "ListMembers":
		out, err = q.mbListMembers()
	case "UpdateMember":
		out, err = q.mbUpdateMember()
	case "DeleteMember":
		out, err = q.mbDeleteMember()
	case "CreateNode", "GetNode", "ListNodes", "UpdateNode", "DeleteNode":
		out, err = q.mbNodeOperation()
	case "CreateMember":
		out, err = q.mbCreateMember()
	case "CreateProposal":
		out, err = q.mbCreateProposal()
	case "GetProposal":
		out, err = q.mbGetProposal()
	case "ListProposals":
		out, err = q.mbListProposals()
	case "ListProposalVotes":
		out, err = q.mbListProposalVotes()
	case "VoteOnProposal":
		out, err = q.mbVoteOnProposal()
	case "ListInvitations":
		out, err = q.mbListInvitations()
	case "RejectInvitation":
		out, err = q.mbRejectInvitation()
	default:
		err = errors.New("unbound Managed Blockchain operation")
	}
	if err != nil {
		return nil, err
	}
	return q.mbProject(out)
}

// mbProject passes the result through the official output shape so only
// modeled members leave and timestamps take the wire form.
func (q *request) mbProject(out map[string]any) (map[string]any, error) {
	raw, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	var normalized map[string]any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Managed Blockchain output")
	}
	return value.(map[string]any), nil
}

func mbTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func mbDecodeObject(text sql.NullString) map[string]any {
	if !text.Valid || text.String == "" {
		return nil
	}
	var v map[string]any
	if json.Unmarshal([]byte(text.String), &v) != nil {
		return nil
	}
	return v
}

func mbEncode(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func mbTagsOf(text string) map[string]any {
	out := map[string]any{}
	_ = json.Unmarshal([]byte(text), &out)
	return out
}

// ----- idempotency (ClientRequestToken) -----

func (q *request) mbReplay(tx *sql.Tx) (string, bool, error) {
	token, _ := q.input["ClientRequestToken"].(string)
	if token == "" {
		return "", false, nil
	}
	var previous, ids string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		mbService, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &ids)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if previous != q.mbFingerprint() {
		return "", false, &fault{kind: "mismatch", message: "The client request token was already used with different parameters."}
	}
	return ids, true, nil
}

func (q *request) mbRemember(tx *sql.Tx, ids string) error {
	token, _ := q.input["ClientRequestToken"].(string)
	if token == "" {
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
		return &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		mbService, q.region, q.op.Name, token, q.mbFingerprint(), ids, q.now().Unix()))
}

// ----- networks -----

func (q *request) mbCreateNetwork() (map[string]any, error) {
	if framework, _ := q.input["Framework"].(string); framework != "HYPERLEDGER_FABRIC" {
		return nil, invalid("Only Hyperledger Fabric networks can be created; Ethereum networks are public and not simulated.")
	}
	version, _ := q.input["FrameworkVersion"].(string)
	if !slices.Contains(mbFabricVersions, version) {
		return nil, invalid("FrameworkVersion must be one of %s.", strings.Join(mbFabricVersions, ", "))
	}
	edition, _ := lookupPath(q.input, "FrameworkConfiguration.Fabric.Edition").(string)
	if edition == "" {
		return nil, invalid("FrameworkConfiguration.Fabric.Edition is required.")
	}
	member, _ := q.input["MemberConfiguration"].(map[string]any)
	username, _ := lookupPath(member, "FrameworkConfiguration.Fabric.AdminUsername").(string)
	if username == "" {
		return nil, invalid("MemberConfiguration.FrameworkConfiguration.Fabric is required for a Hyperledger Fabric network.")
	}
	if err := mbValidateMember(member); err != nil {
		return nil, err
	}
	if key, _ := member["KmsKeyArn"].(string); key != "" {
		return nil, invalid("Customer managed KMS keys are not supported: no data is encrypted at rest. Omit KmsKeyArn.")
	}
	if err := mbValidatePolicy(q.input["VotingPolicy"]); err != nil {
		return nil, err
	}
	networkTags, err := q.mbTags("Tags")
	if err != nil {
		return nil, err
	}
	memberTags := map[string]string{}
	if raw, ok := member["Tags"].(map[string]any); ok {
		for k, v := range raw {
			memberTags[k], _ = v.(string)
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	networkID, err := mbNewID("n-")
	if err != nil {
		return nil, err
	}
	memberID, err := mbNewID("m-")
	if err != nil {
		return nil, err
	}
	// A create request that carries tags must also be allowed to tag the new resource.
	if len(networkTags) > 0 {
		if err := q.authorizeAction(mbService+":TagResource", q.mbNetworkARN(networkID)); err != nil {
			return nil, err
		}
	}
	if len(memberTags) > 0 {
		if err := q.authorizeAction(mbService+":TagResource", q.mbMemberARN(memberID)); err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if ids, replay, err := q.mbReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			n, m, _ := strings.Cut(ids, "/")
			var one int
			if err := tx.QueryRow("SELECT 1 FROM aws_mb_members WHERE region=? AND id=? AND network_id=?", q.region, m, n).Scan(&one); errors.Is(err, sql.ErrNoRows) {
				return &fault{kind: "conflict", message: "The network created with this client request token no longer exists."}
			} else if err != nil {
				return err
			}
			out = map[string]any{"NetworkId": n, "MemberId": m}
			return nil
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_mb_networks WHERE region=? AND edition=?", q.region, edition).Scan(&count); err != nil {
			return err
		}
		if count >= mbNetworksPerEdition {
			return mbFault("limit", "ResourceLimitExceededException", "An account can have a member in at most %d %s networks per Region.", mbNetworksPerEdition, edition)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		memberSeq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		var description any
		if d, ok := q.input["Description"].(string); ok {
			description = d
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_mb_networks VALUES(?,?,?,?,?,?,?,?,?,?)", q.region, networkID, seq, q.input["Name"], description, version, edition, mbEncode(q.input["VotingPolicy"]), mbEncode(networkTags), now)); err != nil {
			return err
		}
		var memberDescription, logs any
		if d, ok := member["Description"].(string); ok {
			memberDescription = d
		}
		if l, ok := member["LogPublishingConfiguration"]; ok {
			logs = mbEncode(l)
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_mb_members VALUES(?,?,?,?,?,?,?,?,?,?)", q.region, memberID, networkID, memberSeq, member["Name"], memberDescription, username, logs, mbEncode(memberTags), now)); err != nil {
			return err
		}
		if err := q.mbRemember(tx, networkID+"/"+memberID); err != nil {
			return err
		}
		out = map[string]any{"NetworkId": networkID, "MemberId": memberID}
		return nil
	})
	return out, err
}

type mbNetwork struct {
	ID, Name, Version, Edition, Voting, Tags string
	Description                              sql.NullString
	Seq, Created                             int64
}

const mbNetworkColumns = "id,name,description,framework_version,edition,voting,tags,created_ms,seq"

func mbScanNetwork(s scanner) (mbNetwork, error) {
	var n mbNetwork
	err := s.Scan(&n.ID, &n.Name, &n.Description, &n.Version, &n.Edition, &n.Voting, &n.Tags, &n.Created, &n.Seq)
	return n, err
}

func (q *request) mbNetwork(db querier, id string) (mbNetwork, error) {
	n, err := mbScanNetwork(db.QueryRow("SELECT "+mbNetworkColumns+" FROM aws_mb_networks WHERE region=? AND id=?", q.region, id))
	if errors.Is(err, sql.ErrNoRows) {
		return n, mbNotFound("network", id)
	}
	return n, err
}

func (q *request) mbNetworkSummary(n mbNetwork) map[string]any {
	out := map[string]any{"Id": n.ID, "Name": n.Name, "Framework": "HYPERLEDGER_FABRIC", "FrameworkVersion": n.Version,
		"Status": "AVAILABLE", "CreationDate": mbTime(n.Created), "Arn": q.mbNetworkARN(n.ID)}
	if n.Description.Valid {
		out["Description"] = n.Description.String
	}
	return out
}

func (q *request) mbGetNetwork() (map[string]any, error) {
	id, _ := q.input["NetworkId"].(string)
	if err := q.authorize(q.mbNetworkARN(id)); err != nil {
		return nil, err
	}
	n, err := q.mbNetwork(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	doc := q.mbNetworkSummary(n)
	var voting map[string]any
	_ = json.Unmarshal([]byte(n.Voting), &voting)
	doc["VotingPolicy"] = voting
	doc["FrameworkAttributes"] = map[string]any{"Fabric": map[string]any{"Edition": n.Edition}}
	doc["Tags"] = mbTagsOf(n.Tags)
	return map[string]any{"Network": doc}, nil
}

// mbPage reads one page of a list. query selects rows after the cursor in
// sequence order and takes (after, limit+1) as its last two arguments.
func (q *request) mbPage(scope string, size int, query string, args []any, build func(*sql.Rows) (any, int64, error)) ([]any, string, error) {
	limit := size
	if v, ok := q.input["MaxResults"]; ok {
		n, _ := Number(v)
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, "", &fault{kind: "token", message: "The NextToken is not valid for this request."}
		}
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, query, append(args, after, limit+1)...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var items []any
	var seqs []int64
	for rows.Next() {
		item, seq, err := build(rows)
		if err != nil {
			return nil, "", err
		}
		items, seqs = append(items, item), append(seqs, seq)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	token := ""
	if len(items) > limit {
		items = items[:limit]
		token = pageToken(q.op.Name, q.region, scope, seqs[limit-1])
	}
	if items == nil {
		items = []any{}
	}
	return items, token, nil
}

func (q *request) mbListNetworks() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	name, _ := q.input["Name"].(string)
	framework, _ := q.input["Framework"].(string)
	status, _ := q.input["Status"].(string)
	scope := mbEncode([]string{name, framework, status})
	query := "SELECT " + mbNetworkColumns + " FROM aws_mb_networks WHERE region=? AND (?='' OR name=?) AND (?='' OR ?='HYPERLEDGER_FABRIC') AND (?='' OR ?='AVAILABLE') AND seq>? ORDER BY seq LIMIT ?"
	items, token, err := q.mbPage(scope, mbNetworkPage, query, []any{q.region, name, name, framework, framework, status, status},
		func(rows *sql.Rows) (any, int64, error) {
			n, err := mbScanNetwork(rows)
			return q.mbNetworkSummary(n), n.Seq, err
		})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"Networks": items}
	if token != "" {
		out["NextToken"] = token
	}
	return out, nil
}

var mbMemberName = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)

// mbValidateMember applies the member name and password patterns of the
// official model. Both use look-ahead assertions that Go regular expressions
// cannot express, so they are written out here.
func mbValidateMember(member map[string]any) error {
	name, _ := member["Name"].(string)
	if !mbMemberName.MatchString(name) || strings.HasPrefix(name, "-") || name[0] >= '0' && name[0] <= '9' ||
		strings.HasSuffix(name, "-") || strings.Contains(name, "--") {
		return invalid("The member name must use letters, digits and single hyphens, start with a letter and not end with a hyphen.")
	}
	password, _ := lookupPath(member, "FrameworkConfiguration.Fabric.AdminPassword").(string)
	var lower, upper, digit bool
	for _, c := range password {
		switch {
		case c >= 'a' && c <= 'z':
			lower = true
		case c >= 'A' && c <= 'Z':
			upper = true
		case c >= '0' && c <= '9':
			digit = true
		case c <= ' ' || c == 0x7f || strings.ContainsRune(`@'\"/`, c):
			return invalid("The administrator password cannot contain spaces, quotation marks, slashes or @.")
		}
	}
	if password != "" && !(lower && upper && digit) {
		return invalid("The administrator password needs a lowercase letter, an uppercase letter and a digit.")
	}
	return nil
}

// mbFingerprint identifies a create request for replay. The administrator
// password is left out: it is never stored, so it must not persist as a hash.
func (q *request) mbFingerprint() string {
	raw, _ := json.Marshal(q.input)
	var clone map[string]any
	_ = json.Unmarshal(raw, &clone)
	if fabric, ok := lookupPath(clone, "MemberConfiguration.FrameworkConfiguration.Fabric").(map[string]any); ok {
		delete(fabric, "AdminPassword")
	}
	return fingerprint(clone, "ClientRequestToken")
}

// relaxManagedBlockchainARNPattern lets an ARN with an empty account segment
// through the shared ArnString pattern: network and proposal ARNs have one
// (arn:aws:managedblockchain:<region>::networks/<id>) but the model's
// pattern needs five non-empty segments.
func relaxManagedBlockchainARNPattern(model *Model) {
	if shape := model.Shapes["ArnString"]; shape != nil && shape.Pattern == `^arn:.+:.+:.+:.+:.+` {
		shape.Pattern = `^arn:.+:.+:.+:.*:.+`
	}
}
