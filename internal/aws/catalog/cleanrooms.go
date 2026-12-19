package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// AWS Clean Rooms: collaborations with their invited members, the caller's
// memberships, configured tables with one aggregation analysis rule, their
// associations with a membership and protected SQL queries that run inside
// the StartProtectedQuery request over local S3 data described by a Glue
// table. See docs/aws-clean-rooms.md for every limit.
const crService = "cleanrooms"

// Collaborations, configured tables, memberships and configured table
// associations are rows of aws_catalog_resources, so the generic tag
// operations serve them and rows of the previous release keep loading. Members,
// analysis rules and protected queries live in these tables and go with the
// resource they belong to.
const crSchema = `
CREATE TABLE IF NOT EXISTS aws_cleanrooms_members(
 collaboration TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 account TEXT NOT NULL, ord INTEGER NOT NULL, display_name TEXT NOT NULL,
 abilities TEXT NOT NULL, payment TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('INVITED','ACTIVE')), membership TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 PRIMARY KEY(collaboration, account), UNIQUE(collaboration, ord));
CREATE TABLE IF NOT EXISTS aws_cleanrooms_rules(
 configured_table TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 type TEXT NOT NULL CHECK(type='AGGREGATION'), policy TEXT NOT NULL,
 created_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS aws_cleanrooms_queries(
 id TEXT PRIMARY KEY, membership TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 seq INTEGER NOT NULL UNIQUE, status TEXT NOT NULL CHECK(status IN ('SUCCESS','FAILED')),
 document TEXT NOT NULL, created_ms INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_cleanrooms_queries_membership ON aws_cleanrooms_queries(membership, seq);`

const (
	// Documented quotas (AWS General Reference, AWS Clean Rooms endpoints and quotas).
	crInvitedMembers   = 10
	crMemberships      = 500
	crCollaborations   = 500
	crConfiguredTables = 250
	crAssociations     = 100
	crAllowedColumns   = 100
	crRuleBytes        = 100 << 10
	// The TagMap maximum of the official model.
	crTagLimit = 200
	// Simulator choices: the model leaves the default page size to the service.
	crDefaultPage = 50
	// Simulator choice: stored protected queries per membership.
	crQueriesPerMembership = 1000
)

var crAbilities = []string{"CAN_QUERY", "CAN_RECEIVE_RESULTS", "CAN_RUN_JOB"}

func crFault(kind, code, format string, args ...any) error {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}
func crInvalid(format string, args ...any) error {
	return crFault("validation", "ValidationException", format, args...)
}
func crConflict(format string, args ...any) error {
	return crFault("conflict", "ConflictException", format, args...)
}
func crMissing(format string, args ...any) error {
	return crFault("notfound", "ResourceNotFoundException", format, args...)
}
func crQuota(format string, args ...any) error {
	return crFault("limit", "ServiceQuotaExceededException", format, args...)
}

// crText applies the official DisplayName, CollaborationName and description
// patterns, which use a look-ahead Go cannot compile: no value made only of
// white space, and only tab, U+0020-U+D7FF, U+E000-U+FFFD and supplementary
// characters (plus CR and LF where newlines is set).
func crText(member, value string, newlines, nonBlank bool) error {
	if nonBlank && strings.TrimFunc(value, unicode.IsSpace) == "" {
		return crInvalid("%s must not be empty or only white space.", member)
	}
	for _, r := range value {
		ok := r == '\t' || r >= 0x20 && r <= 0xD7FF || r >= 0xE000 && r <= 0xFFFD || r >= 0x10000 && r <= unicode.MaxRune
		if newlines && (r == '\r' || r == '\n') {
			ok = true
		}
		if !ok {
			return crInvalid("%s contains a character the official pattern does not allow.", member)
		}
	}
	return nil
}

