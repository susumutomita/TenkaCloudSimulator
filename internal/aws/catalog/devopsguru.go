package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"
)

const dgSchema = `
CREATE TABLE IF NOT EXISTS aws_devopsguru_stacks(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL,
	name TEXT NOT NULL CHECK(length(name) BETWEEN 1 AND 128),
	UNIQUE(region, name));
CREATE TABLE IF NOT EXISTS aws_devopsguru_tag_key(
	region TEXT PRIMARY KEY,
	tag_key TEXT NOT NULL CHECK(length(tag_key) BETWEEN 1 AND 128));
CREATE TABLE IF NOT EXISTS aws_devopsguru_tag_values(
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	region TEXT NOT NULL REFERENCES aws_devopsguru_tag_key(region) ON DELETE CASCADE,
	value TEXT NOT NULL CHECK(length(value) <= 256),
	UNIQUE(region, value));
CREATE TABLE IF NOT EXISTS aws_devopsguru_deleted(
	region TEXT NOT NULL,
	insight_id TEXT NOT NULL,
	deleted_ms INTEGER NOT NULL,
	PRIMARY KEY(region, insight_id));
CREATE TABLE IF NOT EXISTS aws_devopsguru_feedback(
	region TEXT NOT NULL,
	insight_id TEXT NOT NULL,
	feedback TEXT NOT NULL CHECK(feedback IN ('VALID_COLLECTION','RECOMMENDATION_USEFUL','ALERT_TOO_SENSITIVE','DATA_NOISY_ANOMALY','DATA_INCORRECT')),
	seq INTEGER NOT NULL,
	PRIMARY KEY(region, insight_id));
`

const (
	// dgMaxStacks is the documented quota: at most 1,000 CloudFormation
	// stacks per account and Region (DevOps Guru quotas page).
	dgMaxStacks = 1000
	// dgMaxTagValues is the simulator's own bound of stored tag values.
	dgMaxTagValues = 1000
	// dgCollectionPage is the simulator's page size of GetResourceCollection,
	// which has no MaxResults member and no documented page size.
	dgCollectionPage = 500
	dgTagKeyPrefix   = "devops-guru-"
)

var (
	// The end-of-support page: no new customers from October 29, 2026, and no
	// access after September 30, 2027. The page names no time zone; the
	// simulator uses UTC midnight.
	dgNewCustomerCutoff = time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
	dgEndOfSupport      = time.Date(2027, 10, 1, 0, 0, 0, 0, time.UTC)
)

