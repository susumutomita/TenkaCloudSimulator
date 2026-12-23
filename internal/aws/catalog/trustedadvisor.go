package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

const taSchema = `
CREATE TABLE IF NOT EXISTS aws_ta_lifecycle(
	recommendation TEXT PRIMARY KEY,
	stage TEXT NOT NULL CHECK(stage IN ('pending_response','in_progress','dismissed','resolved')),
	reason TEXT CHECK(reason IS NULL OR length(reason) BETWEEN 10 AND 4096),
	reason_code TEXT CHECK(reason_code IS NULL OR reason_code IN ('non_critical_account','temporary_account','valid_business_case','other_methods_available','low_priority','not_applicable','other')),
	updated_ms INTEGER NOT NULL,
	resolved_ms INTEGER);
CREATE TABLE IF NOT EXISTS aws_ta_exclusions(
	recommendation TEXT NOT NULL,
	resource TEXT NOT NULL,
	excluded INTEGER NOT NULL CHECK(excluded IN (0,1)),
	updated_ms INTEGER NOT NULL,
	PRIMARY KEY(recommendation, resource));
`

const (
	taDefaultPage = 100 // the API reference states no default page size; the simulator's choice
	taBatchMax    = 25  // API reference and current Smithy model: at most 25 entries, each unique
	taNotFound    = "Exception that the requested resource has not been found"
)

// taEndpoints are the Regions with a Trusted Advisor API endpoint
// (https://docs.aws.amazon.com/general/latest/gr/trustedadvisor-pas.html).
var taEndpoints = []string{"us-east-1", "us-east-2", "us-west-2", "eu-west-1", "ap-northeast-2", "ap-southeast-2"}

// taTransitions are the lifecycle changes the Trusted Advisor Priority user
// guide documents as console actions: Acknowledge (pending_response to
// in_progress), Dismiss and Resolve (from an active recommendation) and
// Reopen (dismissed to in_progress). No other change is documented.
var taTransitions = map[string][]string{
	"pending_response": {"in_progress", "dismissed", "resolved"},
	"in_progress":      {"dismissed", "resolved"},
	"dismissed":        {"in_progress"},
	"resolved":         nil,
}

