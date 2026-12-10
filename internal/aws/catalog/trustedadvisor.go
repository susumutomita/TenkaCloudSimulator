package catalog

import (
	"context"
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
		"Trusted Advisor checks, recommendations and resource findings are produced by AWS from a real account and no operation lets a caller author them, so the simulator has none of its own: they come only from a JSON file the operator names with --trustedadvisor-data-file, and every check, recommendation and resource in it is operator-supplied synthetic data, not an AWS finding. The simulator does not inspect any resource, local or remote, and runs no check. The file is validated whole at start-up (a bad file stops the start), is read once and cannot change while the process runs. Without the file ListChecks and ListRecommendations return empty lists and every recommendation identifier answers ResourceNotFoundException. The file holds check text in one language (en unless it says otherwise); ListChecks with another language answers ValidationException.",
		"What the simulator stores is what a caller authors: the lifecycle stage of a priority recommendation (UpdateRecommendationLifecycle) and the exclusion status of a standard recommendation's resources (BatchUpdateRecommendationResourceExclusion), in the team's own SQLite tables aws_ta_lifecycle and aws_ta_exclusions. Both survive a restart. Both are global, as the API reference says (\"eliminating the need to call the API in each AWS Region\"), so they are shared by the six Regions with a Trusted Advisor API endpoint (us-east-1, us-east-2, us-west-2, eu-west-1, ap-northeast-2, ap-southeast-2); a request signed for another Region answers HTTP 400 ValidationException. A stored stage or exclusion of a recommendation or resource that the loaded file no longer lists is not shown and is removed by the next successful write while a data file is loaded; without a data file nothing stored is shown and nothing is removed. Start-up writes no row.",
		"A recommendation's status and resourcesAggregates are derived from its included (not excluded) resources: error when one is error, else warning when one is warning, else ok. AWS does not document how exclusion affects them; this is the simulator's rule. lastUpdatedAt of a recommendation or resource is the latest of its file time and the times the simulator stored a change to it. ListRecommendations filters combine with AND; afterLastUpdatedAt and beforeLastUpdatedAt are exclusive bounds (the API reference states no rule).",
		"UpdateRecommendationLifecycle answers HTTP 200 with an empty body and accepts only a priority recommendation; a standard one answers ValidationException (the API reference says the operation supports only prioritized recommendations but not which error it answers). The changes allowed are the console actions of the Trusted Advisor Priority user guide: pending_response to in_progress, dismissed or resolved; in_progress to dismissed or resolved; dismissed to in_progress (reopen). Any other change, including to the current stage, answers ConflictException. Dismissing needs updateReasonCode, the reason code other needs updateReason, and reopening needs updateReason, as the user guide asks for them in the console; the API rule is not documented. resolvedAt is the time of the change to resolved. updatedOnBehalfOf and updatedOnBehalfOfJobTitle are never returned because no Technical Account Manager exists.",
		"BatchUpdateRecommendationResourceExclusion accepts at most 25 entries per request and refuses more, and refuses an ARN given twice, with ValidationException: the API reference limits the list to 25 items and the current AWS Smithy model gives it 25 unique items, although the pinned botocore model allows 100. Each ARN the simulator cannot find, including one of another account, is returned in batchUpdateRecommendationResourceExclusionErrors with errorCode 404 and the message of the API reference's example; a resource of a priority recommendation, which the API reference says the operation does not support, is returned with errorCode 400 (the simulator's choice). The other entries are stored in the same transaction and take effect at once.",
		"Each operation checks only its own IAM action trustedadvisor:<Operation> on *, the resource the service authorization reference lists for these actions (none), before any lookup, so a denied caller learns nothing. The reference's operation list also names legacy actions (trustedadvisor:DescribeChecks, trustedadvisor:DescribeCheckSummaries, trustedadvisor:DescribeCheckItems and support:DescribeTrustedAdvisor*) for the read operations; whether they are needed in addition or instead is not documented, and the simulator does not evaluate them. The support plan requirement (Business Support+, Enterprise Support or Unified Operations) is not simulated. The organization operations (ListOrganizationRecommendations, GetOrganizationRecommendation, ListOrganizationRecommendationAccounts, ListOrganizationRecommendationResources, UpdateOrganizationRecommendationLifecycle) need an AWS Organizations organization with Trusted Advisor Priority and answer HTTP 501 UnknownOperationException. maxResults defaults to 100 (the simulator's choice) and a page token is bound to its operation, its filters and the loaded file.",
	},
}