var devopsGuru = &Service{
	Model: devopsGuruModel, Title: "Amazon DevOps Guru", IAMPrefix: "devops-guru", Issues: []int{168},
	AccountMembers: []string{"AccountId"},
	Ops: []Op{
		{Name: "GetResourceCollection", Kind: Native, Handle: dgHandle},
		{Name: "UpdateResourceCollection", Kind: Native, Handle: dgHandle},
		{Name: "ListInsights", Kind: Native, Handle: dgHandle},
		{Name: "SearchInsights", Kind: Native, Handle: dgHandle},
		{Name: "DescribeInsight", Kind: Native, Handle: dgHandle},
		{Name: "DeleteInsight", Kind: Native, Handle: dgHandle},
		{Name: "ListRecommendations", Kind: Native, Handle: dgHandle},
		{Name: "ListEvents", Kind: Native, Handle: dgHandle},
		{Name: "PutFeedback", Kind: Native, Handle: dgHandle},
		{Name: "DescribeFeedback", Kind: Native, Handle: dgHandle},
	},
	Bounds: []string{
		"Insights, their recommendations and their events are the output of AWS machine-learning analysis that no operation lets a caller author, and the simulator performs no analysis of metrics, logs, CloudTrail or CodeDeploy: they come only from a JSON file the operator names with --devopsguru-insights-file, and every insight, recommendation and event in it is operator-supplied synthetic data. The file is validated whole at start-up against the official shapes (a bad file or a Region the simulator does not serve stops the start), is read once and cannot change while the process runs. Without the file every insight listing is empty and every insight ID answers ResourceNotFoundException. Anomalies, log anomalies, monitored resources, account and resource-collection health, cost estimation, notification channels, service integration, event-source configuration and every organization operation are not implemented and answer HTTP 501 UnknownOperationException.",
		"Insight state is evaluated on every read against the engine clock, with no background process: an insight exists from its InsightTimeRange.StartTime, is ONGOING until its EndTime and CLOSED from then on; EndTime is reported only once the insight is closed. An event is listed from its Time. Insights are not filtered by the stored resource collection: the operator file states what the analysis found. Insight IDs are unique in the file and events are unique per Region; an insight belongs to the Region its entry names and is not visible in any other Region.",
		"End of support: the DevOps Guru end-of-support page says DevOps Guru stopped accepting new customers on October 29, 2026 and that current customers can use it until September 30, 2027. A process started with the operator file models an existing customer. Without the file, UpdateResourceCollection with Action ADD is refused with ValidationException once the engine clock reaches 2026-10-29T00:00:00Z, unless a resource collection is already stored in any Region. From 2027-10-01T00:00:00Z every DevOps Guru operation answers ValidationException. The page names no time zone and no error code, so UTC midnight and ValidationException are the simulator's choices.",
		"UpdateResourceCollection keeps one collection per Region: CloudFormation stack names (at most 1,000, the documented quota; 100 per request, the model's limit) or one tag key with its values, never both, as the user guide offers stacks or tags as separate choices and allows one tag key; a request naming both, a second key or the other kind answers ValidationException. AppBoundaryKey must begin with devops-guru- in any letter case, as the model documentation states, and is otherwise case-sensitive. ADD with a key and no values stores the key alone; REMOVE removes the named values, or the key with all its values when no value is named; removing a stack, key or value that is not stored answers ValidationException. At most 1,000 tag values are stored per Region (a simulator limit). StackNames and TagValues of * are stored as written; their meaning is not documented and they select nothing. The IAM role the API reference says the operation creates is not created.",
		"GetResourceCollection returns AWS_CLOUD_FORMATION stack names or AWS_TAGS values in insertion order, 500 per page (no page size is documented); AWS_SERVICE answers ValidationException because the reference does not say what it returns. A page token is a UUID bound to the operation, Region and filters; it stops being valid if the item it follows is removed or deleted.",
		"ListInsights takes exactly one of Ongoing, Closed or Any. SearchInsights combines its filters with AND, as the API reference states; the values of one filter match with OR, an empty filter list matches everything, ResourceCollection matches an insight that shares a stack name, or the tag key and a value, and ServiceCollection one that shares a service name (the simulator's interpretation). Time ranges are inclusive and FromTime must not be after ToTime. Insights are ordered by StartTime, newest first, then by Id; MaxResults defaults to 100 (the simulator's choice). ListEvents combines its filters with AND, InsightId must name an existing insight, orders events by Time, newest first, and MaxResults defaults to 200 (the simulator's choice). ListRecommendations answers every recommendation of the insight in one page (the model allows at most 10) and accepts Locale only as EN_US, because the operator file holds one text.",
		"DeleteInsight removes an insight of any status together with its recommendations, events and feedback; the API reference states no condition. A deleted insight ID is kept per Region so it stays deleted after a restart. PutFeedback requires InsightFeedback with Id and Feedback (the simulator's choice; there is nothing to store otherwise) and replaces earlier feedback of the same insight. DescribeFeedback with InsightId answers that insight's feedback or no member; without InsightId it answers the most recent feedback in the account and Region, as the API reference describes. ConflictException is never returned because the reference does not say what conflicts.",
		"IAM actions are checked on * for every operation, as the service authorization reference lists them, before anything is read. The condition key devops-guru:ServiceNames is not evaluated. AccountId must be the simulator account. ResourceNotFoundException carries ResourceId and ResourceType Insight.",
	},
}