var trustedAdvisor = &Service{
	Model: "trustedadvisor", Title: "AWS Trusted Advisor", IAMPrefix: "trustedadvisor", Issues: []int{213}, Global: true,
	Ops: []Op{
		{Name: "ListChecks", Kind: Native, Handle: taHandle},
		{Name: "ListRecommendations", Kind: Native, Handle: taHandle},
		{Name: "GetRecommendation", Kind: Native, Handle: taHandle},
		{Name: "ListRecommendationResources", Kind: Native, Handle: taHandle},
		{Name: "UpdateRecommendationLifecycle", Kind: Native, Handle: taHandle},
		{Name: "BatchUpdateRecommendationResourceExclusion", Kind: Native, Handle: taHandle},
	},
	Bounds: []string{
		"There are two sources, and every result names its own. Authored: checks, recommendations and resources the operator writes in the JSON file named with --trustedadvisor-data-file; they are synthetic data, nothing is inspected for them. The file is validated whole at start-up (a bad file stops the start), is read once and cannot change while the process runs. Evaluated: two published checks the simulator applies to its own resources in the request that reads them, without the file too: HCP4007jGY (Security Groups - Specific Ports Unrestricted, over the EC2 security groups of every Region) and R365s2Qddf (Amazon S3 Bucket Versioning, over every bucket), with the criteria of the AWS Support User Guide (" + taDocs + "security-checks.html#security-groups-specific-ports-unrestricted and " + taDocs + "fault-tolerance-checks.html#amazon-s3-bucket-versioning). No other Trusted Advisor check runs. Neither kind is an AWS finding.",
		"Provenance: the metadata of every check and resource carries simulatorProvenance (operator-supplied data file, or evaluated by the simulator with the page of the criteria), and the ID of an evaluated recommendation, and so its ARN and its resources' ARNs, starts with simulator-evaluated-. The file is refused when it uses an evaluated check ID, that prefix or that metadata entry, and its recommendations can name only its own checks. The file holds check text in one language (en unless it says otherwise) and the evaluated checks are in en; ListChecks with a language no check has answers ValidationException.",
		"Evaluation: the security group check reports one resource for each inbound rule open to 0.0.0.0/0 and one ok resource for a group without such a rule: ok for port 25, 80, 443 or 465, error when the range contains port 20, 21, 22, 1433, 1434, 3306, 3389, 4333, 5432 or 5500, warning for any other port or range (AWS publishes the ports, not how it treats a range). The report column Association is not served. Native EC2 rules stay inside the VPC CIDR, so an open rule comes from a security group of a CloudFormation stack. The bucket check reports ok for enabled versioning and warning otherwise. The evaluation needs no permission of the caller on EC2 or S3; its lastUpdatedAt is the time of the request.",
		"What the simulator stores is what a caller authors: the lifecycle stage of a priority recommendation (UpdateRecommendationLifecycle) and the exclusion status of a standard recommendation's resources (BatchUpdateRecommendationResourceExclusion), in the team's own SQLite tables aws_ta_lifecycle and aws_ta_exclusions. Both survive a restart. Both are global, as the API reference says (\"eliminating the need to call the API in each AWS Region\"), so they are shared by the six Regions with a Trusted Advisor API endpoint (us-east-1, us-east-2, us-west-2, eu-west-1, ap-northeast-2, ap-southeast-2); a request signed for another Region answers HTTP 400 ValidationException. A stored stage or exclusion of a recommendation or resource that no longer exists is not shown and is removed by the next successful write; state of file recommendations is kept while no data file is loaded. Start-up writes no row.",
		"A recommendation's status and resourcesAggregates are derived from its included (not excluded) resources: error when one is error, else warning when one is warning, else ok. AWS does not document how exclusion affects them; this is the simulator's rule. lastUpdatedAt of a file recommendation or resource is the latest of its file time and the times the simulator stored a change to it. ListRecommendations filters combine with AND; afterLastUpdatedAt and beforeLastUpdatedAt are exclusive bounds (the API reference states no rule).",
		"UpdateRecommendationLifecycle answers HTTP 200 with an empty body and accepts only a priority recommendation; a standard one answers ValidationException (the API reference says the operation supports only prioritized recommendations but not which error it answers). The changes allowed are the console actions of the Trusted Advisor Priority user guide: pending_response to in_progress, dismissed or resolved; in_progress to dismissed or resolved; dismissed to in_progress (reopen). Any other change, including to the current stage, answers ConflictException. Dismissing needs updateReasonCode, the reason code other needs updateReason, and reopening needs updateReason, as the user guide asks for them in the console; the API rule is not documented. resolvedAt is the time of the change to resolved. updatedOnBehalfOf and updatedOnBehalfOfJobTitle are never returned because no Technical Account Manager exists.",
		"BatchUpdateRecommendationResourceExclusion accepts at most 25 entries per request and refuses more, and refuses an ARN given twice, with ValidationException: the API reference limits the list to 25 items and the current AWS Smithy model gives it 25 unique items, although the pinned botocore model allows 100. Each ARN the simulator cannot find, including one of another account, is returned in batchUpdateRecommendationResourceExclusionErrors with errorCode 404 and the message of the API reference's example; a resource of a priority recommendation, which the API reference says the operation does not support, is returned with errorCode 400 (the simulator's choice). The other entries are stored in the same transaction and take effect at once.",
		"Each operation checks only its own IAM action trustedadvisor:<Operation> on *, the resource the service authorization reference lists for these actions (none), before any lookup, so a denied caller learns nothing. The reference's operation list also names legacy actions (trustedadvisor:DescribeChecks, trustedadvisor:DescribeCheckSummaries, trustedadvisor:DescribeCheckItems and support:DescribeTrustedAdvisor*) for the read operations; whether they are needed in addition or instead is not documented, and the simulator does not evaluate them. The support plan requirement (Business Support+, Enterprise Support or Unified Operations) is not simulated. The organization operations (ListOrganizationRecommendations, GetOrganizationRecommendation, ListOrganizationRecommendationAccounts, ListOrganizationRecommendationResources, UpdateOrganizationRecommendationLifecycle) need an AWS Organizations organization with Trusted Advisor Priority and answer HTTP 501 UnknownOperationException. maxResults defaults to 100 (the simulator's choice) and a page token is bound to its operation, its filters, the loaded file and, for resources, the resources that exist.",
	},
}

