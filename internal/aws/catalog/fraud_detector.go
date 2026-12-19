package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Amazon Fraud Detector event types, detectors, rules, detector versions and
// models are rows of the shared catalog table, beside the entity types,
// labels, outcomes, variables and lists of the generic specification, so the
// tag operations address all of them by ARN. Every ARN is built from the
// names in the request, which lets each handler authorize before it reads.
const (
	fraudService         = "frauddetector"
	fraudEventTypeKind   = "eventType"
	fraudDetectorKind    = "detector"
	fraudRuleKind        = "rule"
	fraudVersionKind     = "detectorVersion"
	fraudModelKind       = "model"
	fraudMaxEventTypes   = 100   // "EventType per account", endpoints and quotas page
	fraudMaxDetectors    = 100   // "Detectors per account"
	fraudMaxModels       = 50    // "Models per account"
	fraudMaxRules        = 5000  // "Rules per account"
	fraudMaxDrafts       = 100   // "Versions per detector: maximum number of draft versions per detector"
	fraudMaxVersion      = 99999 // wholeNumberVersionString holds at most five digits
	fraudExpressionLimit = 4000  // "less than 4,000 characters", Rules page of the user guide
)

// fraudIdentifier is the official identifier pattern. Members the model
// types as a plain string but that name such a resource are checked with it
// before they become part of an ARN.
var fraudIdentifier = regexp.MustCompile(`^[0-9a-z_-]{1,64}$`)

func (q *request) fraudARN(path ...string) string {
	return "arn:aws:frauddetector:" + q.region + ":" + q.e.cfg.Account + ":" + strings.Join(path, "/")
}

func (q *request) fraudAuthorize(arns ...string) error {
	for _, arn := range arns {
		if err := q.authorize(arn); err != nil {
			return err
		}
	}
	return nil
}

func fraudMissing(format string, args ...any) error {
	return &fault{kind: "notfound", message: fmt.Sprintf(format, args...)}
}