func dgHandle(q *request) (map[string]any, error) {
	now := q.now()
	if !now.Before(dgEndOfSupport) {
		return nil, invalid("Amazon DevOps Guru reached its end of support on September 30, 2027.")
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	output, err := q.dgDispatch(now)
	if err != nil || output == nil {
		return output, err
	}
	// Every answer passes through the official output shape, so only
	// modeled members leave and timestamps take the wire format.
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, output, 0)
	if !ok {
		return nil, errors.New("invalid DevOps Guru output")
	}
	return value.(map[string]any), nil
}

func (q *request) dgDispatch(now time.Time) (map[string]any, error) {
	switch q.op.Name {
	case "GetResourceCollection":
		return q.dgGetCollection()
	case "UpdateResourceCollection":
		return q.dgUpdateCollection(now)
	case "ListInsights", "SearchInsights":
		return q.dgListInsights(now)
	case "DescribeInsight":
		return q.dgDescribeInsight(now)
	case "DeleteInsight":
		return q.dgDeleteInsight(now)
	case "ListRecommendations":
		return q.dgListRecommendations(now)
	case "ListEvents":
		return q.dgListEvents(now)
	case "PutFeedback":
		return q.dgPutFeedback(now)
	default: // DescribeFeedback, the last bound operation
		return q.dgDescribeFeedback(now)
	}
}

func dgNotFound(id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "Insight " + id + " does not exist in this account and Region.",
		fields: map[string]any{"ResourceId": id, "ResourceType": dgInsightResource}}
}

// ---- page tokens ----

// dgToken is a UUID-shaped digest of the operation, Region, filters and the
// key of the last item of the previous page, as the model's UuidNextToken
// pattern requires.
func dgToken(op, region, scope, key string) string {
	sum := sha256.Sum256([]byte(op + "\x00" + region + "\x00" + scope + "\x00" + key))
	text := hex.EncodeToString(sum[:16])
	return text[0:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:32]
}

// dgPage returns the page of keys after the token and the next token.
func (q *request) dgPage(keys []string, size int) (int, int, string, error) {
	scope := fingerprint(q.input, "NextToken", "MaxResults")
	start := 0
	if token, ok := q.input["NextToken"].(string); ok {
		start = -1
		for i, key := range keys {
			if dgToken(q.op.Name, q.region, scope, key) == token {
				start = i + 1
				break
			}
		}
		if start < 0 {
			return 0, 0, "", invalid("The NextToken is not valid for this request.")
		}
	}
	end := min(start+size, len(keys))
	next := ""
	if end < len(keys) {
		next = dgToken(q.op.Name, q.region, scope, keys[end-1])
	}
	return start, end, next, nil
}

func (q *request) dgMaxResults(fallback int) int {
	if n, ok := q.input["MaxResults"].(int64); ok {
		return int(n)
	}
	return fallback
}

// ---- resource collections ----