// ---- views over the operator file ----

type taRecState struct {
	rec      *TrustedAdvisorRecommendation
	stage    string
	reason   string
	code     string
	resolved *time.Time
	updated  time.Time
	excluded map[string]bool
	touched  map[string]time.Time
}

func (q *request) taCheckARN(id string) string { return "arn:aws:trustedadvisor:::check/" + id }

func (q *request) taRecARN(id string) string {
	return "arn:aws:trustedadvisor::" + q.e.cfg.Account + ":recommendation/" + id
}

func (q *request) taResPrefix() string {
	return "arn:aws:trustedadvisor::" + q.e.cfg.Account + ":recommendation-resource/"
}

func (q *request) taResARN(rec, res string) string { return q.taResPrefix() + rec + "/" + res }

// taFind names the recommendation of an ARN, or nil.
func (q *request) taFind(states []*taRecState, arn any) *taRecState {
	text, _ := arn.(string)
	id, found := strings.CutPrefix(text, q.taRecARN(""))
	i := slices.IndexFunc(states, func(s *taRecState) bool { return found && s.rec.ID == id })
	if i < 0 {
		return nil
	}
	return states[i]
}

func taMissing() error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The recommendation does not exist."}
}

func taFileTime(text string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, text)
	return t.UTC().Truncate(time.Millisecond)
}

func taList(items []string) []any {
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, item)
	}
	return out
}

// taRecs lists the recommendations of the file and then the evaluated ones.
func (q *request) taRecs(tx *sql.Tx) ([]TrustedAdvisorRecommendation, error) {
	var recs []TrustedAdvisorRecommendation
	if q.e.taData != nil {
		recs = append(recs, q.e.taData.Recommendations...)
	}
	evaluated, err := q.taEvaluate(tx)
	return append(recs, evaluated...), err
}