// crBucket applies the bucket pattern of ProtectedQueryS3OutputConfiguration,
// which uses a look-ahead: dot-separated labels of lowercase letters, digits
// and inner hyphens, and not an IPv4-like dotted number.
func crBucket(name string) error {
	if len(name) < 3 || len(name) > 63 {
		return crInvalid("The result bucket name must have 3 to 63 characters.")
	}
	numeric := true
	for _, label := range strings.Split(name, ".") {
		if label == "" || label[0] == '-' || label[len(label)-1] == '-' {
			return crInvalid("The result bucket name %q does not match the official pattern.", name)
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return crInvalid("The result bucket name %q does not match the official pattern.", name)
			}
			if c < '0' || c > '9' {
				numeric = false
			}
		}
	}
	if numeric && strings.Contains(name, ".") {
		return crInvalid("The result bucket name %q must not look like an IP address.", name)
	}
	return nil
}

func (q *request) crARN(kind, id string) string {
	return "arn:aws:cleanrooms:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}
func (q *request) crAssociationARN(membership, id string) string {
	return q.crARN("membership", membership) + "/configuredtableassociation/" + id
}

// crAuthorizeAll evaluates the operation's action on every listed resource; a
// denial of any of them refuses the request.
func (q *request) crAuthorizeAll(arns ...string) error {
	for _, arn := range arns {
		if err := q.authorize(arn); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) crTagsOnCreate(arn string) (map[string]string, error) {
	tags := map[string]string{}
	raw, _ := q.input["tags"].(map[string]any)
	for k, v := range raw {
		tags[k], _ = v.(string)
	}
	if len(tags) > crTagLimit {
		return nil, &fault{kind: "tags", code: "ValidationException", message: fmt.Sprintf("At most %d tags are supported per resource.", crTagLimit)}
	}
	if err := crTagKeys(q.input); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction(crService+":TagResource", arn); err != nil {
			return nil, err
		}
	}
	return tags, nil
}

func (q *request) crPassRole(role string) error {
	if role == "" {
		return nil
	}
	return q.authorizeAction("iam:PassRole", role)
}

// crProject passes a result through the official output shape so only
// modeled members leave and timestamps take the wire form.
func (q *request) crProject(out map[string]any) (map[string]any, error) {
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
		return nil, errors.New("invalid Clean Rooms output")
	}
	return value.(map[string]any), nil
}

func (q *request) crStamp() string { return q.now().Format(time.RFC3339Nano) }

func crJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func crStrings(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// crReadTx opens a read transaction so a read that joins rows sees one state.
func (q *request) crReadTx() (*sql.Tx, error) {
	return q.e.store.db.BeginTx(q.ctx, nil)
}

// crPage returns one page of items ordered by seq. A token is bound to the
// operation, Region and scope.
func (q *request) crPage(scope string, items []any, seqs []int64, descending bool) ([]any, string, error) {
	limit := crDefaultPage
	if v, ok := q.input["maxResults"]; ok {
		n, _ := Number(v)
		limit = int(n)
	}
	start := 0
	if token, ok := q.input["nextToken"].(string); ok {
		after, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid {
			return nil, "", crInvalid("The nextToken is not valid for this request.")
		}
		start = len(seqs)
		for i, s := range seqs {
			if descending && s < after || !descending && s > after {
				start = i
				break
			}
		}
	}
	end := min(start+limit, len(items))
	page := items[start:end]
	token := ""
	if end < len(items) {
		token = pageToken(q.op.Name, q.region, scope, seqs[end-1])
	}
	if page == nil {
		page = []any{}
	}
	return page, token, nil
}

// ----- collaborations and members -----

type crMember struct {
	Account, Name, Status, Membership string
	Abilities                         []string
	Payment                           map[string]any
	Ord, Created, Updated             int64
}

func crScanMember(s scanner) (crMember, error) {
	var m crMember
	var abilities, payment string
	if err := s.Scan(&m.Account, &m.Ord, &m.Name, &abilities, &payment, &m.Status, &m.Membership, &m.Created, &m.Updated); err != nil {
		return m, err
	}
	if json.Unmarshal([]byte(abilities), &m.Abilities) != nil || json.Unmarshal([]byte(payment), &m.Payment) != nil {
		return m, errors.New("clean rooms member row is corrupt; preserved for explicit repair")
	}
	return m, nil
}

const crMemberColumns = "account,ord,display_name,abilities,payment,status,membership,created_ms,updated_ms"

func crMembers(db querier, collaboration string) ([]crMember, error) {
	rows, err := db.Query("SELECT "+crMemberColumns+" FROM aws_cleanrooms_members WHERE collaboration=? ORDER BY ord", collaboration)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []crMember
	for rows.Next() {
		m, err := crScanMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// crPayment validates a member's payment configuration: machine learning
// payment is refused because no ML workload runs.
func crPayment(member string, raw any) (map[string]any, error) {
	payment, ok := raw.(map[string]any)
	if !ok {
		return nil, nil
	}
	if _, ml := payment["machineLearning"]; ml {
		return nil, crInvalid("%s.machineLearning is not supported: Clean Rooms ML workloads are not simulated.", member)
	}
	return payment, nil
}

func crResponsible(payment map[string]any, part string) (bool, bool) {
	section, ok := payment[part].(map[string]any)
	if !ok {
		return false, false
	}
	value, ok := section["isResponsible"].(bool)
	return value, ok
}

func crCreateCollaboration(q *request) (map[string]any, error) {
	for _, member := range []string{"creatorMLMemberAbilities", "dataEncryptionMetadata"} {
		if _, ok := q.input[member]; ok {
			return nil, crInvalid("%s is not supported by the simulator.", member)
		}
	}
	if q.input["analyticsEngine"] == "CLEAN_ROOMS_SQL" {
		return nil, crInvalid("The CLEAN_ROOMS_SQL analytics engine is no longer available after July 16, 2025; use SPARK.")
	}
	name, _ := q.input["name"].(string)
	creatorName, _ := q.input["creatorDisplayName"].(string)
	description, _ := q.input["description"].(string)
	if err := crText("name", name, false, true); err != nil {
		return nil, err
	}
	if err := crText("creatorDisplayName", creatorName, false, true); err != nil {
		return nil, err
	}
	if err := crText("description", description, true, true); err != nil {
		return nil, err
	}
	creatorPayment, err := crPayment("creatorPaymentConfiguration", q.input["creatorPaymentConfiguration"])
	if err != nil {
		return nil, err
	}
	membersIn, _ := q.input["members"].([]any)
	if len(membersIn) > crInvitedMembers {
		return nil, crQuota("A collaboration can invite at most %d members.", crInvitedMembers)
	}
	members := []crMember{{Account: q.e.cfg.Account, Name: creatorName, Abilities: crStrings(q.input["creatorMemberAbilities"]), Payment: creatorPayment, Status: "INVITED"}}
	seen := map[string]bool{q.e.cfg.Account: true}
	for i, raw := range membersIn {
		spec, _ := raw.(map[string]any)
		account, _ := spec["accountId"].(string)
		if seen[account] {
			return nil, crInvalid("members[%d].accountId %s repeats the creator or another member.", i, account)
		}
		seen[account] = true
		if _, ml := spec["mlMemberAbilities"]; ml {
			return nil, crInvalid("members[%d].mlMemberAbilities is not supported by the simulator.", i)
		}
		display, _ := spec["displayName"].(string)
		if err := crText(fmt.Sprintf("members[%d].displayName", i), display, false, true); err != nil {
			return nil, err
		}
		payment, err := crPayment(fmt.Sprintf("members[%d].paymentConfiguration", i), spec["paymentConfiguration"])
		if err != nil {
			return nil, err
		}
		members = append(members, crMember{Account: account, Name: display, Abilities: crStrings(spec["memberAbilities"]), Payment: payment, Status: "INVITED", Ord: int64(i + 1)})
	}
	payers := 0
	for _, m := range members {
		for _, ability := range m.Abilities {
			if !slices.Contains(crAbilities, ability) {
				return nil, crInvalid("Unknown member ability %s.", ability)
			}
		}
		if yes, _ := crResponsible(m.Payment, "queryCompute"); yes {
			payers++
		}
	}
	if payers > 1 {
		return nil, crInvalid("Only one member can be responsible for query compute costs.")
	}
	for i := range members {
		if members[i].Payment == nil {
			// Documented default: when no payer is named, the member who can
			// query pays for query compute.
			members[i].Payment = map[string]any{"queryCompute": map[string]any{"isResponsible": payers == 0 && slices.Contains(members[i].Abilities, "CAN_QUERY")}}
		}
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	arn := q.crARN("collaboration", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tags, err := q.crTagsOnCreate(arn)
	if err != nil {
		return nil, err
	}
	stamp := q.crStamp()
	doc := map[string]any{"id": id, "arn": arn, "name": name, "description": description, "creatorAccountId": q.e.cfg.Account,
		"creatorDisplayName": creatorName, "createTime": stamp, "updateTime": stamp, "memberStatus": "INVITED", "queryLogStatus": q.input["queryLogStatus"]}
	for _, member := range []string{"jobLogStatus", "analyticsEngine", "allowedResultRegions"} {
		if v, ok := q.input[member]; ok {
			doc[member] = v
		}
	}
	if v, ok := q.input["autoApprovedChangeRequestTypes"]; ok {
		doc["autoApprovedChangeTypes"] = v
	}
	r := row{Service: crService, Region: q.region, Kind: "collaboration", ID: id, Name: name, ARN: arn, Document: doc, Tags: tags}
	err = q.commit(func(tx *sql.Tx) error {
		if err := insertNewResource(tx, q.b.spec.resource("collaboration"), &r, nil); err != nil {
			return err
		}
		now := q.now().UnixMilli()
		for _, m := range members {
			if err := exactlyOne(tx.Exec("INSERT INTO aws_cleanrooms_members("+crMemberColumns+",collaboration) VALUES(?,?,?,?,?,?,?,?,?,?)",
				m.Account, m.Ord, m.Name, crJSON(m.Abilities), crJSON(m.Payment), m.Status, "", now, now, arn)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.crProject(map[string]any{"collaboration": doc})
}

// crCollaboration resolves a collaboration of this Region by its ID only.
func (q *request) crCollaboration(db querier, id string) (row, error) {
	return findBy(db, crService, q.region, "collaboration", "", id, "id")
}

func crDeleteCollaboration(q *request) (map[string]any, error) {
	id, _ := q.input["collaborationIdentifier"].(string)
	if err := q.authorize(q.crARN("collaboration", id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		c, err := q.crCollaboration(tx, id)
		if errors.Is(err, sql.ErrNoRows) {
			// DeleteCollaboration models no not-found exception.
			return crInvalid("The collaboration %s does not exist.", id)
		}
		if err != nil {
			return err
		}
		memberships, err := list(tx, crService, q.region, "membership", "")
		if err != nil {
			return err
		}
		if err := deleteRow(tx, c); err != nil {
			return err
		}
		for _, m := range memberships {
			if m.Document["collaborationId"] != id {
				continue
			}
			m.Document["status"] = "COLLABORATION_DELETED"
			m.Document["updateTime"] = q.crStamp()
			if err := updateRow(tx, m); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func crListMembers(q *request) (map[string]any, error) {
	id, _ := q.input["collaborationIdentifier"].(string)
	if err := q.authorize(q.crARN("collaboration", id)); err != nil {
		return nil, err
	}
	tx, err := q.crReadTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	c, err := q.crCollaboration(tx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, crMissing("The collaboration %s does not exist.", id)
	}
	if err != nil {
		return nil, err
	}
	members, err := crMembers(tx, c.ARN)
	if err != nil {
		return nil, err
	}
	if len(members) == 0 {
		// A collaboration stored by the previous release has no member rows
		// and no recorded creator abilities: report the creator as stored.
		status, _ := c.Document["memberStatus"].(string)
		name, _ := c.Document["creatorDisplayName"].(string)
		members = []crMember{{Account: q.e.cfg.Account, Name: name, Status: status, Abilities: []string{},
			Payment: map[string]any{"queryCompute": map[string]any{"isResponsible": false}}}}
	}
	var items []any
	var seqs []int64
	for _, m := range members {
		item := map[string]any{"accountId": m.Account, "status": m.Status, "displayName": m.Name, "abilities": m.Abilities,
			"paymentConfiguration": m.Payment, "createTime": c.Document["createTime"], "updateTime": c.Document["updateTime"]}
		if m.Created != 0 {
			item["createTime"] = mbTime(m.Created)
			item["updateTime"] = mbTime(m.Updated)
		}
		if m.Membership != "" {
			item["membershipArn"] = m.Membership
			item["membershipId"] = m.Membership[strings.LastIndex(m.Membership, "/")+1:]
		}
		items, seqs = append(items, item), append(seqs, m.Ord+1)
	}
	page, token, err := q.crPage(c.ARN, items, seqs, false)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"memberSummaries": page}
	if token != "" {
		out["nextToken"] = token
	}
	return q.crProject(out)
}

// ----- memberships -----

// crResultConfiguration validates a protected query result configuration:
// only an S3 output in CSV is written.
func crResultConfiguration(member string, raw any) (map[string]any, error) {
	config, ok := raw.(map[string]any)
	if !ok {
		return nil, nil
	}
	output, _ := config["outputConfiguration"].(map[string]any)
	for key := range output {
		if key != "s3" {
			return nil, crInvalid("%s.outputConfiguration.%s is not supported: only an S3 output is written.", member, key)
		}
	}
	s3, ok := output["s3"].(map[string]any)
	if !ok {
		return nil, crInvalid("%s.outputConfiguration.s3 is required.", member)
	}
	if s3["resultFormat"] != "CSV" {
		return nil, crInvalid("%s: only the CSV result format is written; PARQUET is not supported.", member)
	}
	bucket, _ := s3["bucket"].(string)
	if err := crBucket(bucket); err != nil {
		return nil, err
	}
	return config, nil
}

func (q *request) crMembershipOutput(tx querier, m row) map[string]any {
	doc := map[string]any{}
	for k, v := range m.Document {
		doc[k] = v
	}
	if id, _ := doc["collaborationId"].(string); id != "" {
		if c, err := q.crCollaboration(tx, id); err == nil {
			doc["collaborationName"] = c.Document["name"]
		}
	}
	return doc
}

func crCreateMembership(q *request) (map[string]any, error) {
	if _, ok := q.input["defaultJobResultConfiguration"]; ok {
		return nil, crInvalid("defaultJobResultConfiguration is not supported: protected jobs are not simulated.")
	}
	result, err := crResultConfiguration("defaultResultConfiguration", q.input["defaultResultConfiguration"])
	if err != nil {
		return nil, err
	}
	payment, err := crPayment("paymentConfiguration", q.input["paymentConfiguration"])
	if err != nil {
		return nil, err
	}
	collaborationID, _ := q.input["collaborationIdentifier"].(string)
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	arn := q.crARN("membership", id)
	if err := q.crAuthorizeAll(q.crARN("collaboration", collaborationID), arn); err != nil {
		return nil, err
	}
	role, _ := lookupPath(q.input, "defaultResultConfiguration.roleArn").(string)
	if err := q.crPassRole(role); err != nil {
		return nil, err
	}
	tags, err := q.crTagsOnCreate(arn)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		c, err := q.crCollaboration(tx, collaborationID)
		if errors.Is(err, sql.ErrNoRows) {
			return crMissing("The collaboration %s does not exist.", collaborationID)
		}
		if err != nil {
			return err
		}
		m, err := crScanMember(tx.QueryRow("SELECT "+crMemberColumns+" FROM aws_cleanrooms_members WHERE collaboration=? AND account=?", c.ARN, q.e.cfg.Account))
		if errors.Is(err, sql.ErrNoRows) {
			return crInvalid("The collaboration %s was stored by an earlier simulator release without its member abilities; create a new collaboration to join it.", collaborationID)
		}
		if err != nil {
			return err
		}
		if m.Status == "ACTIVE" {
			return crConflict("This account already has a membership in collaboration %s.", collaborationID)
		}
		configured, _ := crResponsible(m.Payment, "queryCompute")
		accepted, given := crResponsible(payment, "queryCompute")
		if configured && !slices.Contains(m.Abilities, "CAN_QUERY") && !given {
			return crInvalid("paymentConfiguration is required: the collaboration creator configured this member to pay for query compute.")
		}
		if given && accepted != configured {
			return crInvalid("paymentConfiguration.queryCompute.isResponsible must be %t, as the collaboration creator configured.", configured)
		}
		jobConfigured, _ := crResponsible(m.Payment, "jobCompute")
		if job, ok := crResponsible(payment, "jobCompute"); ok && job != jobConfigured {
			return crInvalid("paymentConfiguration.jobCompute.isResponsible must be %t, as the collaboration creator configured.", jobConfigured)
		}
		if payment == nil {
			payment = map[string]any{"queryCompute": map[string]any{"isResponsible": configured}}
		}
		if result != nil && !slices.Contains(m.Abilities, "CAN_RECEIVE_RESULTS") {
			return crInvalid("defaultResultConfiguration needs the CAN_RECEIVE_RESULTS member ability.")
		}
		stamp := q.crStamp()
		doc = map[string]any{"id": id, "arn": arn, "collaborationArn": c.ARN, "collaborationId": c.ID,
			"collaborationCreatorAccountId": c.Document["creatorAccountId"], "collaborationCreatorDisplayName": c.Document["creatorDisplayName"],
			"collaborationName": c.Document["name"], "createTime": stamp, "updateTime": stamp, "status": "ACTIVE",
			"memberAbilities": m.Abilities, "queryLogStatus": q.input["queryLogStatus"], "paymentConfiguration": payment}
		if v, ok := q.input["jobLogStatus"]; ok {
			doc["jobLogStatus"] = v
		}
		if result != nil {
			doc["defaultResultConfiguration"] = result
		}
		r := row{Service: crService, Region: q.region, Kind: "membership", ID: id, Name: id, ARN: arn, Document: doc, Tags: tags}
		if err := insertNewResource(tx, q.b.spec.resource("membership"), &r, nil); err != nil {
			return err
		}
		now := q.now().UnixMilli()
		if err := exactlyOne(tx.Exec("UPDATE aws_cleanrooms_members SET status='ACTIVE', membership=?, updated_ms=? WHERE collaboration=? AND account=? AND status='INVITED'", arn, now, c.ARN, q.e.cfg.Account)); err != nil {
			return err
		}
		c.Document["memberStatus"] = "ACTIVE"
		c.Document["membershipId"] = id
		c.Document["membershipArn"] = arn
		return updateRow(tx, c)
	})
	if err != nil {
		return nil, err
	}
	return q.crProject(map[string]any{"membership": doc})
}

// crMembership resolves a membership of this Region by its ID only.
func (q *request) crMembership(db querier, id string) (row, error) {
	m, err := findBy(db, crService, q.region, "membership", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return m, crMissing("The membership %s does not exist.", id)
	}
	return m, err
}

func crGetMembership(q *request) (map[string]any, error) {
	id, _ := q.input["membershipIdentifier"].(string)
	if err := q.authorize(q.crARN("membership", id)); err != nil {
		return nil, err
	}
	tx, err := q.crReadTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	m, err := q.crMembership(tx, id)
	if err != nil {
		return nil, err
	}
	return q.crProject(map[string]any{"membership": q.crMembershipOutput(tx, m)})
}

func crListMemberships(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	status, _ := q.input["status"].(string)
	tx, err := q.crReadTx()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := list(tx, crService, q.region, "membership", "")
	if err != nil {
		return nil, err
	}
	var items []any
	var seqs []int64
	for _, m := range rows {
		if status != "" && m.Document["status"] != status {
			continue
		}
		items, seqs = append(items, q.crMembershipOutput(tx, m)), append(seqs, m.Seq)
	}
	page, token, err := q.crPage(status, items, seqs, false)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"membershipSummaries": page}
	if token != "" {
		out["nextToken"] = token
	}
	return q.crProject(out)
}

func crUpdateMembership(q *request) (map[string]any, error) {
	if _, ok := q.input["defaultJobResultConfiguration"]; ok {
		return nil, crInvalid("defaultJobResultConfiguration is not supported: protected jobs are not simulated.")
	}
	result, err := crResultConfiguration("defaultResultConfiguration", q.input["defaultResultConfiguration"])
	if err != nil {
		return nil, err
	}
	id, _ := q.input["membershipIdentifier"].(string)
	if err := q.authorize(q.crARN("membership", id)); err != nil {
		return nil, err
	}
	role, _ := lookupPath(q.input, "defaultResultConfiguration.roleArn").(string)
	if err := q.crPassRole(role); err != nil {
		return nil, err
	}
	var doc map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		m, err := q.crMembership(tx, id)
		if err != nil {
			return err
		}
		if m.Document["status"] != "ACTIVE" {
			return crConflict("The membership %s is %v and cannot be updated.", id, m.Document["status"])
		}
		if result != nil {
			if !slices.Contains(crStrings(m.Document["memberAbilities"]), "CAN_RECEIVE_RESULTS") {
				return crInvalid("defaultResultConfiguration needs the CAN_RECEIVE_RESULTS member ability.")
			}
			m.Document["defaultResultConfiguration"] = result
		}
		for _, member := range []string{"queryLogStatus", "jobLogStatus"} {
			if v, ok := q.input[member]; ok {
				m.Document[member] = v
			}
		}
		m.Document["updateTime"] = q.crStamp()
		if err := updateRow(tx, m); err != nil {
			return err
		}
		doc = q.crMembershipOutput(tx, m)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.crProject(map[string]any{"membership": doc})
}

func crDeleteMembership(q *request) (map[string]any, error) {
	id, _ := q.input["membershipIdentifier"].(string)
	if err := q.authorize(q.crARN("membership", id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		m, err := q.crMembership(tx, id)
		if err != nil {
			return err
		}
		collaborationID, _ := m.Document["collaborationId"].(string)
		if _, err := q.crCollaboration(tx, collaborationID); err == nil {
			return crConflict("The collaboration creator cannot leave collaboration %s; delete the collaboration first.", collaborationID)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		n, err := countKind(tx, crService, q.region, "configuredTableAssociation", m.ID)
		if err != nil {
			return err
		}
		if n > 0 {
			return crConflict("The membership %s still has %d configured table associations; delete them first.", id, n)
		}
		return deleteRow(tx, m)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// crTagKeys refuses tag keys with the aws: prefix, in any letter case, which
// AWS reserves for its own tags.
func crTagKeys(input map[string]any) error {
	tags, _ := input["tags"].(map[string]any)
	for key := range tags {
		if strings.HasPrefix(strings.ToLower(key), "aws:") {
			return crInvalid("Tag key %q uses the reserved prefix aws:.", key)
		}
	}
	return nil
}

// crCollaborationCheck validates the members of CreateCollaboration and
// UpdateCollaboration that the official shape cannot.
func crCollaborationCheck(input map[string]any) error {
	if input["analyticsEngine"] == "CLEAN_ROOMS_SQL" {
		return crInvalid("The CLEAN_ROOMS_SQL analytics engine is no longer available after July 16, 2025; use SPARK.")
	}
	for _, member := range []string{"name", "description"} {
		if v, ok := input[member].(string); ok {
			if err := crText(member, v, member == "description", true); err != nil {
				return err
			}
		}
	}
	return nil
}