func (q *request) dgGetCollection() (map[string]any, error) {
	kind, _ := q.input["ResourceCollectionType"].(string)
	db := q.e.store.db
	switch kind {
	case "AWS_CLOUD_FORMATION":
		names, err := dgStrings(db, "SELECT name FROM aws_devopsguru_stacks WHERE region=? ORDER BY seq", q.region)
		if err != nil {
			return nil, err
		}
		start, end, next, err := q.dgPage(names, dgCollectionPage)
		if err != nil {
			return nil, err
		}
		out := map[string]any{"ResourceCollection": map[string]any{"CloudFormation": map[string]any{"StackNames": dgAnyList(names[start:end])}}}
		if next != "" {
			out["NextToken"] = next
		}
		return out, nil
	case "AWS_TAGS":
		// Read a single snapshot, including a key that has no values.
		rows, err := db.QueryContext(q.ctx, `SELECT k.tag_key, v.value
			FROM aws_devopsguru_tag_key AS k
			LEFT JOIN aws_devopsguru_tag_values AS v ON v.region=k.region
			WHERE k.region=? ORDER BY v.seq`, q.region)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var key string
		var values, cursors []string
		for rows.Next() {
			var value sql.NullString
			if err := rows.Scan(&key, &value); err != nil {
				return nil, err
			}
			if value.Valid {
				values = append(values, value.String)
				// Replacing the key starts a different collection, even
				// if both collections have the same last value on a page.
				cursors = append(cursors, key+"\x00"+value.String)
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		start, end, next, err := q.dgPage(cursors, dgCollectionPage)
		if err != nil {
			return nil, err
		}
		if key == "" {
			return map[string]any{"ResourceCollection": map[string]any{"Tags": []any{}}}, nil
		}
		out := map[string]any{"ResourceCollection": map[string]any{"Tags": []any{map[string]any{"AppBoundaryKey": key, "TagValues": dgAnyList(values[start:end])}}}}
		if next != "" {
			out["NextToken"] = next
		}
		return out, nil
	}
	return nil, invalid("ResourceCollectionType %s is not supported by the simulator; use AWS_CLOUD_FORMATION or AWS_TAGS.", kind)
}

func dgStrings(db *sql.DB, statement string, args ...any) ([]string, error) {
	rows, err := db.Query(statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return nil, err
		}
		out = append(out, text)
	}
	return out, rows.Err()
}

func dgAnyList(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func dgUnique(values []any) []string {
	var out []string
	for _, v := range values {
		text, _ := v.(string)
		if !slices.Contains(out, text) {
			out = append(out, text)
		}
	}
	return out
}

func (q *request) dgUpdateCollection(now time.Time) (map[string]any, error) {
	action, _ := q.input["Action"].(string)
	collection, _ := q.input["ResourceCollection"].(map[string]any)
	cfn, hasStacks := collection["CloudFormation"].(map[string]any)
	tags, hasTags := collection["Tags"].([]any)
	if hasStacks && hasTags {
		return nil, invalid("Name CloudFormation stacks or tags, not both: a resource collection is one or the other.")
	}
	var stacks []string
	if hasStacks {
		list, _ := cfn["StackNames"].([]any)
		stacks = dgUnique(list)
		if len(stacks) == 0 {
			return nil, invalid("CloudFormation.StackNames must name at least one stack.")
		}
	}
	var key string
	var values []string
	if hasTags {
		if len(tags) != 1 {
			return nil, invalid("Tags must hold exactly one AppBoundaryKey: DevOps Guru analyzes resources of one tag key.")
		}
		filter, _ := tags[0].(map[string]any)
		key, _ = filter["AppBoundaryKey"].(string)
		if !strings.HasPrefix(strings.ToLower(key), dgTagKeyPrefix) {
			return nil, invalid("AppBoundaryKey must begin with the prefix Devops-guru- (in any letter case).")
		}
		list, _ := filter["TagValues"].([]any)
		values = dgUnique(list)
	}
	if !hasStacks && !hasTags {
		return nil, invalid("ResourceCollection must name CloudFormation stacks or tags.")
	}
	return nil, q.commit(func(tx *sql.Tx) error {
		var storedStacks int
		var storedKey sql.NullString
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*), (SELECT tag_key FROM aws_devopsguru_tag_key WHERE region=?) FROM aws_devopsguru_stacks WHERE region=?", q.region, q.region).Scan(&storedStacks, &storedKey); err != nil {
			return err
		}
		if action == "ADD" && q.e.cfg.DevOpsGuru == nil && !now.Before(dgNewCustomerCutoff) {
			var existing int
			if err := tx.QueryRowContext(q.ctx, "SELECT (SELECT count(*) FROM aws_devopsguru_stacks) + (SELECT count(*) FROM aws_devopsguru_tag_key)").Scan(&existing); err != nil {
				return err
			}
			if existing == 0 {
				return invalid("Amazon DevOps Guru stopped accepting new customers on October 29, 2026; this account has no DevOps Guru history.")
			}
		}
		if hasStacks {
			return q.dgUpdateStacks(tx, action, stacks, storedStacks, storedKey.Valid)
		}
		return q.dgUpdateTags(tx, action, key, values, storedKey, storedStacks)
	})
}