func fraudConflict(format string, args ...any) error {
	return &fault{kind: "dependents", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func fraudLimit(format string, args ...any) error {
	return &fault{kind: "limit", message: fmt.Sprintf(format, args...)}
}

func fraudFind(db querier, region, kind, parent, id string) (row, bool, error) {
	r, err := findBy(db, fraudService, region, kind, parent, id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	return r, err == nil, err
}

// fraudRegionRows lists every row of a kind in one Region, whatever its parent.
func fraudRegionRows(db querier, region, kind string) ([]row, error) {
	rows, err := listKind(db, fraudService, kind)
	if err != nil {
		return nil, err
	}
	kept := rows[:0]
	for _, r := range rows {
		if r.Region == region {
			kept = append(kept, r)
		}
	}
	return kept, nil
}

func fraudStrings(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		text, _ := item.(string)
		out = append(out, text)
	}
	return out
}

func fraudDuplicate(values []string) (string, bool) {
	seen := map[string]bool{}
	for _, value := range values {
		if seen[value] {
			return value, true
		}
		seen[value] = true
	}
	return "", false
}

func (q *request) fraudStamp() string { return q.now().Format(time.RFC3339Nano) }

// fraudRead runs reads that span several rows in one transaction, so a
// concurrent delete yields the documented error instead of a torn view.
func (q *request) fraudRead(read func(tx *sql.Tx) error) error {
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

func (q *request) fraudOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	// A structure always projects onto the structure of the official output.
	projected, _ := enc.project(q.official.Output, value, 0)
	return projected.(map[string]any), nil
}

// fraudReservedTags refuses tag keys that begin with aws:, in any letter
// case, as other catalog services do. The model's tagKey pattern allows them;
// what Fraud Detector answers for such a key was not verified.
func fraudReservedTags(input map[string]any) error {
	tags, _ := input["tags"].([]any)
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		if key, _ := tag["key"].(string); strings.HasPrefix(strings.ToLower(key), "aws:") {
			return invalid("The tag key %s begins with aws:, which AWS reserves.", key)
		}
	}
	return nil
}

// fraudInputTags reads the tags of a write and applies the simulator's limit
// of tags per resource.
func (q *request) fraudInputTags(onto map[string]string) (map[string]string, error) {
	tags := map[string]string{}
	for k, v := range onto {
		tags[k] = v
	}
	if value, sent := q.input["tags"]; sent {
		for k, v := range q.tagsFrom("tagList", value) {
			tags[k] = v
		}
	}
	if len(tags) > maxTagsPerResource {
		return nil, invalid("At most %d tags are supported per resource.", maxTagsPerResource)
	}
	return tags, nil
}

// fraudPage returns one page of rows in creation order with the token of the
// next page. A token is bound to the operation, the Region and the filters.
func (q *request) fraudPage(rows []row, size int) ([]row, string, error) {
	if n, ok := q.input["maxResults"].(int64); ok {
		size = int(n)
	}
	scope := map[string]any{}
	for k, v := range q.input {
		if k != "nextToken" && k != "maxResults" {
			scope[k] = v
		}
	}
	digest := fingerprint(scope, "")
	after := int64(0)
	if text, ok := q.input["nextToken"].(string); ok && text != "" {
		var valid bool
		if after, valid = pageAfter(text, q.op.Name, q.region, digest); !valid {
			return nil, "", &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
	}
	page := []row{}
	for _, r := range rows {
		if r.Seq > after {
			page = append(page, r)
		}
	}
	if len(page) <= size {
		return page, "", nil
	}
	page = page[:size]
	return page, pageToken(q.op.Name, q.region, digest, page[len(page)-1].Seq), nil
}

func fraudDocuments(rows []row) []any {
	out := make([]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.Document)
	}
	return out
}

// fraudVariableDefault applies the Variables page of the user guide: a
// default value must match the data type. A DateTime may keep the empty
// default the page lists for it.
func fraudVariableDefault(dataType, value any) error {
	kind, _ := dataType.(string)
	text, ok := value.(string)
	if !ok || kind == "DATETIME" && text == "" {
		return nil
	}
	if _, ok := fraudParseValue(kind, text); !ok {
		return Failure("ValidationException", fmt.Sprintf("defaultValue %q does not match the data type %s.", text, kind))
	}
	return nil
}

func fraudMergedVariable(document, _ map[string]any) error {
	return fraudVariableDefault(document["dataType"], document["defaultValue"])
}

func fraudEventTypeInput(input map[string]any) error {
	if err := fraudReservedTags(input); err != nil {
		return err
	}
	if input["eventIngestion"] != "DISABLED" {
		return Failure("ValidationException", "eventIngestion must be DISABLED: the simulator stores no events, and AWS stores them unless ingestion is disabled.")
	}
	if orchestration, ok := input["eventOrchestration"].(map[string]any); ok && orchestration["eventBridgeEnabled"] != false {
		return Failure("ValidationException", "eventOrchestration.eventBridgeEnabled must be false: the simulator sends no prediction to Amazon EventBridge.")
	}
	for _, member := range []string{"eventVariables", "labels", "entityTypes"} {
		if value, repeated := fraudDuplicate(fraudStrings(input[member])); repeated {
			return Failure("ValidationException", fmt.Sprintf("%s names %s more than once.", member, value))
		}
	}
	return nil
}

func fraudPutEventType(q *request) (map[string]any, error) {
	name, _ := q.input["name"].(string)
	if err := q.authorize(q.fraudARN("event-type", name)); err != nil {
		return nil, err
	}
	references := []struct{ member, kind, label string }{
		{"eventVariables", "variable", "variable"}, {"labels", "label", "label"}, {"entityTypes", "entityType", "entity type"}}
	err := q.commit(func(tx *sql.Tx) error {
		for _, reference := range references {
			for _, id := range fraudStrings(q.input[reference.member]) {
				if _, found, err := fraudFind(tx, q.region, reference.kind, "", id); err != nil {
					return err
				} else if !found {
					return invalid("The %s %s does not exist.", reference.label, id)
				}
			}
		}
		r, found, err := fraudFind(tx, q.region, fraudEventTypeKind, "", name)
		if err != nil {
			return err
		}
		if !found {
			n, err := countKind(tx, fraudService, q.region, fraudEventTypeKind, "")
			if err != nil {
				return err
			}
			if n >= fraudMaxEventTypes {
				return fraudLimit("A Region holds at most %d event types.", fraudMaxEventTypes)
			}
			r = row{Service: fraudService, Region: q.region, Kind: fraudEventTypeKind, ID: name, Name: name, ARN: q.fraudARN("event-type", name),
				Document: map[string]any{"name": name, "createdTime": q.fraudStamp(), "labels": []any{}}}
			r.Document["arn"] = r.ARN
			if r.Seq, err = nextSeq(tx); err != nil {
				return err
			}
		}
		// Once added, variables and labels cannot be removed from an event type.
		for _, member := range []string{"eventVariables", "labels"} {
			kept := fraudStrings(q.input[member])
			for _, prior := range fraudStrings(r.Document[member]) {
				if _, sent := q.input[member]; sent && !slices.Contains(kept, prior) {
					return invalid("%s must keep %s: a variable or label cannot be removed from an event type.", member, prior)
				}
			}
		}
		for _, member := range []string{"description", "eventVariables", "labels", "entityTypes", "eventIngestion", "eventOrchestration"} {
			if value, sent := q.input[member]; sent {
				r.Document[member] = stored(value)
			}
		}
		r.Document["lastUpdatedTime"] = q.fraudStamp()
		if r.Tags, err = q.fraudInputTags(r.Tags); err != nil {
			return err
		}
		if found {
			return updateRow(tx, r)
		}
		return insertRow(tx, r)
	})
	return map[string]any{}, err
}

func fraudPutDetector(q *request) (map[string]any, error) {
	id, _ := q.input["detectorId"].(string)
	eventType, _ := q.input["eventTypeName"].(string)
	if err := q.fraudAuthorize(q.fraudARN("detector", id), q.fraudARN("event-type", eventType)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if _, found, err := fraudFind(tx, q.region, fraudEventTypeKind, "", eventType); err != nil {
			return err
		} else if !found {
			return invalid("The event type %s does not exist.", eventType)
		}
		r, found, err := fraudFind(tx, q.region, fraudDetectorKind, "", id)
		if err != nil {
			return err
		}
		if found && r.Document["eventTypeName"] != eventType {
			return invalid("The detector %s evaluates the event type %v; the simulator does not move a detector to another event type.", id, r.Document["eventTypeName"])
		}
		if !found {
			n, err := countKind(tx, fraudService, q.region, fraudDetectorKind, "")
			if err != nil {
				return err
			}
			if n >= fraudMaxDetectors {
				return fraudLimit("A Region holds at most %d detectors.", fraudMaxDetectors)
			}
			r = row{Service: fraudService, Region: q.region, Kind: fraudDetectorKind, ID: id, Name: id, ARN: q.fraudARN("detector", id),
				Document: map[string]any{"detectorId": id, "eventTypeName": eventType, "createdTime": q.fraudStamp()}}
			r.Document["arn"] = r.ARN
			if r.Seq, err = nextSeq(tx); err != nil {
				return err
			}
		}
		if description, sent := q.input["description"]; sent {
			r.Document["description"] = description
		}
		r.Document["lastUpdatedTime"] = q.fraudStamp()
		if r.Tags, err = q.fraudInputTags(r.Tags); err != nil {
			return err
		}
		if found {
			return updateRow(tx, r)
		}
		return insertRow(tx, r)
	})
	return map[string]any{}, err
}