// taStates gives each recommendation its stored lifecycle and exclusions, read
// in the transaction that listed them.
func (q *request) taStates(tx *sql.Tx, recs []TrustedAdvisorRecommendation) ([]*taRecState, error) {
	states, byID := make([]*taRecState, len(recs)), map[string]*taRecState{}
	for i := range recs {
		r := &recs[i]
		states[i] = &taRecState{rec: r, stage: r.LifecycleStage, updated: taFileTime(r.LastUpdatedAt), excluded: map[string]bool{}, touched: map[string]time.Time{}}
		byID[r.ID] = states[i]
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT recommendation, stage, reason, reason_code, updated_ms, resolved_ms FROM aws_ta_lifecycle")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, stage string
		var reason, code sql.NullString
		var updated int64
		var resolved sql.NullInt64
		if err := rows.Scan(&id, &stage, &reason, &code, &updated, &resolved); err != nil {
			return nil, err
		}
		s := byID[id]
		if s == nil || s.rec.Type != "priority" {
			continue
		}
		s.stage, s.reason, s.code = stage, reason.String, code.String
		if resolved.Valid {
			at := time.UnixMilli(resolved.Int64).UTC()
			s.resolved = &at
		}
		if at := time.UnixMilli(updated).UTC(); at.After(s.updated) {
			s.updated = at
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows2, err := tx.QueryContext(q.ctx, "SELECT recommendation, resource, excluded, updated_ms FROM aws_ta_exclusions")
	if err != nil {
		return nil, err
	}
	defer rows2.Close()
	for rows2.Next() {
		var rec, res string
		var excluded bool
		var updated int64
		if err := rows2.Scan(&rec, &res, &excluded, &updated); err != nil {
			return nil, err
		}
		s := byID[rec]
		if s == nil || s.rec.Type != "standard" || !slices.ContainsFunc(s.rec.Resources, func(r TrustedAdvisorResource) bool { return r.ID == res }) {
			continue
		}
		at := time.UnixMilli(updated).UTC()
		s.excluded[res], s.touched[res] = excluded, at
		if at.After(s.updated) {
			s.updated = at
		}
	}
	return states, rows2.Err()
}

// aggregate derives the status and counts from the included resources.
func (s *taRecState) aggregate() (string, map[string]any) {
	counts := map[string]int64{}
	for _, r := range s.rec.Resources {
		if !s.excluded[r.ID] {
			counts[r.Status]++
		}
	}
	status := "ok"
	if counts["error"] > 0 {
		status = "error"
	} else if counts["warning"] > 0 {
		status = "warning"
	}
	return status, map[string]any{"okCount": counts["ok"], "warningCount": counts["warning"], "errorCount": counts["error"]}
}

func (q *request) taRecView(s *taRecState, full bool) map[string]any {
	r := s.rec
	status, aggregates := s.aggregate()
	view := map[string]any{"arn": q.taRecARN(r.ID), "id": r.ID, "name": r.Name, "awsServices": taList(r.AwsServices),
		"pillars": taList(r.Pillars), "source": r.Source, "status": status, "type": r.Type,
		"resourcesAggregates": aggregates, "lastUpdatedAt": s.updated}
	if r.CheckID != "" {
		view["checkArn"] = q.taCheckARN(r.CheckID)
	}
	if c := r.CostOptimizing; c != nil {
		view["pillarSpecificAggregates"] = map[string]any{"costOptimizing": map[string]any{
			"estimatedMonthlySavings": c.EstimatedMonthlySavings, "estimatedPercentMonthlySavings": c.EstimatedPercentMonthlySavings}}
	}
	if r.Type == "priority" {
		view["lifecycleStage"] = s.stage
		if r.CreatedAt != "" {
			view["createdAt"] = taFileTime(r.CreatedAt)
		}
	}
	if !full {
		return view
	}
	view["description"] = r.Description
	if r.CreatedBy != "" {
		view["createdBy"] = r.CreatedBy
	}
	if s.reason != "" {
		view["updateReason"] = s.reason
	}
	if s.code != "" {
		view["updateReasonCode"] = s.code
	}
	if s.resolved != nil {
		view["resolvedAt"] = *s.resolved
	}
	return view
}

// ---- operations ----

// taHandle passes every result through the official output shape, so only
// modeled members leave and timestamps take their wire form.
func taHandle(q *request) (map[string]any, error) {
	out, err := q.taDispatch()
	if err != nil || q.official.Output == "" {
		return out, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	return projected.(map[string]any), nil
}

func (q *request) taDispatch() (map[string]any, error) {
	switch q.op.Name {
	case "UpdateRecommendationLifecycle":
		return q.taLifecycle()
	case "BatchUpdateRecommendationResourceExclusion":
		return q.taExclusions()
	}
	// Authorization comes before anything read from the operator file,
	// including the language it holds.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if q.op.Name == "ListChecks" {
		return q.taChecks()
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	recs, err := q.taRecs(tx)
	if err != nil {
		return nil, err
	}
	states, err := q.taStates(tx, recs)
	if err != nil {
		return nil, err
	}
	if q.op.Name == "ListRecommendations" {
		return q.taRecommendations(states)
	}
	s := q.taFind(states, q.input["recommendationIdentifier"])
	if s == nil {
		return nil, taMissing()
	}
	if q.op.Name == "GetRecommendation" {
		return map[string]any{"recommendation": q.taRecView(s, true)}, nil
	}
	return q.taResources(s)
}

// taChecksIn returns the checks whose text is in the language, the file's
// first; "" asks for every check. The evaluated checks are written in English.
func (q *request) taChecksIn(language string) ([]TrustedAdvisorCheck, error) {
	var checks, evaluated []TrustedAdvisorCheck
	var languages []string
	add := func(name string, more []TrustedAdvisorCheck) {
		languages = append(languages, name)
		if language == "" || language == name {
			checks = append(checks, more...)
		}
	}
	if d := q.e.taData; d != nil {
		add(d.Language, d.Checks)
	}
	if q.e.cfg.TrustedAdvisorFacts != nil {
		for _, rule := range taRules {
			evaluated = append(evaluated, rule.check)
		}
	}
	if evaluated != nil || languages == nil {
		add("en", evaluated)
	}
	if language != "" && !slices.Contains(languages, language) {
		return nil, spInvalid(fmt.Sprintf("The checks are available in %s only.", strings.Join(slices.Compact(languages), " and ")))
	}
	return checks, nil
}

func (q *request) taChecks() (map[string]any, error) {
	text := func(name string) string { value, _ := q.input[name].(string); return value }
	checks, err := q.taChecksIn(text("language"))
	if err != nil {
		return nil, err
	}
	service, pillar, source := text("awsService"), text("pillar"), text("source")
	items := []spItem{}
	for i, c := range checks {
		if (service == "" || slices.Contains(c.AwsServices, service)) && (pillar == "" || slices.Contains(c.Pillars, pillar)) && (source == "" || c.Source == source) {
			items = append(items, spItem{int64(i + 1), map[string]any{"arn": q.taCheckARN(c.ID), "id": c.ID, "name": c.Name,
				"description": c.Description, "awsServices": taList(c.AwsServices), "pillars": taList(c.Pillars),
				"source": c.Source, "metadata": taMarked(c.ID, c.Metadata)}})
		}
	}
	return q.taPage(items, "checkSummaries", "")
}

func (q *request) taRecommendations(states []*taRecState) (map[string]any, error) {
	text := func(name string) string { value, _ := q.input[name].(string); return value }
	after, hasAfter := q.input["afterLastUpdatedAt"].(time.Time)
	before, hasBefore := q.input["beforeLastUpdatedAt"].(time.Time)
	items := []spItem{}
	for i, s := range states {
		r := s.rec
		status, _ := s.aggregate()
		match := (text("awsService") == "" || slices.Contains(r.AwsServices, text("awsService"))) &&
			(text("checkIdentifier") == "" || r.CheckID != "" && q.taCheckARN(r.CheckID) == text("checkIdentifier")) &&
			(text("pillar") == "" || slices.Contains(r.Pillars, text("pillar"))) &&
			(text("source") == "" || r.Source == text("source")) &&
			(text("status") == "" || status == text("status")) &&
			(text("type") == "" || r.Type == text("type")) &&
			(!hasAfter || s.updated.After(after)) &&
			(!hasBefore || s.updated.Before(before))
		if match {
			items = append(items, spItem{int64(i + 1), q.taRecView(s, false)})
		}
	}
	return q.taPage(items, "recommendationSummaries", "")
}

func (q *request) taResources(s *taRecState) (map[string]any, error) {
	exclusion, _ := q.input["exclusionStatus"].(string)
	region, _ := q.input["regionCode"].(string)
	status, _ := q.input["status"].(string)
	items := []spItem{}
	listed := sha256.New()
	for i, res := range s.rec.Resources {
		listed.Write([]byte(res.ID + "\n"))
		state := "included"
		if s.excluded[res.ID] {
			state = "excluded"
		}
		if exclusion != "" && state != exclusion || region != "" && res.RegionCode != region || status != "" && res.Status != status {
			continue
		}
		updated := taFileTime(res.LastUpdatedAt)
		if at, ok := s.touched[res.ID]; ok && at.After(updated) {
			updated = at
		}
		items = append(items, spItem{int64(i + 1), map[string]any{"arn": q.taResARN(s.rec.ID, res.ID), "id": res.ID,
			"awsResourceId": res.AwsResourceID, "regionCode": res.RegionCode, "status": res.Status, "metadata": taMarked(s.rec.CheckID, res.Metadata),
			"recommendationArn": q.taRecARN(s.rec.ID), "exclusionStatus": state, "lastUpdatedAt": updated}})
	}
	return q.taPage(items, "recommendationResourceSummaries", hex.EncodeToString(listed.Sum(nil)))
}

// taPage pages items in their order. A token is bound to the operation, its
// filters, the loaded file and listed, which identifies a list that changes
// with the evaluated resources.
func (q *request) taPage(items []spItem, member, listed string) (map[string]any, error) {
	scope := fingerprint(q.input, "nextToken", "maxResults") + q.e.taDigest + listed
	limit := int64(taDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, "", scope); !valid {
			return nil, spInvalid("The next token does not match this request.")
		}
	}
	out, page := map[string]any{}, []any{}
	for _, item := range items {
		if item.seq <= after {
			continue
		}
		if int64(len(page)) == limit {
			out["nextToken"] = pageToken(q.op.Name, "", scope, after)
			break
		}
		page = append(page, item.value)
		after = item.seq
	}
	out[member] = page
	return out, nil
}

func (q *request) taLifecycle() (map[string]any, error) {
	stage, _ := q.input["lifecycleStage"].(string)
	reason, hasReason := q.input["updateReason"].(string)
	code, hasCode := q.input["updateReasonCode"].(string)
	switch {
	case stage == "dismissed" && !hasCode:
		return nil, spInvalid("Dismissing a recommendation needs updateReasonCode.")
	case code == "other" && !hasReason:
		return nil, spInvalid("The reason code other needs updateReason.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		recs, err := q.taRecs(tx)
		if err != nil {
			return err
		}
		states, err := q.taStates(tx, recs)
		if err != nil {
			return err
		}
		s := q.taFind(states, q.input["recommendationIdentifier"])
		if s == nil {
			return taMissing()
		}
		if s.rec.Type != "priority" {
			return spInvalid("UpdateRecommendationLifecycle supports only prioritized recommendations.")
		}
		current := s.stage
		if !slices.Contains(taTransitions[current], stage) {
			return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("A recommendation in stage %s cannot change to %s.", current, stage)}
		}
		if current == "dismissed" && !hasReason {
			return spInvalid("Reopening a dismissed recommendation needs updateReason.")
		}
		now := q.now()
		var resolved any
		if stage == "resolved" {
			resolved = now.UnixMilli()
		}
		var storedReason, storedCode any
		if hasReason {
			storedReason = reason
		}
		if hasCode {
			storedCode = code
		}
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_ta_lifecycle VALUES(?,?,?,?,?,?)
			ON CONFLICT(recommendation) DO UPDATE SET stage=excluded.stage, reason=excluded.reason, reason_code=excluded.reason_code,
			updated_ms=excluded.updated_ms, resolved_ms=excluded.resolved_ms`, s.rec.ID, stage, storedReason, storedCode, now.UnixMilli(), resolved); err != nil {
			return err
		}
		return q.taPrune(tx, recs)
	})
}

type taExclusion struct {
	arn      string
	excluded bool
}

func (q *request) taExclusions() (map[string]any, error) {
	entries, _ := q.input["recommendationResourceExclusions"].([]any)
	if len(entries) > taBatchMax {
		return nil, spInvalid(fmt.Sprintf("At most %d recommendation resource exclusions are supported per request.", taBatchMax))
	}
	var unique []taExclusion
	for _, entry := range entries {
		item, _ := entry.(map[string]any)
		arn, _ := item["arn"].(string)
		excluded, _ := item["isExcluded"].(bool)
		if slices.ContainsFunc(unique, func(e taExclusion) bool { return e.arn == arn }) {
			return nil, spInvalid("Each recommendation resource ARN may appear once per request.")
		}
		unique = append(unique, taExclusion{arn, excluded})
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	failures := []any{}
	err := q.commit(func(tx *sql.Tx) error {
		failures = failures[:0]
		// Stored state is not read: a damaged row does not refuse the batch.
		recs, err := q.taRecs(tx)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		stored := false
		for _, e := range unique {
			code, message := q.taExclusionTarget(recs, e.arn)
			if code != "" {
				failures = append(failures, map[string]any{"arn": e.arn, "errorCode": code, "errorMessage": message})
				continue
			}
			rec, res, _ := strings.Cut(strings.TrimPrefix(e.arn, q.taResPrefix()), "/")
			if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_ta_exclusions VALUES(?,?,?,?)
				ON CONFLICT(recommendation, resource) DO UPDATE SET excluded=excluded.excluded, updated_ms=excluded.updated_ms`, rec, res, e.excluded, now); err != nil {
				return err
			}
			stored = true
		}
		if !stored {
			// A batch whose entries were all refused wrote nothing, so it is
			// not the write that removes stale state.
			return nil
		}
		return q.taPrune(tx, recs)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"batchUpdateRecommendationResourceExclusionErrors": failures}, nil
}