func (q *request) dgUpdateStacks(tx *sql.Tx, action string, stacks []string, stored int, hasKey bool) error {
	if action == "ADD" {
		if hasKey {
			return invalid("The resource collection of this Region uses a tag key; remove it before adding CloudFormation stacks.")
		}
		added := 0
		for _, name := range stacks {
			result, err := tx.ExecContext(q.ctx, "INSERT INTO aws_devopsguru_stacks(region,name) VALUES(?,?) ON CONFLICT(region,name) DO NOTHING", q.region, name)
			if err != nil {
				return err
			}
			n, _ := result.RowsAffected()
			added += int(n)
		}
		if stored+added > dgMaxStacks {
			return invalid("A resource collection holds at most %d CloudFormation stacks.", dgMaxStacks)
		}
		return nil
	}
	for _, name := range stacks {
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_devopsguru_stacks WHERE region=? AND name=?", q.region, name)
		if err != nil {
			return err
		}
		// The SQLite driver always reports the affected rows.
		if n, _ := result.RowsAffected(); n != 1 {
			return invalid("Stack %s is not in the resource collection.", name)
		}
	}
	return nil
}

func (q *request) dgUpdateTags(tx *sql.Tx, action, key string, values []string, stored sql.NullString, stacks int) error {
	if action == "ADD" {
		if stacks > 0 {
			return invalid("The resource collection of this Region uses CloudFormation stacks; remove them before adding a tag key.")
		}
		if stored.Valid && stored.String != key {
			return invalid("The resource collection of this Region already uses tag key %s; DevOps Guru analyzes resources of one tag key.", stored.String)
		}
		if !stored.Valid {
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_devopsguru_tag_key(region,tag_key) VALUES(?,?)", q.region, key); err != nil {
				return err
			}
		}
		for _, value := range values {
			if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_devopsguru_tag_values(region,value) VALUES(?,?) ON CONFLICT(region,value) DO NOTHING", q.region, value); err != nil {
				return err
			}
		}
		var count int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_devopsguru_tag_values WHERE region=?", q.region).Scan(&count); err != nil {
			return err
		}
		if count > dgMaxTagValues {
			return invalid("A resource collection holds at most %d tag values in this simulator.", dgMaxTagValues)
		}
		return nil
	}
	if !stored.Valid || stored.String != key {
		return invalid("Tag key %s is not in the resource collection.", key)
	}
	if len(values) == 0 {
		_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_devopsguru_tag_key WHERE region=?", q.region)
		return err
	}
	for _, value := range values {
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_devopsguru_tag_values WHERE region=? AND value=?", q.region, value)
		if err != nil {
			return err
		}
		// The SQLite driver always reports the affected rows.
		if n, _ := result.RowsAffected(); n != 1 {
			return invalid("Tag value %q is not in the resource collection.", value)
		}
	}
	return nil
}

// ---- insights ----

func (i *dgInsight) closed(now time.Time) bool { return i.end != nil && !now.Before(*i.end) }

func (i *dgInsight) status(now time.Time) string {
	if i.closed(now) {
		return "CLOSED"
	}
	return "ONGOING"
}

// summaryView copies the decoded summary with the status at now. EndTime is
// reported only once the insight is closed.
func (i *dgInsight) summaryView(now time.Time) map[string]any {
	out := map[string]any{}
	for k, v := range i.summary {
		out[k] = v
	}
	timeRange := map[string]any{"StartTime": i.start}
	if i.closed(now) {
		timeRange["EndTime"] = *i.end
	}
	out["InsightTimeRange"] = timeRange
	out["Status"] = i.status(now)
	return out
}

// dgVisible lists the insights of the request's Region that exist at now and
// are not deleted, newest first.
func (q *request) dgVisible(now time.Time) ([]*dgInsight, error) {
	if q.e.cfg.DevOpsGuru == nil {
		return nil, nil
	}
	deleted, err := dgStrings(q.e.store.db, "SELECT insight_id FROM aws_devopsguru_deleted WHERE region=?", q.region)
	if err != nil {
		return nil, err
	}
	var out []*dgInsight
	for _, insight := range q.e.cfg.DevOpsGuru.insights {
		if insight.region == q.region && !now.Before(insight.start) && !slices.Contains(deleted, insight.id) {
			out = append(out, insight)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if !out[a].start.Equal(out[b].start) {
			return out[a].start.After(out[b].start)
		}
		return out[a].id < out[b].id
	})
	return out, nil
}