// ---- views over the operator file ----

// taQuerier is the store or a write transaction.
type taQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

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

func (q *request) taRecommendation(arn string) *TrustedAdvisorRecommendation {
	id, found := strings.CutPrefix(arn, q.taRecARN(""))
	if !found || q.e.taData == nil {
		return nil
	}
	for i := range q.e.taData.Recommendations {
		if q.e.taData.Recommendations[i].ID == id {
			return &q.e.taData.Recommendations[i]
		}
	}
	return nil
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

func taMap(m map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// taStates reads the stored lifecycle and exclusions of every recommendation
// of the file in one query set over db (the store or a write transaction).
func (q *request) taStates(db taQuerier) (map[string]*taRecState, error) {
	states := map[string]*taRecState{}
	if q.e.taData == nil {
		return states, nil
	}
	for i := range q.e.taData.Recommendations {
		r := &q.e.taData.Recommendations[i]
		states[r.ID] = &taRecState{rec: r, stage: r.LifecycleStage, updated: taFileTime(r.LastUpdatedAt), excluded: map[string]bool{}, touched: map[string]time.Time{}}
	}
	rows, err := db.QueryContext(q.ctx, "SELECT recommendation, stage, reason, reason_code, updated_ms, resolved_ms FROM aws_ta_lifecycle")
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
		s := states[id]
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
	rows2, err := db.QueryContext(q.ctx, "SELECT recommendation, resource, excluded, updated_ms FROM aws_ta_exclusions")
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
		s := states[rec]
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
		if language, ok := q.input["language"].(string); ok && language != q.taLanguage() {
			return nil, spInvalid(fmt.Sprintf("The operator-supplied checks are available in %s only.", q.taLanguage()))
		}
	}
	switch q.op.Name {
	case "ListChecks":
		return q.taChecks()
	case "ListRecommendations":
		return q.taRecommendations()
	}
	arn, _ := q.input["recommendationIdentifier"].(string)
	r := q.taRecommendation(arn)
	if r == nil {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The recommendation does not exist in the operator-supplied data."}
	}
	states, err := q.taStates(q.e.store.db)
	if err != nil {
		return nil, err
	}
	s := states[r.ID]
	if q.op.Name == "GetRecommendation" {
		return map[string]any{"recommendation": q.taRecView(s, true)}, nil
	}
	return q.taResources(s)
}

func (q *request) taLanguage() string {
	if q.e.taData == nil {
		return "en"
	}
	return q.e.taData.Language
}

func (q *request) taChecks() (map[string]any, error) {
	service, _ := q.input["awsService"].(string)
	pillar, _ := q.input["pillar"].(string)
	source, _ := q.input["source"].(string)
	items := []spItem{}
	if q.e.taData != nil {
		for i, c := range q.e.taData.Checks {
			if (service == "" || slices.Contains(c.AwsServices, service)) && (pillar == "" || slices.Contains(c.Pillars, pillar)) && (source == "" || c.Source == source) {
				items = append(items, spItem{int64(i + 1), map[string]any{"arn": q.taCheckARN(c.ID), "id": c.ID, "name": c.Name,
					"description": c.Description, "awsServices": taList(c.AwsServices), "pillars": taList(c.Pillars),
					"source": c.Source, "metadata": taMap(c.Metadata)}})
			}
		}
	}
	out := map[string]any{}
	return out, q.taPage(items, "checkSummaries", out)
}

func (q *request) taRecommendations() (map[string]any, error) {
	states, err := q.taStates(q.e.store.db)
	if err != nil {
		return nil, err
	}
	text := func(name string) string { value, _ := q.input[name].(string); return value }
	after, hasAfter := q.input["afterLastUpdatedAt"].(time.Time)
	before, hasBefore := q.input["beforeLastUpdatedAt"].(time.Time)
	items := []spItem{}
	if q.e.taData != nil {
		for i := range q.e.taData.Recommendations {
			s := states[q.e.taData.Recommendations[i].ID]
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
	}
	out := map[string]any{}
	return out, q.taPage(items, "recommendationSummaries", out)
}

func (q *request) taResources(s *taRecState) (map[string]any, error) {
	exclusion, _ := q.input["exclusionStatus"].(string)
	region, _ := q.input["regionCode"].(string)
	status, _ := q.input["status"].(string)
	items := []spItem{}
	for i, res := range s.rec.Resources {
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
			"awsResourceId": res.AwsResourceID, "regionCode": res.RegionCode, "status": res.Status, "metadata": taMap(res.Metadata),
			"recommendationArn": q.taRecARN(s.rec.ID), "exclusionStatus": state, "lastUpdatedAt": updated}})
	}
	out := map[string]any{}
	return out, q.taPage(items, "recommendationResourceSummaries", out)
}