// taExclusionTarget names the per-entry error of an ARN, or "" when the
// simulator can store its exclusion.
func (q *request) taExclusionTarget(recs []TrustedAdvisorRecommendation, arn string) (string, string) {
	rest, found := strings.CutPrefix(arn, q.taResPrefix())
	rec, res, _ := strings.Cut(rest, "/")
	for _, r := range recs {
		if !found || r.ID != rec || !slices.ContainsFunc(r.Resources, func(x TrustedAdvisorResource) bool { return x.ID == res }) {
			continue
		}
		if r.Type == "priority" {
			return "400", "This API currently doesn't support prioritized recommendation resources."
		}
		return "", ""
	}
	return "404", taNotFound
}

// taStale selects the rows that a list of identifiers does not name. The
// recommendation ID tells whether a row belongs to an evaluated or a file
// recommendation; the rows of a source this process does not have are kept,
// so a restart without the file erases nothing.
const taStale = " NOT IN (SELECT value FROM json_each(?)) AND CASE WHEN recommendation GLOB '" + taEvaluatedPrefix + "*' THEN ? ELSE ? END"

// taPrune removes stored state of recommendations and resources that no longer
// exist, so the tables stay bounded.
func (q *request) taPrune(tx *sql.Tx, recs []TrustedAdvisorRecommendation) error {
	ids, resources := []string{}, []string{}
	for _, r := range recs {
		ids = append(ids, r.ID)
		for _, res := range r.Resources {
			// Identifiers hold no slash, so the joined pair is unambiguous.
			resources = append(resources, r.ID+"/"+res.ID)
		}
	}
	// Lists of strings always encode.
	rawRecs, _ := json.Marshal(ids)
	rawResources, _ := json.Marshal(resources)
	evaluates, loaded := q.e.cfg.TrustedAdvisorFacts != nil, q.e.taData != nil
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ta_exclusions WHERE recommendation||'/'||resource"+taStale, string(rawResources), evaluates, loaded); err != nil {
		return err
	}
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ta_lifecycle WHERE recommendation"+taStale, string(rawRecs), evaluates, loaded)
	return err
}

// initTrustedAdvisor creates the service tables and keeps the validated
// operator data for reads. It writes no row.
func (e *Engine) initTrustedAdvisor() error {
	if e.cfg.TrustedAdvisor != nil {
		if err := e.cfg.TrustedAdvisor.validate(); err != nil {
			return fmt.Errorf("Trusted Advisor data: %w", err)
		}
		raw, _ := json.Marshal(e.cfg.TrustedAdvisor) // strings, string lists and maps, and finite numbers always encode
		sum := sha256.Sum256(raw)
		e.taData, e.taDigest = e.cfg.TrustedAdvisor, hex.EncodeToString(sum[:8])
	}
	_, err := e.store.db.Exec(taSchema)
	return err
}