// dgStatic finds an insight of the operator file in the request's Region
// that exists at now, without reading deletions.
func (q *request) dgStatic(now time.Time, id string) (*dgInsight, error) {
	if q.e.cfg.DevOpsGuru != nil {
		for _, insight := range q.e.cfg.DevOpsGuru.insights {
			if insight.id == id && insight.region == q.region && !now.Before(insight.start) {
				return insight, nil
			}
		}
	}
	return nil, dgNotFound(id)
}

func (q *request) dgFind(now time.Time, id string) (*dgInsight, error) {
	visible, err := q.dgVisible(now)
	if err != nil {
		return nil, err
	}
	for _, insight := range visible {
		if insight.id == id {
			return insight, nil
		}
	}
	return nil, dgNotFound(id)
}

func dgInRange(t time.Time, r map[string]any) bool {
	if from, ok := r["FromTime"].(time.Time); ok && t.Before(from) {
		return false
	}
	if to, ok := r["ToTime"].(time.Time); ok && t.After(to) {
		return false
	}
	return true
}

func dgCheckRange(r map[string]any, at string) error {
	from, hasFrom := r["FromTime"].(time.Time)
	to, hasTo := r["ToTime"].(time.Time)
	if hasFrom && hasTo && from.After(to) {
		return invalid("%s.FromTime must not be after ToTime.", at)
	}
	return nil
}

func dgStrSet(value any) []string {
	list, _ := value.([]any)
	return dgUnique(list)
}

func dgShares(a, b []string) bool {
	for _, v := range a {
		if slices.Contains(b, v) {
			return true
		}
	}
	return false
}

// dgCollectionMatches reports whether an item's resource collection shares a
// stack name, or the tag key and a value, with every part of the filter.
func dgCollectionMatches(item, filter map[string]any) bool {
	if cfn, ok := filter["CloudFormation"].(map[string]any); ok {
		wanted := dgStrSet(cfn["StackNames"])
		if len(wanted) > 0 {
			have, _ := item["CloudFormation"].(map[string]any)
			if !dgShares(wanted, dgStrSet(have["StackNames"])) {
				return false
			}
		}
	}
	if tags, ok := filter["Tags"].([]any); ok {
		have, _ := item["Tags"].([]any)
		for _, raw := range tags {
			want, _ := raw.(map[string]any)
			found := false
			for _, candidate := range have {
				c, _ := candidate.(map[string]any)
				if c["AppBoundaryKey"] == want["AppBoundaryKey"] && dgShares(dgStrSet(want["TagValues"]), dgStrSet(c["TagValues"])) {
					found = true
				}
			}
			if !found {
				return false
			}
		}
	}
	return true
}

