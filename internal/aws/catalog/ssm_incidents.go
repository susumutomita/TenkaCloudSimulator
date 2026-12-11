package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// Incident Manager keeps the replication set, incident records, timeline
// events and related items as rows of the shared catalog table beside the
// response plans, so the service's tag operations address them by ARN and a
// restart keeps them. Timeline events and related items are children of their
// incident row. Nothing here pages, engages, chats or runs anything: engagements
// and runbook actions stay stored references of the response plan.
const (
	incidentsService       = "ssm-incidents"
	incidentsSetKind       = "replicationSet"
	incidentsRecordKind    = "incidentRecord"
	incidentsEventKind     = "timelineEvent"
	incidentsRelatedKind   = "relatedItem"
	incidentsPlanKind      = "responsePlan"
	incidentsDefaultSource = "aws.ssm-incidents.custom"
	// Documented quotas (https://docs.aws.amazon.com/general/latest/gr/incident-manager.html).
	incidentsMaxRelatedItems = 50
	incidentsMaxEvents       = 1000
	incidentsMaxRegions      = 3
	// Private document members, dropped by the projection onto official shapes.
	incidentsToken       = "simulatorToken"
	incidentsFingerprint = "simulatorFingerprint"
	incidentsPlanARN     = "simulatorResponsePlan"
)

var incidentsChildKinds = []string{incidentsEventKind, incidentsRelatedKind}

func (q *request) incidentsARN(path string) string {
	return "arn:aws:ssm-incidents::" + q.e.cfg.Account + ":" + path
}

func incidentsMissing(what, id string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist.", what, id)}
}

func (q *request) incidentsEncode(shape string, value any) any {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(shape, value, 0)
	return out
}

// incidentsRow reads one row of a kind in this request's scope.
func (q *request) incidentsRow(db querier, kind, arn string) (row, error) {
	r, err := findARN(db, incidentsService, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != q.region) {
		return row{}, incidentsMissing(map[string]string{incidentsSetKind: "replication set", incidentsRecordKind: "incident record", incidentsPlanKind: "response plan"}[kind], arn)
	}
	return r, err
}

func (q *request) incidentsInsert(tx *sql.Tx, r row) error {
	var err error
	if r.Seq, err = nextSeq(tx); err != nil {
		return err
	}
	r.Service, r.Region = incidentsService, q.region
	return insertRow(tx, r)
}

// incidentsReplay finds a prior create that used the same client token. The
// same request returns the stored result; a different one conflicts.
func (q *request) incidentsReplay(rows []row) (*row, error) {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return nil, nil
	}
	for i, r := range rows {
		if r.Document[incidentsToken] != token {
			continue
		}
		if r.Document[incidentsFingerprint] != fingerprint(q.input, "clientToken") {
			return nil, &fault{kind: "mismatch", message: "The client token was already used with different request details."}
		}
		return &rows[i], nil
	}
	return nil, nil
}

func (q *request) incidentsSeal(doc map[string]any) {
	if token, _ := q.input["clientToken"].(string); token != "" {
		doc[incidentsToken], doc[incidentsFingerprint] = token, fingerprint(q.input, "clientToken")
	}
}

func (q *request) incidentsRegion(name string) error {
	if !slices.Contains(q.e.cfg.Regions, name) {
		return invalid("%s is not a Region of the simulator.", name)
	}
	return nil
}

// ---- replication set ----