func fraudDescribeDetector(q *request) (map[string]any, error) {
	id, _ := q.input["detectorId"].(string)
	arn := q.fraudARN("detector", id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var versions []row
	err := q.fraudRead(func(tx *sql.Tx) error {
		if _, found, err := fraudFind(tx, q.region, fraudDetectorKind, "", id); err != nil {
			return err
		} else if !found {
			return fraudMissing("The detector %s does not exist.", id)
		}
		var err error
		versions, err = list(tx, fraudService, q.region, fraudVersionKind, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	// DescribeDetector documents no default page size; the simulator uses the
	// smallest maxResults the model accepts.
	page, next, err := q.fraudPage(versions, 1000)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"detectorId": id, "arn": arn, "detectorVersionSummaries": fraudDocuments(page)}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fraudOutput(out)
}

// fraudEventTypeUsed refuses deleting an event type a detector or a model uses.
func fraudEventTypeUsed(q *request, tx querier, r row) error {
	for _, kind := range []string{fraudDetectorKind, fraudModelKind} {
		rows, err := fraudRegionRows(tx, q.region, kind)
		if err != nil {
			return err
		}
		for _, user := range rows {
			if user.Document["eventTypeName"] == r.ID {
				return fraudConflict("The event type %s is used by the %s %s.", r.ID, kind, user.Name)
			}
		}
	}
	return nil
}

// fraudDetectorUsed refuses deleting a detector that still has detector
// versions or rule versions.
func fraudDetectorUsed(q *request, tx querier, r row) error {
	for _, kind := range []string{fraudVersionKind, fraudRuleKind} {
		rows, err := list(tx, fraudService, q.region, kind, r.ID)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			return fraudConflict("The detector %s still has detector versions or rule versions.", r.ID)
		}
	}
	return nil
}

// fraudNamedInUse builds the in-use check of a resource that event types or
// rule versions reference by name.
func fraudNamedInUse(userKind, user, member, label string) func(*request, querier, row) error {
	return func(q *request, tx querier, r row) error {
		rows, err := fraudRegionRows(tx, q.region, userKind)
		if err != nil {
			return err
		}
		for _, using := range rows {
			if slices.Contains(fraudStrings(using.Document[member]), r.ID) {
				return fraudConflict("The %s %s is used by the %s %s.", label, r.ID, user, using.ID)
			}
		}
		return nil
	}
}

func fraudModelInput(input map[string]any) error {
	if err := fraudReservedTags(input); err != nil {
		return err
	}
	if name, sent := input["eventTypeName"].(string); sent && !fraudIdentifier.MatchString(name) {
		return Failure("ValidationException", "eventTypeName must be 1 to 64 lowercase letters, digits, underscores or hyphens.")
	}
	if _, sent := input["modelId"]; sent && input["modelType"] == nil {
		return Failure("ValidationException", "modelType is required with modelId: a model is identified by its type and its ID.")
	}
	return nil
}

func (q *request) fraudModelARN() (string, string) {
	kind, _ := q.input["modelType"].(string)
	id, _ := q.input["modelId"].(string)
	return q.fraudARN("model", kind, id), kind + "/" + id
}

func fraudCreateModel(q *request) (map[string]any, error) {
	arn, key := q.fraudModelARN()
	eventType, _ := q.input["eventTypeName"].(string)
	if err := q.fraudAuthorize(arn, q.fraudARN("event-type", eventType)); err != nil {
		return nil, err
	}
	tags, err := q.fraudInputTags(nil)
	if err != nil {
		return nil, err
	}
	now := q.fraudStamp()
	r := row{Service: fraudService, Region: q.region, Kind: fraudModelKind, ID: key, Name: dataText(q.input["modelId"]), ARN: arn, Tags: tags,
		Document: map[string]any{"modelId": q.input["modelId"], "modelType": q.input["modelType"], "eventTypeName": eventType, "createdTime": now, "lastUpdatedTime": now, "arn": arn}}
	if description, sent := q.input["description"]; sent {
		r.Document["description"] = description
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, found, err := fraudFind(tx, q.region, fraudEventTypeKind, "", eventType); err != nil {
			return err
		} else if !found {
			return invalid("The event type %s does not exist.", eventType)
		}
		if _, found, err := fraudFind(tx, q.region, fraudModelKind, "", key); err != nil {
			return err
		} else if found {
			return invalid("The model %s of type %v already exists.", r.Name, q.input["modelType"])
		}
		n, err := countKind(tx, fraudService, q.region, fraudModelKind, "")
		if err != nil {
			return err
		}
		if n >= fraudMaxModels {
			return fraudLimit("A Region holds at most %d models.", fraudMaxModels)
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	return map[string]any{}, err
}

func fraudGetModels(q *request) (map[string]any, error) {
	kind, typed := q.input["modelType"].(string)
	id, named := q.input["modelId"].(string)
	target := q.fraudARN("model", "*")
	switch {
	case named:
		target = q.fraudARN("model", kind, id)
	case typed:
		target = q.fraudARN("model", kind, "*")
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, fraudService, q.region, fraudModelKind, "")
	if err != nil {
		return nil, err
	}
	kept := rows[:0]
	for _, r := range rows {
		if (!typed || r.Document["modelType"] == kind) && (!named || r.Name == id) {
			kept = append(kept, r)
		}
	}
	if named && len(kept) == 0 {
		return nil, fraudMissing("The model %s of type %s does not exist.", id, kind)
	}
	page, next, err := q.fraudPage(kept, 10)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"models": fraudDocuments(page)}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fraudOutput(out)
}

func fraudUpdateModel(q *request) (map[string]any, error) {
	arn, key := q.fraudModelARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := fraudFind(tx, q.region, fraudModelKind, "", key)
		if err != nil {
			return err
		}
		if !found {
			return fraudMissing("The model %v of type %v does not exist.", q.input["modelId"], q.input["modelType"])
		}
		if description, sent := q.input["description"]; sent {
			r.Document["description"] = description
		}
		r.Document["lastUpdatedTime"] = q.fraudStamp()
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

func fraudDeleteModel(q *request) (map[string]any, error) {
	arn, key := q.fraudModelARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := fraudFind(tx, q.region, fraudModelKind, "", key)
		if err != nil {
			return err
		}
		if !found {
			return fraudMissing("The model %v of type %v does not exist.", q.input["modelId"], q.input["modelType"])
		}
		return deleteRow(tx, r)
	})
	return map[string]any{}, err
}

// fraudRuleKey reads the Rule structure that identifies one rule version.
func (q *request) fraudRuleKey(rule map[string]any) (detector, id, version, arn string) {
	detector, _ = rule["detectorId"].(string)
	id, _ = rule["ruleId"].(string)
	version, _ = rule["ruleVersion"].(string)
	return detector, id, version, q.fraudARN("rule", detector, id, version)
}

func fraudRuleInput(input map[string]any) error {
	if err := fraudReservedTags(input); err != nil {
		return err
	}
	if expression, _ := input["expression"].(string); utf8.RuneCountInString(expression) >= fraudExpressionLimit {
		return Failure("ValidationException", "A rule expression must be less than 4,000 characters in length.")
	}
	if value, repeated := fraudDuplicate(fraudStrings(input["outcomes"])); repeated {
		return Failure("ValidationException", fmt.Sprintf("outcomes names %s more than once.", value))
	}
	return nil
}

func fraudGetRulesInput(input map[string]any) error {
	if input["ruleVersion"] != nil && input["ruleId"] == nil {
		return Failure("ValidationException", "ruleVersion needs ruleId: a specific rule is named by both.")
	}
	return nil
}

// fraudEventVariables returns the data type of each variable of an event
// type. The rows it reads cannot be deleted while the event type names them.
func fraudEventVariables(tx querier, region, eventType string) (row, map[string]row, error) {
	event, found, err := fraudFind(tx, region, fraudEventTypeKind, "", eventType)
	if err != nil || !found {
		return row{}, nil, errors.Join(err, errors.New("stored detector names a missing event type"))
	}
	variables := map[string]row{}
	for _, name := range fraudStrings(event.Document["eventVariables"]) {
		variable, found, err := fraudFind(tx, region, "variable", "", name)
		if err != nil || !found {
			return row{}, nil, errors.Join(err, errors.New("stored event type names a missing variable"))
		}
		variables[name] = variable
	}
	return event, variables, nil
}

// fraudCheckRule verifies in the writing transaction what a rule version
// depends on: its outcomes exist and its expression is valid for the
// variables of the detector's event type.
func (q *request) fraudCheckRule(tx *sql.Tx, detector row) error {
	for _, outcome := range fraudStrings(q.input["outcomes"]) {
		if _, found, err := fraudFind(tx, q.region, "outcome", "", outcome); err != nil {
			return err
		} else if !found {
			return invalid("The outcome %s does not exist.", outcome)
		}
	}
	_, variables, err := fraudEventVariables(tx, q.region, dataText(detector.Document["eventTypeName"]))
	if err != nil {
		return err
	}
	types := map[string]string{}
	for name, variable := range variables {
		types[name] = dataText(variable.Document["dataType"])
	}
	if _, err := fraudCompile(dataText(q.input["expression"]), types); err != nil {
		return invalid("The rule expression is not valid: %s.", err)
	}
	return nil
}

func (q *request) fraudRuleRow(detector, id string, version int, tags map[string]string) row {
	text := strconv.Itoa(version)
	now := q.fraudStamp()
	r := row{Service: fraudService, Region: q.region, Kind: fraudRuleKind, Parent: detector, ID: id + "/" + text, Name: id,
		ARN: q.fraudARN("rule", detector, id, text), Tags: tags,
		Document: map[string]any{"detectorId": detector, "ruleId": id, "ruleVersion": text, "expression": q.input["expression"],
			"language": q.input["language"], "outcomes": stored(q.input["outcomes"]), "createdTime": now, "lastUpdatedTime": now}}
	r.Document["arn"] = r.ARN
	if description, sent := q.input["description"]; sent {
		r.Document["description"] = description
	}
	return r
}

func fraudCreateRule(q *request) (map[string]any, error) {
	detectorID, _ := q.input["detectorId"].(string)
	id, _ := q.input["ruleId"].(string)
	if err := q.authorize(q.fraudARN("detector", detectorID)); err != nil {
		return nil, err
	}
	tags, err := q.fraudInputTags(nil)
	if err != nil {
		return nil, err
	}
	r := q.fraudRuleRow(detectorID, id, 1, tags)
	err = q.commit(func(tx *sql.Tx) error {
		detector, found, err := fraudFind(tx, q.region, fraudDetectorKind, "", detectorID)
		if err != nil {
			return err
		}
		if !found {
			return fraudMissing("The detector %s does not exist.", detectorID)
		}
		if taken, err := nameTaken(tx, fraudService, q.region, fraudRuleKind, detectorID, id); err != nil {
			return err
		} else if taken {
			return invalid("The rule %s already exists in the detector %s; UpdateRuleVersion creates its next version.", id, detectorID)
		}
		if err := q.fraudCheckRule(tx, detector); err != nil {
			return err
		}
		var rules int
		if err := tx.QueryRow("SELECT count(*) FROM (SELECT DISTINCT parent, name FROM aws_catalog_resources WHERE service=? AND region=? AND kind=?)", fraudService, q.region, fraudRuleKind).Scan(&rules); err != nil {
			return err
		}
		if rules >= fraudMaxRules {
			return fraudLimit("A Region holds at most %d rules.", fraudMaxRules)
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.fraudOutput(map[string]any{"rule": r.Document})
}

func fraudUpdateRuleVersion(q *request) (map[string]any, error) {
	rule, _ := q.input["rule"].(map[string]any)
	detectorID, id, version, arn := q.fraudRuleKey(rule)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tags, err := q.fraudInputTags(nil)
	if err != nil {
		return nil, err
	}
	var created row
	err = q.commit(func(tx *sql.Tx) error {
		if _, found, err := fraudFind(tx, q.region, fraudRuleKind, detectorID, id+"/"+version); err != nil {
			return err
		} else if !found {
			return fraudMissing("The rule %s version %s does not exist in the detector %s.", id, version, detectorID)
		}
		detector, found, err := fraudFind(tx, q.region, fraudDetectorKind, "", detectorID)
		if err != nil || !found {
			return errors.Join(err, errors.New("stored rule names a missing detector"))
		}
		if err := q.fraudCheckRule(tx, detector); err != nil {
			return err
		}
		// The next version is read in the writing transaction, so two
		// concurrent updates never create the same version.
		versions, err := list(tx, fraudService, q.region, fraudRuleKind, detectorID)
		if err != nil {
			return err
		}
		latest := 0
		for _, other := range versions {
			if n, _ := strconv.Atoi(dataText(other.Document["ruleVersion"])); other.Name == id && n > latest {
				latest = n
			}
		}
		if latest >= fraudMaxVersion {
			return fraudLimit("The rule %s has reached version %d, the largest five-digit version.", id, fraudMaxVersion)
		}
		created = q.fraudRuleRow(detectorID, id, latest+1, tags)
		if created.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, created)
	})
	if err != nil {
		return nil, err
	}
	return q.fraudOutput(map[string]any{"rule": created.Document})
}

func fraudUpdateRuleMetadata(q *request) (map[string]any, error) {
	rule, _ := q.input["rule"].(map[string]any)
	detectorID, id, version, arn := q.fraudRuleKey(rule)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := fraudFind(tx, q.region, fraudRuleKind, detectorID, id+"/"+version)
		if err != nil {
			return err
		}
		if !found {
			return fraudMissing("The rule %s version %s does not exist in the detector %s.", id, version, detectorID)
		}
		r.Document["description"] = q.input["description"]
		r.Document["lastUpdatedTime"] = q.fraudStamp()
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

func fraudDeleteRule(q *request) (map[string]any, error) {
	rule, _ := q.input["rule"].(map[string]any)
	detectorID, id, version, arn := q.fraudRuleKey(rule)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := fraudFind(tx, q.region, fraudRuleKind, detectorID, id+"/"+version)
		if err != nil {
			return err
		}
		if !found {
			return fraudMissing("The rule %s version %s does not exist in the detector %s.", id, version, detectorID)
		}
		versions, err := list(tx, fraudService, q.region, fraudVersionKind, detectorID)
		if err != nil {
			return err
		}
		for _, v := range versions {
			if v.Document["status"] != "DRAFT" && fraudUsesRule(v, id, version) {
				return fraudConflict("The rule %s version %s is used by the %v detector version %s.", id, version, v.Document["status"], v.ID)
			}
		}
		return deleteRow(tx, r)
	})
	return map[string]any{}, err
}

func fraudUsesRule(version row, id, ruleVersion string) bool {
	rules, _ := version.Document["rules"].([]any)
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		if rule["ruleId"] == id && rule["ruleVersion"] == ruleVersion {
			return true
		}
	}
	return false
}

func fraudGetRules(q *request) (map[string]any, error) {
	detectorID, _ := q.input["detectorId"].(string)
	id, named := q.input["ruleId"].(string)
	version, versioned := q.input["ruleVersion"].(string)
	target := q.fraudARN("rule", detectorID, "*")
	switch {
	case versioned:
		target = q.fraudARN("rule", detectorID, id, version)
	case named:
		target = q.fraudARN("rule", detectorID, id, "*")
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	var rules []row
	err := q.fraudRead(func(tx *sql.Tx) error {
		if _, found, err := fraudFind(tx, q.region, fraudDetectorKind, "", detectorID); err != nil {
			return err
		} else if !found {
			return fraudMissing("The detector %s does not exist.", detectorID)
		}
		all, err := list(tx, fraudService, q.region, fraudRuleKind, detectorID)
		for _, r := range all {
			if (!named || r.Name == id) && (!versioned || r.Document["ruleVersion"] == version) {
				rules = append(rules, r)
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if versioned && len(rules) == 0 {
		return nil, fraudMissing("The rule %s version %s does not exist in the detector %s.", id, version, detectorID)
	}
	page, next, err := q.fraudPage(rules, 100)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ruleDetails": fraudDocuments(page)}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fraudOutput(out)
}

func fraudVersionInput(input map[string]any) error {
	if err := fraudReservedTags(input); err != nil {
		return err
	}
	if err := ml2RefuseNonEmpty(input, "ValidationException",
		"modelVersions and externalModelEndpoints must be empty: the simulator trains no model version and imports no SageMaker model.",
		"modelVersions", "externalModelEndpoints"); err != nil {
		return err
	}
	rules, _ := input["rules"].([]any)
	if len(rules) == 0 {
		return Failure("ValidationException", "A detector version must have at least one rule.")
	}
	var ids []string
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		if rule["detectorId"] != input["detectorId"] {
			return Failure("ValidationException", "Every rule of a detector version must belong to its detector.")
		}
		ids = append(ids, dataText(rule["ruleId"]))
	}
	if id, repeated := fraudDuplicate(ids); repeated {
		return Failure("ValidationException", fmt.Sprintf("The rule %s is listed more than once; a detector version holds one version of a rule.", id))
	}
	return nil
}

func fraudStatusInput(input map[string]any) error {
	if input["status"] == "DRAFT" {
		return Failure("ValidationException", "The only supported values of status are ACTIVE and INACTIVE.")
	}
	return nil
}

// fraudRulesExist checks every rule version a detector version lists.
func (q *request) fraudRulesExist(tx querier, detectorID string, rules any, missing func(string, ...any) error) error {
	items, _ := rules.([]any)
	for _, item := range items {
		rule, _ := item.(map[string]any)
		_, id, version, _ := q.fraudRuleKey(rule)
		if _, found, err := fraudFind(tx, q.region, fraudRuleKind, detectorID, id+"/"+version); err != nil {
			return err
		} else if !found {
			return missing("The rule %s version %s does not exist in the detector %s.", id, version, detectorID)
		}
	}
	return nil
}

func fraudInvalid(format string, args ...any) error { return invalid(format, args...) }

func fraudCreateDetectorVersion(q *request) (map[string]any, error) {
	detectorID, _ := q.input["detectorId"].(string)
	if err := q.authorize(q.fraudARN("detector", detectorID)); err != nil {
		return nil, err
	}
	tags, err := q.fraudInputTags(nil)
	if err != nil {
		return nil, err
	}
	var created row
	err = q.commit(func(tx *sql.Tx) error {
		if _, found, err := fraudFind(tx, q.region, fraudDetectorKind, "", detectorID); err != nil {
			return err
		} else if !found {
			return fraudMissing("The detector %s does not exist.", detectorID)
		}
		if err := q.fraudRulesExist(tx, detectorID, q.input["rules"], fraudMissing); err != nil {
			return err
		}
		versions, err := list(tx, fraudService, q.region, fraudVersionKind, detectorID)
		if err != nil {
			return err
		}
		latest, drafts := 0, 0
		for _, v := range versions {
			if n, _ := strconv.Atoi(v.ID); n > latest {
				latest = n
			}
			if v.Document["status"] == "DRAFT" {
				drafts++
			}
		}
		if drafts >= fraudMaxDrafts {
			return fraudLimit("A detector holds at most %d draft versions.", fraudMaxDrafts)
		}
		if latest >= fraudMaxVersion {
			return fraudLimit("The detector %s has reached version %d, the largest five-digit version.", detectorID, fraudMaxVersion)
		}
		id, now := strconv.Itoa(latest+1), q.fraudStamp()
		mode := "FIRST_MATCHED"
		if sent, ok := q.input["ruleExecutionMode"].(string); ok {
			mode = sent
		}
		created = row{Service: fraudService, Region: q.region, Kind: fraudVersionKind, Parent: detectorID, ID: id, Name: id,
			ARN: q.fraudARN("detector-version", detectorID, id), Tags: tags,
			Document: map[string]any{"detectorId": detectorID, "detectorVersionId": id, "status": "DRAFT", "rules": stored(q.input["rules"]),
				"modelVersions": []any{}, "externalModelEndpoints": []any{}, "ruleExecutionMode": mode, "createdTime": now, "lastUpdatedTime": now}}
		created.Document["arn"] = created.ARN
		if description, sent := q.input["description"]; sent {
			created.Document["description"] = description
		}
		if created.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, created)
	})
	if err != nil {
		return nil, err
	}
	return q.fraudOutput(created.Document)
}

func (q *request) fraudVersionKey() (detector, id, arn string) {
	detector, _ = q.input["detectorId"].(string)
	id, _ = q.input["detectorVersionId"].(string)
	return detector, id, q.fraudARN("detector-version", detector, id)
}

func fraudGetDetectorVersion(q *request) (map[string]any, error) {
	detectorID, id, arn := q.fraudVersionKey()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, found, err := fraudFind(q.e.store.db, q.region, fraudVersionKind, detectorID, id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fraudMissing("The detector version %s of the detector %s does not exist.", id, detectorID)
	}
	return q.fraudOutput(r.Document)
}

// fraudChangeVersion authorizes and rewrites one detector version in a
// transaction; change may read and write other rows of the detector.
func (q *request) fraudChangeVersion(resource string, change func(tx *sql.Tx, r *row) error) (map[string]any, error) {
	detectorID, id, _ := q.fraudVersionKey()
	if err := q.authorize(resource); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := fraudFind(tx, q.region, fraudVersionKind, detectorID, id)
		if err != nil {
			return err
		}
		if !found {
			return fraudMissing("The detector version %s of the detector %s does not exist.", id, detectorID)
		}
		if err := change(tx, &r); err != nil {
			return err
		}
		r.Document["lastUpdatedTime"] = q.fraudStamp()
		return updateRow(tx, r)
	})
	return map[string]any{}, err
}

func fraudUpdateDetectorVersion(q *request) (map[string]any, error) {
	detectorID, _, _ := q.fraudVersionKey()
	// The service authorization reference lists the detector, not the
	// detector version, as the resource of UpdateDetectorVersion.
	return q.fraudChangeVersion(q.fraudARN("detector", detectorID), func(tx *sql.Tx, r *row) error {
		if r.Document["status"] != "DRAFT" {
			return invalid("Only a DRAFT detector version can be updated; version %s is %v.", r.ID, r.Document["status"])
		}
		if err := q.fraudRulesExist(tx, detectorID, q.input["rules"], fraudMissing); err != nil {
			return err
		}
		r.Document["rules"] = stored(q.input["rules"])
		r.Document["ruleExecutionMode"] = "FIRST_MATCHED"
		if mode, sent := q.input["ruleExecutionMode"].(string); sent {
			r.Document["ruleExecutionMode"] = mode
		}
		if description, sent := q.input["description"]; sent {
			r.Document["description"] = description
		}
		return nil
	})
}

func fraudUpdateDetectorVersionMetadata(q *request) (map[string]any, error) {
	_, _, arn := q.fraudVersionKey()
	return q.fraudChangeVersion(arn, func(_ *sql.Tx, r *row) error {
		r.Document["description"] = q.input["description"]
		return nil
	})
}

// fraudTransitions are the promotions and demotions UpdateDetectorVersionStatus documents.
var fraudTransitions = map[[2]string]bool{{"DRAFT", "ACTIVE"}: true, {"ACTIVE", "INACTIVE"}: true, {"INACTIVE", "ACTIVE"}: true}

func fraudUpdateDetectorVersionStatus(q *request) (map[string]any, error) {
	detectorID, _, arn := q.fraudVersionKey()
	status, _ := q.input["status"].(string)
	return q.fraudChangeVersion(arn, func(tx *sql.Tx, r *row) error {
		from := dataText(r.Document["status"])
		if !fraudTransitions[[2]string{from, status}] {
			return invalid("A detector version cannot move from %s to %s; the supported changes are DRAFT to ACTIVE, ACTIVE to INACTIVE and INACTIVE to ACTIVE.", from, status)
		}
		r.Document["status"] = status
		if status != "ACTIVE" {
			return nil
		}
		if err := q.fraudRulesExist(tx, detectorID, r.Document["rules"], fraudInvalid); err != nil {
			return err
		}
		// Only one detector version can be ACTIVE at a time.
		versions, err := list(tx, fraudService, q.region, fraudVersionKind, detectorID)
		if err != nil {
			return err
		}
		for _, other := range versions {
			if other.ID != r.ID && other.Document["status"] == "ACTIVE" {
				other.Document["status"], other.Document["lastUpdatedTime"] = "INACTIVE", q.fraudStamp()
				if err := updateRow(tx, other); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func fraudDeleteDetectorVersion(q *request) (map[string]any, error) {
	detectorID, id, arn := q.fraudVersionKey()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := fraudFind(tx, q.region, fraudVersionKind, detectorID, id)
		if err != nil {
			return err
		}
		if !found {
			return fraudMissing("The detector version %s of the detector %s does not exist.", id, detectorID)
		}
		if r.Document["status"] == "ACTIVE" {
			return fraudConflict("The detector version %s is ACTIVE; set it to INACTIVE before deleting it.", id)
		}
		return deleteRow(tx, r)
	})
	return map[string]any{}, err
}

func fraudPredictionInput(input map[string]any) error {
	for _, member := range []string{"detectorId", "eventTypeName"} {
		if name, _ := input[member].(string); !fraudIdentifier.MatchString(name) {
			return Failure("ValidationException", member+" must be 1 to 64 lowercase letters, digits, underscores or hyphens.")
		}
	}
	if blobs, ok := input["externalModelEndpointDataBlobs"].(map[string]any); ok {
		if len(blobs) > 0 {
			return Failure("ValidationException", "externalModelEndpointDataBlobs must be empty: the simulator invokes no SageMaker model.")
		}
		delete(input, "externalModelEndpointDataBlobs")
	}
	if _, ok := fraudTime(dataText(input["eventTimestamp"])); !ok {
		return Failure("ValidationException", "eventTimestamp must be an ISO 8601 UTC time such as 2020-07-13T23:18:21Z.")
	}
	return nil
}

// fraudGetEventPrediction evaluates the rules of one detector version
// against the variables of an event. It stores nothing.
func fraudGetEventPrediction(q *request) (map[string]any, error) {
	detectorID, _ := q.input["detectorId"].(string)
	eventType, _ := q.input["eventTypeName"].(string)
	versionID, pinned := q.input["detectorVersionId"].(string)
	if err := q.fraudAuthorize(q.fraudARN("detector", detectorID), q.fraudARN("event-type", eventType)); err != nil {
		return nil, err
	}
	if !pinned {
		// The ACTIVE version is resolved before the evaluating transaction so
		// that its ARN can be authorized; the transaction checks it again.
		// The caller may see the detector, so a missing one is reported.
		if _, found, err := fraudFind(q.e.store.db, q.region, fraudDetectorKind, "", detectorID); err != nil {
			return nil, err
		} else if !found {
			return nil, fraudMissing("The detector %s does not exist.", detectorID)
		}
		versions, err := list(q.e.store.db, fraudService, q.region, fraudVersionKind, detectorID)
		if err != nil {
			return nil, err
		}
		for _, v := range versions {
			if v.Document["status"] == "ACTIVE" {
				versionID = v.ID
			}
		}
		if versionID == "" {
			// Without an ACTIVE version there is no version ARN to authorize:
			// the versions of the detector are authorized as one, so that a
			// caller refused them cannot tell whether one is ACTIVE.
			if err := q.authorize(q.fraudARN("detector-version", detectorID, "*")); err != nil {
				return nil, err
			}
			return nil, fraudMissing("The detector %s has no ACTIVE version; name a detectorVersionId or activate a version.", detectorID)
		}
	}
	if err := q.authorize(q.fraudARN("detector-version", detectorID, versionID)); err != nil {
		return nil, err
	}
	results := []any{}
	err := q.fraudRead(func(tx *sql.Tx) error {
		detector, found, err := fraudFind(tx, q.region, fraudDetectorKind, "", detectorID)
		if err != nil {
			return err
		}
		if !found {
			return fraudMissing("The detector %s does not exist.", detectorID)
		}
		if detector.Document["eventTypeName"] != eventType {
			return invalid("The detector %s evaluates the event type %v, not %s.", detectorID, detector.Document["eventTypeName"], eventType)
		}
		version, found, err := fraudFind(tx, q.region, fraudVersionKind, detectorID, versionID)
		if err != nil {
			return err
		}
		if !found && pinned {
			return fraudMissing("The detector version %s of the detector %s does not exist.", versionID, detectorID)
		}
		if !pinned && (!found || version.Document["status"] != "ACTIVE") {
			return &fault{kind: "conflict", code: "ConflictException", message: "The ACTIVE version of the detector changed during the request; send it again."}
		}
		event, variables, err := fraudEventVariables(tx, q.region, eventType)
		if err != nil {
			return err
		}
		entities, _ := q.input["entities"].([]any)
		for _, item := range entities {
			entity, _ := item.(map[string]any)
			if kind := dataText(entity["entityType"]); !slices.Contains(fraudStrings(event.Document["entityTypes"]), kind) {
				return invalid("The entity type %s is not an entity type of the event type %s.", kind, eventType)
			}
		}
		env := &fraudEnv{values: map[string]fraudValue{}, now: q.now()}
		sent, _ := q.input["eventVariables"].(map[string]any)
		for name := range sent {
			if _, known := variables[name]; !known {
				return invalid("The variable %s is not a variable of the event type %s.", name, eventType)
			}
		}
		types := map[string]string{}
		for name, variable := range variables {
			dataType := dataText(variable.Document["dataType"])
			types[name] = dataType
			text, received := sent[name].(string)
			if !received {
				// A variable the event does not carry takes its default value.
				text = dataText(variable.Document["defaultValue"])
			}
			value, ok := fraudParseValue(dataType, text)
			switch {
			case ok:
			case received:
				return invalid("The value of the variable %s does not match its data type %s.", name, dataType)
			case dataType == "DATETIME" && text == "":
				value = fraudValue{kind: fraudDatetime, null: true}
			default:
				return invalid("The variable %s was not sent and its stored default value does not match its data type %s; correct it with UpdateVariable.", name, dataType)
			}
			env.values[name] = value
		}
		rules, _ := version.Document["rules"].([]any)
		for _, item := range rules {
			reference, _ := item.(map[string]any)
			_, id, ruleVersion, _ := q.fraudRuleKey(reference)
			rule, found, err := fraudFind(tx, q.region, fraudRuleKind, detectorID, id+"/"+ruleVersion)
			if err != nil {
				return err
			}
			if !found {
				return fraudMissing("The rule %s version %s of the detector version %s was deleted.", id, ruleVersion, versionID)
			}
			compiled, err := fraudCompile(dataText(rule.Document["expression"]), types)
			if err != nil {
				return errors.New("stored rule expression is corrupt; preserved for explicit repair")
			}
			matched, err := compiled.eval(env)
			if err != nil {
				return invalid("The rule %s could not be evaluated: %s.", id, err)
			}
			if matched.b {
				results = append(results, map[string]any{"ruleId": id, "outcomes": rule.Document["outcomes"]})
				if version.Document["ruleExecutionMode"] == "FIRST_MATCHED" {
					break
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.fraudOutput(map[string]any{"ruleResults": results, "modelScores": []any{}, "externalModelOutputs": []any{}})
}