func (q *request) dgListInsights(now time.Time) (map[string]any, error) {
	var kind string
	var match func(*dgInsight) bool
	if q.op.Name == "ListInsights" {
		filter, _ := q.input["StatusFilter"].(map[string]any)
		if len(filter) != 1 {
			return nil, invalid("StatusFilter takes exactly one of Ongoing, Closed or Any.")
		}
		switch {
		case filter["Ongoing"] != nil:
			f := filter["Ongoing"].(map[string]any)
			kind = f["Type"].(string)
			match = func(i *dgInsight) bool { return !i.closed(now) }
		case filter["Closed"] != nil:
			f := filter["Closed"].(map[string]any)
			kind = f["Type"].(string)
			r := f["EndTimeRange"].(map[string]any)
			if err := dgCheckRange(r, "EndTimeRange"); err != nil {
				return nil, err
			}
			match = func(i *dgInsight) bool { return i.closed(now) && dgInRange(*i.end, r) }
		default:
			f := filter["Any"].(map[string]any)
			kind = f["Type"].(string)
			r := f["StartTimeRange"].(map[string]any)
			if err := dgCheckRange(r, "StartTimeRange"); err != nil {
				return nil, err
			}
			match = func(i *dgInsight) bool { return dgInRange(i.start, r) }
		}
	} else {
		kind, _ = q.input["Type"].(string)
		r, _ := q.input["StartTimeRange"].(map[string]any)
		if err := dgCheckRange(r, "StartTimeRange"); err != nil {
			return nil, err
		}
		filters, _ := q.input["Filters"].(map[string]any)
		severities, statuses := dgStrSet(filters["Severities"]), dgStrSet(filters["Statuses"])
		resources, _ := filters["ResourceCollection"].(map[string]any)
		services := map[string]any{}
		if s, ok := filters["ServiceCollection"].(map[string]any); ok {
			services = s
		}
		names := dgStrSet(services["ServiceNames"])
		match = func(i *dgInsight) bool {
			if !dgInRange(i.start, r) || len(severities) > 0 && !slices.Contains(severities, i.severity) || len(statuses) > 0 && !slices.Contains(statuses, i.status(now)) {
				return false
			}
			if resources != nil {
				have, _ := i.summary["ResourceCollection"].(map[string]any)
				if !dgCollectionMatches(have, resources) {
					return false
				}
			}
			if len(names) > 0 {
				have, _ := i.summary["ServiceCollection"].(map[string]any)
				if !dgShares(names, dgStrSet(have["ServiceNames"])) {
					return false
				}
			}
			return true
		}
	}
	visible, err := q.dgVisible(now)
	if err != nil {
		return nil, err
	}
	var matched []*dgInsight
	var keys []string
	for _, insight := range visible {
		if insight.kind == kind && match(insight) {
			matched = append(matched, insight)
			keys = append(keys, insight.id)
		}
	}
	start, end, next, err := q.dgPage(keys, q.dgMaxResults(100))
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, insight := range matched[start:end] {
		items = append(items, insight.summaryView(now))
	}
	member := "ReactiveInsights"
	if kind == dgProactive {
		member = "ProactiveInsights"
	}
	out := map[string]any{member: items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

func (q *request) dgDescribeInsight(now time.Time) (map[string]any, error) {
	id, _ := q.input["Id"].(string)
	insight, err := q.dgFind(now, id)
	if err != nil {
		return nil, err
	}
	view := insight.summaryView(now)
	for k, v := range insight.detail {
		view[k] = v
	}
	if insight.kind == dgProactive {
		return map[string]any{"ProactiveInsight": view}, nil
	}
	return map[string]any{"ReactiveInsight": view}, nil
}

func (q *request) dgDeleteInsight(now time.Time) (map[string]any, error) {
	id, _ := q.input["Id"].(string)
	if _, err := q.dgStatic(now, id); err != nil {
		return nil, err
	}
	// The deletion is decided inside the transaction: a second or concurrent
	// delete finds the stored row and answers not found.
	return nil, q.commit(func(tx *sql.Tx) error {
		result, err := tx.ExecContext(q.ctx, "INSERT INTO aws_devopsguru_deleted(region,insight_id,deleted_ms) VALUES(?,?,?) ON CONFLICT(region,insight_id) DO NOTHING", q.region, id, now.UnixMilli())
		if err != nil {
			return err
		}
		// The SQLite driver always reports the affected rows.
		if n, _ := result.RowsAffected(); n != 1 {
			return dgNotFound(id)
		}
		_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_devopsguru_feedback WHERE region=? AND insight_id=?", q.region, id)
		return err
	})
}

func (q *request) dgListRecommendations(now time.Time) (map[string]any, error) {
	if locale, ok := q.input["Locale"].(string); ok && locale != "EN_US" {
		return nil, invalid("The operator file holds recommendations in one language; Locale must be EN_US.")
	}
	if _, ok := q.input["NextToken"]; ok {
		return nil, invalid("The NextToken is not valid for this request: every recommendation is returned in one page.")
	}
	id, _ := q.input["InsightId"].(string)
	insight, err := q.dgFind(now, id)
	if err != nil {
		return nil, err
	}
	items := []any{}
	items = append(items, insight.recommendations...)
	return map[string]any{"Recommendations": items}, nil
}

func (q *request) dgListEvents(now time.Time) (map[string]any, error) {
	filters, _ := q.input["Filters"].(map[string]any)
	var insights []*dgInsight
	if id, ok := filters["InsightId"].(string); ok {
		insight, err := q.dgFind(now, id)
		if err != nil {
			return nil, err
		}
		insights = []*dgInsight{insight}
	} else {
		visible, err := q.dgVisible(now)
		if err != nil {
			return nil, err
		}
		insights = visible
	}
	timeRange, hasRange := filters["EventTimeRange"].(map[string]any)
	if hasRange {
		if err := dgCheckRange(timeRange, "EventTimeRange"); err != nil {
			return nil, err
		}
	}
	resources, _ := filters["ResourceCollection"].(map[string]any)
	var events []*dgEvent
	for _, insight := range insights {
		for _, event := range insight.events {
			d := event.document
			switch {
			case now.Before(event.at),
				hasRange && !dgInRange(event.at, timeRange),
				filters["EventClass"] != nil && d["EventClass"] != filters["EventClass"],
				filters["EventSource"] != nil && d["EventSource"] != filters["EventSource"],
				filters["DataSource"] != nil && d["DataSource"] != filters["DataSource"]:
				continue
			}
			if resources != nil {
				have, _ := d["ResourceCollection"].(map[string]any)
				if !dgCollectionMatches(have, resources) {
					continue
				}
			}
			events = append(events, event)
		}
	}
	sort.SliceStable(events, func(a, b int) bool {
		if !events[a].at.Equal(events[b].at) {
			return events[a].at.After(events[b].at)
		}
		return events[a].id < events[b].id
	})
	keys := make([]string, len(events))
	for i, event := range events {
		keys[i] = event.id
	}
	start, end, next, err := q.dgPage(keys, q.dgMaxResults(200))
	if err != nil {
		return nil, err
	}
	items := []any{}
	for _, event := range events[start:end] {
		items = append(items, event.document)
	}
	out := map[string]any{"Events": items}
	if next != "" {
		out["NextToken"] = next
	}
	return out, nil
}

func (q *request) dgPutFeedback(now time.Time) (map[string]any, error) {
	feedback, _ := q.input["InsightFeedback"].(map[string]any)
	id, _ := feedback["Id"].(string)
	option, _ := feedback["Feedback"].(string)
	if id == "" || option == "" {
		return nil, invalid("InsightFeedback must name the insight Id and the Feedback.")
	}
	if _, err := q.dgStatic(now, id); err != nil {
		return nil, err
	}
	// Whether the insight was deleted is read inside the write transaction.
	return nil, q.commit(func(tx *sql.Tx) error {
		var deleted int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_devopsguru_deleted WHERE region=? AND insight_id=?", q.region, id).Scan(&deleted); err != nil {
			return err
		}
		if deleted != 0 {
			return dgNotFound(id)
		}
		_, err := tx.ExecContext(q.ctx, `INSERT INTO aws_devopsguru_feedback(region,insight_id,feedback,seq)
			VALUES(?,?,?,(SELECT COALESCE(MAX(seq),0)+1 FROM aws_devopsguru_feedback))
			ON CONFLICT(region,insight_id) DO UPDATE SET feedback=excluded.feedback, seq=excluded.seq`, q.region, id, option)
		return err
	})
}

func (q *request) dgDescribeFeedback(now time.Time) (map[string]any, error) {
	visible, err := q.dgVisible(now)
	if err != nil {
		return nil, err
	}
	live := map[string]bool{}
	for _, insight := range visible {
		live[insight.id] = true
	}
	id, named := q.input["InsightId"].(string)
	if named && !live[id] {
		return nil, dgNotFound(id)
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT insight_id, feedback FROM aws_devopsguru_feedback WHERE region=? ORDER BY seq DESC", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var insight, option string
		if err := rows.Scan(&insight, &option); err != nil {
			return nil, err
		}
		if live[insight] && (!named || insight == id) {
			return map[string]any{"InsightFeedback": map[string]any{"Id": insight, "Feedback": option}}, nil
		}
	}
	return map[string]any{}, rows.Err()
}