// taPage pages file-ordered items. A token is bound to the operation, its
// filters and the loaded file.
func (q *request) taPage(items []spItem, member string, out map[string]any) error {
	scope := fingerprint(q.input, "nextToken", "maxResults") + q.e.taDigest
	limit := int64(taDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, "", scope); !valid {
			return spInvalid("The next token does not match this request.")
		}
	}
	page := []any{}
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
	return nil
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
	arn, _ := q.input["recommendationIdentifier"].(string)
	r := q.taRecommendation(arn)
	if r == nil {
		return nil, &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The recommendation does not exist in the operator-supplied data."}
	}
	if r.Type != "priority" {
		return nil, spInvalid("UpdateRecommendationLifecycle supports only prioritized recommendations.")
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		states, err := q.taStates(tx)
		if err != nil {
			return err
		}
		current := states[r.ID].stage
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
			updated_ms=excluded.updated_ms, resolved_ms=excluded.resolved_ms`, r.ID, stage, storedReason, storedCode, now.UnixMilli(), resolved); err != nil {
			return err
		}
		return q.taPrune(tx)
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
		now := q.now().UnixMilli()
		stored := false
		for _, e := range unique {
			code, message := q.taExclusionTarget(e.arn)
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
		return q.taPrune(tx)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"batchUpdateRecommendationResourceExclusionErrors": failures}, nil
}

// taExclusionTarget names the per-entry error of an ARN, or "" when the
// simulator can store its exclusion.
func (q *request) taExclusionTarget(arn string) (string, string) {
	rest, found := strings.CutPrefix(arn, q.taResPrefix())
	rec, res, _ := strings.Cut(rest, "/")
	if found && q.e.taData != nil {
		for i := range q.e.taData.Recommendations {
			r := &q.e.taData.Recommendations[i]
			if r.ID != rec || !slices.ContainsFunc(r.Resources, func(x TrustedAdvisorResource) bool { return x.ID == res }) {
				continue
			}
			if r.Type == "priority" {
				return "400", "This API currently doesn't support prioritized recommendation resources."
			}
			return "", ""
		}
	}
	return "404", taNotFound
}

// taPrune removes stored state of recommendations and resources that the
// loaded file no longer lists, so the tables stay bounded by the file.
func (q *request) taPrune(tx *sql.Tx) error {
	if q.e.taData == nil {
		// Without a loaded file nothing is known to be gone: a restart
		// without the flag must not erase what callers stored.
		return nil
	}
	recs, resources := []string{}, []string{}
	for _, r := range q.e.taData.Recommendations {
		recs = append(recs, r.ID)
		for _, res := range r.Resources {
			// Identifiers hold no slash, so the joined pair is unambiguous.
			resources = append(resources, r.ID+"/"+res.ID)
		}
	}
	// Lists of strings always encode.
	rawRecs, _ := json.Marshal(recs)
	rawResources, _ := json.Marshal(resources)
	if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ta_exclusions WHERE recommendation||'/'||resource NOT IN (SELECT value FROM json_each(?))", string(rawResources)); err != nil {
		return err
	}
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_ta_lifecycle WHERE recommendation NOT IN (SELECT value FROM json_each(?))", string(rawRecs))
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