func (q *request) incidentsSet(tx querier) (*row, error) {
	rows, err := list(tx, incidentsService, q.region, incidentsSetKind, "")
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func incidentsCreateSet(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	setARN := q.incidentsARN("replication-set/" + id)
	// The service authorization reference maps CreateReplicationSet to
	// CreateReplicationSet and TagResource, whose resource is the replication
	// set: the new one, or the existing one a client-token replay returns.
	tagged := ""
	if tags, _ := q.input["tags"].(map[string]any); len(tags) > 0 {
		tagged = setARN
		existing, err := q.incidentsSet(q.e.store.db)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			// A token used with other details is refused in the transaction.
			if replay, _ := q.incidentsReplay([]row{*existing}); replay != nil {
				tagged = replay.ARN
			}
		}
		if err := q.authorizeAction("ssm-incidents:TagResource", tagged); err != nil {
			return nil, err
		}
	}
	regions, _ := q.input["regions"].(map[string]any)
	names := make([]string, 0, len(regions))
	for name := range regions {
		if err := q.incidentsRegion(name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	sort.Strings(names)
	tags := map[string]string{}
	if value, sent := q.input["tags"]; sent {
		tags = q.tagsFrom("TagMap", value)
	}
	now := q.now().Format(time.RFC3339Nano)
	var arn string
	err = q.commit(func(tx *sql.Tx) error {
		existing, err := q.incidentsSet(tx)
		if err != nil {
			return err
		}
		if existing != nil {
			replay, err := q.incidentsReplay([]row{*existing})
			if err != nil {
				return err
			}
			if replay == nil {
				return &fault{kind: "limit", message: "An account has at most one replication set."}
			}
			arn = replay.ARN
		} else {
			arn = setARN
		}
		if tagged != "" && arn != tagged {
			// The set changed after TagResource was evaluated on another ARN.
			return &fault{kind: "conflict", message: "The replication set changed while the request was authorized; retry the request."}
		}
		if existing != nil {
			return nil
		}
		regionMap := map[string]any{}
		for _, name := range names {
			info := map[string]any{"status": "ACTIVE", "statusUpdateDateTime": now}
			spec, _ := regions[name].(map[string]any)
			if key, _ := spec["sseKmsKeyId"].(string); key != "" {
				info["sseKmsKeyId"] = key
			}
			regionMap[name] = info
		}
		doc := map[string]any{"arn": arn, "status": "ACTIVE", "deletionProtected": false, "createdBy": q.principal, "createdTime": now,
			"lastModifiedBy": q.principal, "lastModifiedTime": now, "regionMap": regionMap}
		q.incidentsSeal(doc)
		return q.incidentsInsert(tx, row{Kind: incidentsSetKind, ID: id, Name: id, ARN: arn, Tags: tags, Document: doc})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"arn": arn}, nil
}

func incidentsGetSet(q *request) (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.incidentsRow(q.e.store.db, incidentsSetKind, arn)
	if err != nil {
		return nil, err
	}
	return map[string]any{"replicationSet": q.incidentsEncode("ReplicationSet", r.Document)}, nil
}

func incidentsListSets(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, incidentsService, q.region, incidentsSetKind, "")
	if err != nil {
		return nil, err
	}
	arns := make([]any, len(rows))
	for i, r := range rows {
		arns[i] = r.ARN
	}
	return q.incidentsPaged(arns, "replicationSetArns")
}

func incidentsUpdateSet(q *request) (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	actions, _ := q.input["actions"].([]any)
	action, _ := actions[0].(map[string]any)
	add, _ := action["addRegionAction"].(map[string]any)
	del, _ := action["deleteRegionAction"].(map[string]any)
	name, _ := add["regionName"].(string)
	if del != nil {
		name, _ = del["regionName"].(string)
	}
	if err := q.incidentsRegion(name); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.incidentsRow(tx, incidentsSetKind, arn)
		if err != nil {
			return err
		}
		regionMap, _ := r.Document["regionMap"].(map[string]any)
		_, present := regionMap[name]
		added, addedKnown := incidentsRegionAdded(regionMap[name])
		now := q.now().Format(time.RFC3339Nano)
		switch {
		case add != nil && present:
			return invalid("The replication set already contains %s.", name)
		case add != nil && len(regionMap) >= incidentsMaxRegions:
			return &fault{kind: "limit", message: "A replication set holds at most 3 Regions."}
		case add != nil:
			info := map[string]any{"status": "ACTIVE", "statusUpdateDateTime": now}
			if key, _ := add["sseKmsKeyId"].(string); key != "" {
				info["sseKmsKeyId"] = key
			}
			regionMap[name] = info
		case !present:
			return invalid("The replication set does not contain %s.", name)
		case !addedKnown:
			return &fault{kind: "internal", message: fmt.Sprintf("The stored replication set cannot be read: the time %s was added is missing or invalid.", name)}
		case q.now().Before(added.Add(24 * time.Hour)):
			return &fault{kind: "conflict", message: "A Region can be deleted from a replication set only 24 hours after it was added."}
		case len(regionMap) == 1:
			return invalid("The final Region cannot be removed with UpdateReplicationSet; delete the replication set.")
		default:
			delete(regionMap, name)
		}
		r.Document["lastModifiedBy"], r.Document["lastModifiedTime"] = q.principal, now
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

func incidentsSetProtection(q *request) (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.incidentsRow(tx, incidentsSetKind, arn)
		if err != nil {
			return err
		}
		r.Document["deletionProtected"] = q.input["deletionProtected"]
		r.Document["lastModifiedBy"], r.Document["lastModifiedTime"] = q.principal, q.now().Format(time.RFC3339Nano)
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

// incidentsDeleteSet removes the replication set and, as the documentation
// states, all Incident Manager data: every row of the service.
func incidentsDeleteSet(q *request) (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.incidentsRow(tx, incidentsSetKind, arn)
		if err != nil {
			return err
		}
		if protected, _ := r.Document["deletionProtected"].(bool); protected {
			return &fault{kind: "conflict", message: "Deletion protection is enabled; turn it off with UpdateDeletionProtection first."}
		}
		_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_catalog_resources WHERE service=? AND region=?", incidentsService, q.region)
		return err
	})
	return map[string]any{}, err
}

// ---- incident records ----

func incidentsEvent(q *request) string { return q.input["incidentRecordArn"].(string) }

// incidentsRelatedDoc validates one related item and returns its document.
func (q *request) incidentsRelatedDoc(item map[string]any) (map[string]any, error) {
	identifier, _ := item["identifier"].(map[string]any)
	value, _ := identifier["value"].(map[string]any)
	if _, ok := value["pagerDutyIncidentDetail"]; ok {
		return nil, invalid("PagerDuty incident details contact an external system and are not supported by the simulator.")
	}
	id, err := newID("hex:32", "")
	if err != nil {
		return nil, err
	}
	doc := map[string]any{"generatedId": "related-item/" + fmt.Sprint(identifier["type"]) + "/" + strings.ToUpper(id), "identifier": stored(identifier)}
	if title, ok := item["title"]; ok {
		doc["title"] = title
	}
	return doc, nil
}

func incidentsSameItem(a, b any) bool { return fmt.Sprint(stored(a)) == fmt.Sprint(stored(b)) }

func (q *request) incidentsAddRelated(tx *sql.Tx, incident row, items []map[string]any) error {
	existing, err := list(tx, incidentsService, q.region, incidentsRelatedKind, incident.ID)
	if err != nil {
		return err
	}
	if len(existing)+len(items) > incidentsMaxRelatedItems {
		return &fault{kind: "limit", message: "An incident holds at most 50 related items."}
	}
	seen := []any{}
	for _, r := range existing {
		seen = append(seen, r.Document["identifier"])
	}
	for _, item := range items {
		doc, err := q.incidentsRelatedDoc(item)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(seen, func(s any) bool { return incidentsSameItem(s, doc["identifier"]) }) {
			return &fault{kind: "conflict", message: "The incident already holds this related item."}
		}
		seen = append(seen, doc["identifier"])
		id := strings.ReplaceAll(doc["generatedId"].(string), "/", "-")
		if err := q.incidentsInsert(tx, row{Kind: incidentsRelatedKind, Parent: incident.ID, ID: id, Name: id, ARN: incident.ARN + "/" + doc["generatedId"].(string), Tags: map[string]string{}, Document: doc}); err != nil {
			return err
		}
	}
	return nil
}

func incidentsStart(q *request) (map[string]any, error) {
	planARN, _ := q.input["responsePlanArn"].(string)
	if err := q.authorize(planARN); err != nil {
		return nil, err
	}
	var items []map[string]any
	given, _ := q.input["relatedItems"].([]any)
	for _, item := range given {
		items = append(items, item.(map[string]any))
	}
	var arn string
	err := q.commit(func(tx *sql.Tx) error {
		plan, err := q.incidentsRow(tx, incidentsPlanKind, planARN)
		if err != nil {
			return err
		}
		set, err := q.incidentsSet(tx)
		if err != nil {
			return err
		}
		if set == nil {
			return &fault{kind: "notfound", message: "Incident Manager needs a replication set; create one with CreateReplicationSet first."}
		}
		all, err := listKind(tx, incidentsService, incidentsRecordKind)
		if err != nil {
			return err
		}
		replay, err := q.incidentsReplay(all)
		if err != nil {
			return err
		}
		if replay != nil {
			arn = replay.ARN
			return nil
		}
		template, _ := plan.Document["incidentTemplate"].(map[string]any)
		id, err := newID("uuid", "")
		if err != nil {
			return err
		}
		dedupe := id
		if text, _ := template["dedupeString"].(string); text != "" {
			dedupe = text
			// An open incident with the same string absorbs the newer one.
			for _, r := range all {
				if r.Document["status"] == "OPEN" && r.Document["dedupeString"] == text {
					arn = r.ARN
					return nil
				}
			}
		}
		arn = q.incidentsARN("incident-record/" + plan.Name + "/" + id)
		tags := map[string]string{}
		given, _ := template["incidentTags"].(map[string]any)
		for key, value := range given {
			tags[key], _ = value.(string)
		}
		now := q.now().Format(time.RFC3339Nano)
		doc := map[string]any{"arn": arn, "title": template["title"], "impact": template["impact"], "status": "OPEN",
			"creationTime": now, "lastModifiedTime": now, "lastModifiedBy": q.principal, "dedupeString": dedupe,
			"incidentRecordSource": map[string]any{"createdBy": q.principal, "source": incidentsDefaultSource},
			incidentsPlanARN:       plan.ARN}
		if title, ok := q.input["title"]; ok {
			doc["title"] = title
		}
		if impact, ok := q.input["impact"]; ok {
			doc["impact"] = impact
		}
		for _, key := range []string{"summary", "notificationTargets"} {
			if value, ok := template[key]; ok {
				doc[key] = value
			}
		}
		if channel, ok := plan.Document["chatChannel"].(map[string]any); ok && channel["chatbotSns"] != nil {
			doc["chatChannel"] = channel
		}
		q.incidentsSeal(doc)
		incident := row{Kind: incidentsRecordKind, ID: id, Name: id, ARN: arn, Tags: tags, Document: doc}
		if err := q.incidentsInsert(tx, incident); err != nil {
			return err
		}
		return q.incidentsAddRelated(tx, incident, items)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"incidentRecordArn": arn}, nil
}

func incidentsGetRecord(q *request) (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.incidentsRow(q.e.store.db, incidentsRecordKind, arn)
	if err != nil {
		return nil, err
	}
	return map[string]any{"incidentRecord": q.incidentsEncode("IncidentRecord", r.Document)}, nil
}

func incidentsUpdateRecord(q *request) (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.incidentsRow(tx, incidentsRecordKind, arn)
		if err != nil {
			return err
		}
		now := q.now().Format(time.RFC3339Nano)
		for _, key := range []string{"title", "summary", "impact", "notificationTargets"} {
			if value, ok := q.input[key]; ok {
				r.Document[key] = stored(value)
			}
		}
		if channel, ok := q.input["chatChannel"].(map[string]any); ok {
			if _, empty := channel["empty"]; empty {
				delete(r.Document, "chatChannel")
			} else {
				r.Document["chatChannel"] = stored(channel)
			}
		}
		switch status, _ := q.input["status"].(string); {
		case status == "", status == r.Document["status"]:
		case status == "RESOLVED":
			r.Document["status"], r.Document["resolvedTime"] = "RESOLVED", now
		default:
			return invalid("A resolved incident cannot be reopened in the simulator; start a new incident.")
		}
		r.Document["lastModifiedBy"], r.Document["lastModifiedTime"] = q.principal, now
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

func incidentsDeleteRecord(q *request) (map[string]any, error) {
	arn, _ := q.input["arn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.incidentsRow(tx, incidentsRecordKind, arn)
		var f *fault
		if errors.As(err, &f) {
			// The operation documents no not-found error: deleting is idempotent.
			return nil
		}
		if err != nil {
			return err
		}
		if err := deleteChildren(tx, incidentsService, q.region, r.ID, incidentsChildKinds); err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
	return map[string]any{}, err
}

// ---- lists ----

// incidentsPaged slices an ordered result by maxResults and nextToken. The
// token is bound to the operation, Region and request, and holds an offset.
func (q *request) incidentsPaged(items []any, member string) (map[string]any, error) {
	scope := fingerprint(q.input, "nextToken", "maxResults")
	start := 0
	if text, ok := q.input["nextToken"].(string); ok && text != "" {
		after, ok := pageAfter(text, q.op.Name, q.region, scope)
		if !ok || after > int64(len(items)) || after > math.MaxInt32 {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
		start = int(after)
	}
	limit := 100
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	end := min(start+limit, len(items))
	out := map[string]any{member: items[start:end]}
	if end < len(items) {
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, int64(end))
	}
	return out, nil
}

// incidentsFilter evaluates the documented filter conditions: values of one
// filter are ORed, filters are ANDed.
type incidentsCondition struct {
	key           string
	after, before *time.Time
	strings       []string
	integers      []int64
}

func incidentsConditions(input map[string]any, times, strs []string, ints []string) ([]incidentsCondition, error) {
	var out []incidentsCondition
	filters, _ := input["filters"].([]any)
	for _, item := range filters {
		filter := item.(map[string]any)
		key, _ := filter["key"].(string)
		condition, _ := filter["condition"].(map[string]any)
		c := incidentsCondition{key: key}
		equals, _ := condition["equals"].(map[string]any)
		switch {
		case slices.Contains(times, key):
			if equals != nil || condition["after"] == nil && condition["before"] == nil {
				return nil, invalid("The %s filter takes an after or before time.", key)
			}
			if t, ok := condition["after"].(time.Time); ok {
				c.after = &t
			}
			if t, ok := condition["before"].(time.Time); ok {
				c.before = &t
			}
		case slices.Contains(strs, key), slices.Contains(ints, key):
			if condition["after"] != nil || condition["before"] != nil || equals == nil {
				return nil, invalid("The %s filter takes equals values.", key)
			}
			texts, _ := equals["stringValues"].([]any)
			numbers, _ := equals["integerValues"].([]any)
			for _, v := range texts {
				c.strings = append(c.strings, v.(string))
			}
			for _, v := range numbers {
				c.integers = append(c.integers, v.(int64))
			}
			if slices.Contains(strs, key) && len(c.integers) > 0 || slices.Contains(ints, key) && len(c.strings) > 0 || len(c.strings)+len(c.integers) == 0 {
				return nil, invalid("The %s filter has the wrong kind of equals values.", key)
			}
		default:
			return nil, invalid("%s is not a filter key of this operation.", key)
		}
		out = append(out, c)
	}
	return out, nil
}

func (c incidentsCondition) timeMatches(text any) bool {
	t, err := time.Parse(time.RFC3339Nano, fmt.Sprint(text))
	return err == nil && (c.after == nil || t.After(*c.after)) && (c.before == nil || t.Before(*c.before))
}

func incidentsListRecords(q *request) (map[string]any, error) {
	conditions, err := incidentsConditions(q.input, []string{"creationTime"}, []string{"status", "createdBy"}, []string{"impact"})
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, incidentsService, q.region, incidentsRecordKind, "")
	if err != nil {
		return nil, err
	}
	items := []any{}
rows:
	for _, r := range rows {
		source, _ := r.Document["incidentRecordSource"].(map[string]any)
		for _, c := range conditions {
			ok := true
			switch c.key {
			case "creationTime":
				ok = c.timeMatches(r.Document["creationTime"])
			case "status":
				ok = slices.Contains(c.strings, fmt.Sprint(r.Document["status"]))
			case "createdBy":
				ok = slices.Contains(c.strings, fmt.Sprint(source["createdBy"]))
			case "impact":
				n, _ := Number(r.Document["impact"])
				ok = slices.Contains(c.integers, int64(n))
			}
			if !ok {
				continue rows
			}
		}
		items = append(items, q.incidentsEncode("IncidentRecordSummary", r.Document))
	}
	return q.incidentsPaged(items, "incidentRecordSummaries")
}

// ---- timeline events ----

func (q *request) incidentsReferences(tx querier, incident row, value any) ([]any, error) {
	refs := []any{}
	given, _ := value.([]any)
	for _, item := range given {
		ref := item.(map[string]any)
		if id, ok := ref["relatedItemId"].(string); ok {
			if _, err := find(tx, incidentsService, q.region, incidentsRelatedKind, incident.ID, strings.ReplaceAll(id, "/", "-")); err != nil {
				return nil, incidentsMissing("related item", id)
			}
		}
		refs = append(refs, stored(ref))
	}
	return refs, nil
}

func incidentsEventType(value any) error {
	if value != "Custom Event" && value != "Note" {
		return invalid("Only Custom Event and Note timeline events can be written; Incident Manager records no other types in the simulator.")
	}
	return nil
}

func incidentsCreateEvent(q *request) (map[string]any, error) {
	arn := incidentsEvent(q)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := incidentsEventType(q.input["eventType"]); err != nil {
		return nil, err
	}
	var id string
	err := q.commit(func(tx *sql.Tx) error {
		incident, err := q.incidentsRow(tx, incidentsRecordKind, arn)
		if err != nil {
			return err
		}
		events, err := list(tx, incidentsService, q.region, incidentsEventKind, incident.ID)
		if err != nil {
			return err
		}
		replay, err := q.incidentsReplay(events)
		if err != nil {
			return err
		}
		if replay != nil {
			id = replay.ID
			return nil
		}
		if len(events) >= incidentsMaxEvents {
			return invalid("An incident holds at most 1000 timeline events.")
		}
		refs, err := q.incidentsReferences(tx, incident, q.input["eventReferences"])
		if err != nil {
			return err
		}
		if id, err = newID("uuid", ""); err != nil {
			return err
		}
		doc := map[string]any{"eventId": id, "incidentRecordArn": arn, "eventData": q.input["eventData"], "eventType": q.input["eventType"],
			"eventTime": stored(q.input["eventTime"]), "eventUpdatedTime": q.now().Format(time.RFC3339Nano), "eventReferences": refs}
		q.incidentsSeal(doc)
		return q.incidentsInsert(tx, row{Kind: incidentsEventKind, Parent: incident.ID, ID: id, Name: id, ARN: arn + "/timeline-event/" + id, Tags: map[string]string{}, Document: doc})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"eventId": id, "incidentRecordArn": arn}, nil
}

func (q *request) incidentsEventRow(tx querier) (row, row, error) {
	incident, err := q.incidentsRow(tx, incidentsRecordKind, incidentsEvent(q))
	if err != nil {
		return row{}, row{}, err
	}
	event, err := find(tx, incidentsService, q.region, incidentsEventKind, incident.ID, q.input["eventId"].(string))
	if errors.Is(err, sql.ErrNoRows) {
		return incident, row{}, incidentsMissing("timeline event", q.input["eventId"].(string))
	}
	return incident, event, err
}

func incidentsGetEvent(q *request) (map[string]any, error) {
	if err := q.authorize(incidentsEvent(q)); err != nil {
		return nil, err
	}
	_, event, err := q.incidentsEventRow(q.e.store.db)
	if err != nil {
		return nil, err
	}
	return map[string]any{"event": q.incidentsEncode("TimelineEvent", event.Document)}, nil
}

func incidentsUpdateEvent(q *request) (map[string]any, error) {
	if err := q.authorize(incidentsEvent(q)); err != nil {
		return nil, err
	}
	if value, ok := q.input["eventType"]; ok {
		if err := incidentsEventType(value); err != nil {
			return nil, err
		}
	}
	err := q.commit(func(tx *sql.Tx) error {
		incident, event, err := q.incidentsEventRow(tx)
		if err != nil {
			return err
		}
		for _, key := range []string{"eventData", "eventType", "eventTime"} {
			if value, ok := q.input[key]; ok {
				event.Document[key] = stored(value)
			}
		}
		if _, ok := q.input["eventReferences"]; ok {
			// The documentation says the update replaces all existing references.
			if event.Document["eventReferences"], err = q.incidentsReferences(tx, incident, q.input["eventReferences"]); err != nil {
				return err
			}
		}
		event.Document["eventUpdatedTime"] = q.now().Format(time.RFC3339Nano)
		return updateRow(tx, event)
	})
	return map[string]any{}, err
}

func incidentsDeleteEvent(q *request) (map[string]any, error) {
	if err := q.authorize(incidentsEvent(q)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		_, event, err := q.incidentsEventRow(tx)
		var f *fault
		if errors.As(err, &f) {
			// The operation documents no not-found error: deleting is idempotent.
			return nil
		}
		if err != nil {
			return err
		}
		return deleteRow(tx, event)
	})
	return map[string]any{}, err
}

func incidentsListEvents(q *request) (map[string]any, error) {
	conditions, err := incidentsConditions(q.input, []string{"eventTime"}, []string{"eventType", "eventReference"}, nil)
	if err != nil {
		return nil, err
	}
	if err := q.authorize(incidentsEvent(q)); err != nil {
		return nil, err
	}
	incident, err := q.incidentsRow(q.e.store.db, incidentsRecordKind, incidentsEvent(q))
	if err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, incidentsService, q.region, incidentsEventKind, incident.ID)
	if err != nil {
		return nil, err
	}
	matches := rows[:0]
events:
	for _, r := range rows {
		for _, c := range conditions {
			ok := true
			switch c.key {
			case "eventTime":
				ok = c.timeMatches(r.Document["eventTime"])
			case "eventType":
				ok = slices.Contains(c.strings, fmt.Sprint(r.Document["eventType"]))
			case "eventReference":
				ok = false
				refs, _ := r.Document["eventReferences"].([]any)
				for _, ref := range refs {
					for _, v := range ref.(map[string]any) {
						ok = ok || slices.Contains(c.strings, fmt.Sprint(v))
					}
				}
			}
			if !ok {
				continue events
			}
		}
		matches = append(matches, r)
	}
	// Events are ordered by event time, ties by creation order.
	sort.SliceStable(matches, func(i, j int) bool {
		a, b := fmt.Sprint(matches[i].Document["eventTime"]), fmt.Sprint(matches[j].Document["eventTime"])
		ta, _ := time.Parse(time.RFC3339Nano, a)
		tb, _ := time.Parse(time.RFC3339Nano, b)
		if q.input["sortOrder"] == "DESCENDING" {
			return ta.After(tb)
		}
		return ta.Before(tb)
	})
	items := make([]any, len(matches))
	for i, r := range matches {
		items[i] = q.incidentsEncode("EventSummary", r.Document)
	}
	return q.incidentsPaged(items, "eventSummaries")
}

// ---- related items ----

func incidentsUpdateRelated(q *request) (map[string]any, error) {
	arn := incidentsEvent(q)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	update, _ := q.input["relatedItemsUpdate"].(map[string]any)
	add, _ := update["itemToAdd"].(map[string]any)
	remove, _ := update["itemToRemove"].(map[string]any)
	err := q.commit(func(tx *sql.Tx) error {
		incident, err := q.incidentsRow(tx, incidentsRecordKind, arn)
		if err != nil {
			return err
		}
		if add != nil {
			return q.incidentsAddRelated(tx, incident, []map[string]any{add})
		}
		items, err := list(tx, incidentsService, q.region, incidentsRelatedKind, incident.ID)
		if err != nil {
			return err
		}
		for _, r := range items {
			if incidentsSameItem(r.Document["identifier"], remove) {
				return deleteRow(tx, r)
			}
		}
		return incidentsMissing("related item", fmt.Sprint(stored(remove)))
	})
	return map[string]any{}, err
}

func incidentsListRelated(q *request) (map[string]any, error) {
	if err := q.authorize(incidentsEvent(q)); err != nil {
		return nil, err
	}
	incident, err := q.incidentsRow(q.e.store.db, incidentsRecordKind, incidentsEvent(q))
	if err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, incidentsService, q.region, incidentsRelatedKind, incident.ID)
	if err != nil {
		return nil, err
	}
	items := make([]any, len(rows))
	for i, r := range rows {
		items[i] = q.incidentsEncode("RelatedItem", r.Document)
	}
	return q.incidentsPaged(items, "relatedItems")
}

// incidentsRefuseUnsupported refuses the members the simulator cannot honour.
func incidentsRefuseTrigger(input map[string]any) error {
	if _, ok := input["triggerDetails"]; ok {
		return Failure("ValidationException", "triggerDetails describe alarms and events the simulator never receives; omit them to start an incident manually.")
	}
	return nil
}

// incidentsTagTarget refuses the internal ARNs of timeline events and related
// items, which are not taggable resources.
func incidentsTagTarget(input map[string]any) error {
	arn, _ := input["resourceArn"].(string)
	if strings.Contains(arn, "/timeline-event/") || strings.Contains(arn, "/related-item/") {
		return Failure("ValidationException", "Only response plans, replication sets and incident records carry tags.")
	}
	return nil
}

// incidentsRegionAdded reads when a Region was added to the replication set.
// The user guide says deleting it within 24 hours of that fails, so a time
// that is missing or unreadable must refuse the deletion, not allow it.
func incidentsRegionAdded(info any) (time.Time, bool) {
	fields, _ := info.(map[string]any)
	text, _ := fields["statusUpdateDateTime"].(string)
	added, err := time.Parse(time.RFC3339Nano, text)
	return added, err == nil
}

// incidentsPassRole checks iam:PassRole on each Systems Manager Automation
// role of a response plan's actions (the model allows at most one action).
// The service authorization reference lists iam:PassRole (passed to
// ssm-incidents.amazonaws.com) as a dependent action of CreateResponsePlan
// and UpdateResponsePlan; the role is stored, never assumed. The official
// model's roleArn pattern and the actions bound are checked before this runs.
func (q *request) incidentsPassRole() error {
	actions, _ := q.input["actions"].([]any)
	for _, action := range actions {
		entry, _ := action.(map[string]any)
		automation, _ := entry["ssmAutomation"].(map[string]any)
		if role, _ := automation["roleArn"].(string); role != "" {
			if err := q.authorizeAction("iam:PassRole", role); err != nil {
				return err
			}
		}
	}
	return nil
}
