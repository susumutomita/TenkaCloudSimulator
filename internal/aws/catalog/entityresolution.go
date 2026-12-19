package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// AWS Entity Resolution: rule-based matching workflows and local matching of
// records submitted with GenerateMatchId.
//
// The simulator has no Glue table, S3 object or machine-learning matcher, so
// no matching job can run: StartMatchingJob, GetMatchId and the other
// operations stay unbound. What it can run truthfully is the deterministic
// part of the real-time API: GenerateMatchId groups the one record it is given
// with the records the same workflow already holds, when every matching key of
// a rule has an equal value. Schema mappings and workflows are shared catalog
// rows; submitted records live in aws_er_records and are removed with their
// workflow by the foreign key.

const erModel = "entityresolution"

// erDeleted is the message of a delete; the pinned model gives its member no text.
const erDeleted = "Deleted."

const erSchemaSQL = `
CREATE TABLE IF NOT EXISTS aws_er_records(
	workflow TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	source TEXT NOT NULL, unique_id TEXT NOT NULL, seq INTEGER NOT NULL,
	attrs TEXT NOT NULL, match_id TEXT NOT NULL, match_rule TEXT NOT NULL,
	PRIMARY KEY(workflow, source, unique_id));
CREATE INDEX IF NOT EXISTS aws_er_by_match ON aws_er_records(workflow, match_id);
`

// erMaxRecords bounds the records one workflow keeps. It is a simulator limit,
// not the service quota of 100,000,000 records per rule-based workflow.
const erMaxRecords = 1000

var (
	erGlueARN  = regexp.MustCompile(`^arn:(aws|aws-us-gov|aws-cn):glue:[a-z]{2}-[a-z]{1,10}-[0-9]:[0-9]{12}:table/[a-zA-Z_0-9-]{1,255}/[a-zA-Z_0-9-]{1,255}$`)
	erSpaces   = regexp.MustCompile(`\s+`)
	erNotDigit = regexp.MustCompile(`[^0-9]`)
)

// erQuotaName is the quota name of the endpoints and quotas page.
func erQuotaName(kind string) string {
	if kind == "schemaMapping" {
		return "Schema mappings"
	}
	return "Matching workflows"
}

func erRefuse(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...))
}

func erText(v any) string {
	s, _ := v.(string)
	return s
}

func erList(v any) []map[string]any {
	items, _ := v.([]any)
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// erSchemaCheck refuses repeated field names: records are submitted as a map
// keyed by field name, so a repeated name could not be told apart.
func erSchemaCheck(input map[string]any) error {
	seen := map[string]bool{}
	for _, field := range erList(input["mappedInputFields"]) {
		name := erText(field["fieldName"])
		if seen[name] {
			return erRefuse("The field name %q appears more than once in mappedInputFields.", name)
		}
		seen[name] = true
	}
	return nil
}

// erWorkflowCheck validates a create or update request against what the
// simulator can run, before any row is read.
func erWorkflowCheck(input map[string]any) error {
	techniques, _ := input["resolutionTechniques"].(map[string]any)
	if erText(techniques["resolutionType"]) != "RULE_MATCHING" {
		return erRefuse("Only RULE_MATCHING workflows are supported: no machine-learning or provider matching runs in the simulator.")
	}
	for _, member := range []string{"providerProperties", "ruleConditionProperties"} {
		if _, ok := techniques[member]; ok {
			return erRefuse("resolutionTechniques member %s is not supported by the simulator; use ruleBasedProperties.", member)
		}
	}
	props, ok := techniques["ruleBasedProperties"].(map[string]any)
	if !ok {
		return erRefuse("A RULE_MATCHING workflow requires ruleBasedProperties.")
	}
	if erText(props["attributeMatchingModel"]) != "ONE_TO_ONE" {
		return erRefuse("Only the ONE_TO_ONE attributeMatchingModel is supported: matching across sub-types is not simulated.")
	}
	names := map[string]bool{}
	for _, rule := range erList(props["rules"]) {
		name := erText(rule["ruleName"])
		if names[name] {
			return erRefuse("The rule name %q appears more than once.", name)
		}
		names[name] = true
		keys := map[string]bool{}
		list, _ := rule["matchingKeys"].([]any)
		if len(list) == 0 {
			return erRefuse("The rule %q needs at least one matching key.", name)
		}
		for _, key := range list {
			if keys[erText(key)] {
				return erRefuse("The matching key %q appears more than once in the rule %q.", erText(key), name)
			}
			keys[erText(key)] = true
		}
	}
	seen := map[string]bool{}
	for _, source := range erList(input["inputSourceConfig"]) {
		arn := erText(source["inputSourceARN"])
		if !erGlueARN.MatchString(arn) {
			return erRefuse("Only AWS Glue table input sources are supported; %q is not a Glue table ARN.", arn)
		}
		if seen[arn] {
			return erRefuse("The input source %q appears more than once.", arn)
		}
		seen[arn] = true
	}
	return nil
}

// erField is one column of a schema mapping.
type erField struct {
	name, kind, matchKey, group string
	hashed                      bool
}

// erSource is an input source with the schema it names.
type erSource struct {
	arn       string
	schema    string
	normalize bool
	fields    map[string]erField
}

func erSchemaFields(document map[string]any) map[string]erField {
	fields := map[string]erField{}
	for _, f := range erList(document["mappedInputFields"]) {
		hashed, _ := f["hashed"].(bool)
		field := erField{name: erText(f["fieldName"]), kind: erText(f["type"]), matchKey: erText(f["matchKey"]), group: erText(f["groupName"]), hashed: hashed}
		fields[field.name] = field
	}
	return fields
}

// erSources resolves every input source of a stored workflow document to its
// schema mapping. A missing schema is refused.
func erSources(db querier, region string, document map[string]any) ([]erSource, error) {
	var out []erSource
	for _, source := range erList(document["inputSourceConfig"]) {
		name := erText(source["schemaName"])
		schema, err := find(db, erModel, region, "schemaMapping", "", name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, &fault{kind: "notfound", message: fmt.Sprintf("The schema mapping %s does not exist.", name)}
		}
		if err != nil {
			return nil, err
		}
		normalize, _ := source["applyNormalization"].(bool)
		out = append(out, erSource{arn: erText(source["inputSourceARN"]), schema: name, normalize: normalize, fields: erSchemaFields(schema.Document)})
	}
	return out, nil
}

// erKeyField returns the one column a matching key names in a schema. Several
// columns sharing a matchKey, or a grouped column, would need the comparison
// rules of the real service that the simulator does not have.
func erKeyField(fields map[string]erField, key string) (erField, bool, error) {
	var found []erField
	for _, f := range fields {
		if f.matchKey == key {
			found = append(found, f)
		}
	}
	switch {
	case len(found) == 0:
		return erField{}, false, nil
	case len(found) > 1:
		return erField{}, false, erRefuse("The matching key %q names several columns of one schema mapping; the simulator compares only one column per key.", key)
	case found[0].group != "":
		return erField{}, false, erRefuse("The matching key %q names the grouped column %q; grouped columns are not compared by the simulator.", key, found[0].name)
	}
	return found[0], true, nil
}

// erCheckKeys requires every matching key to be defined in the input schemas
// ("The MatchingKeys must have been defined in the SchemaMapping").
func erCheckKeys(document map[string]any, sources []erSource) error {
	techniques, _ := document["resolutionTechniques"].(map[string]any)
	props, _ := techniques["ruleBasedProperties"].(map[string]any)
	for _, rule := range erList(props["rules"]) {
		keys, _ := rule["matchingKeys"].([]any)
		for _, key := range keys {
			defined := false
			for _, source := range sources {
				_, ok, err := erKeyField(source.fields, erText(key))
				if err != nil {
					return err
				}
				defined = defined || ok
			}
			if !defined {
				return erRefuse("The matching key %q is not defined as a matchKey in any input schema mapping.", erText(key))
			}
		}
	}
	return nil
}

func erCheckWorkflowRow(db querier, r row) error {
	sources, err := erSources(db, r.Region, r.Document)
	if err != nil {
		return err
	}
	return erCheckKeys(r.Document, sources)
}

// erCheckWorkflowCreate is the Resource.CheckCreate hook of a workflow.
func erCheckWorkflowCreate(tx querier, r row) error { return erCheckWorkflowRow(tx, r) }

// erWorkflowsUsing counts the workflows whose input sources name a schema.
func erWorkflowsUsing(db querier, region, schema string) (int, error) {
	workflows, err := list(db, erModel, region, "matchingWorkflow", "")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, w := range workflows {
		for _, source := range erList(w.Document["inputSourceConfig"]) {
			if erText(source["schemaName"]) == schema {
				n++
				break
			}
		}
	}
	return n, nil
}

// erCheckSchemaDelete is the Op.CheckDelete hook of DeleteSchemaMapping: the
// official operation fails while a workflow references the schema.
func erCheckSchemaDelete(db querier, r row) error {
	n, err := erWorkflowsUsing(db, r.Region, r.Name)
	if err != nil {
		return err
	}
	if n > 0 {
		return &fault{kind: "conflict", message: "The schema mapping is used by a matching workflow and cannot be deleted."}
	}
	return nil
}

// erUpdating runs inside the update transaction of an Entity Resolution row.
func (q *request) erUpdating(tx *sql.Tx, r row) error {
	switch r.Kind {
	case "schemaMapping":
		n, err := erWorkflowsUsing(tx, r.Region, r.Name)
		if err != nil {
			return err
		}
		if n > 0 {
			return &fault{kind: "conflict", message: "A schema mapping that a matching workflow uses cannot be updated."}
		}
	case "matchingWorkflow":
		if err := erCheckWorkflowRow(tx, r); err != nil {
			return err
		}
		previous, err := findARN(tx, erModel, r.ARN)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Submitted records name an input source and the schema that read them.
		kept := map[string]string{}
		for _, source := range erList(r.Document["inputSourceConfig"]) {
			kept[erText(source["inputSourceARN"])] = erText(source["schemaName"])
		}
		for _, source := range erList(previous.Document["inputSourceConfig"]) {
			arn := erText(source["inputSourceARN"])
			if schema, ok := kept[arn]; ok && schema == erText(source["schemaName"]) {
				continue
			}
			var n int
			if err := tx.QueryRow("SELECT count(*) FROM aws_er_records WHERE workflow=? AND source=?", r.ARN, arn).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return erRefuse("The input source %s holds submitted records; keep it with the same schema mapping.", arn)
			}
		}
	}
	return nil
}

// erReplaceWorkflow makes UpdateMatchingWorkflow replace the stored
// configuration: every required member is in the request, and an optional one
// the request omits is removed instead of silently kept.
func erReplaceWorkflow(document, supplied map[string]any) error {
	for _, member := range []string{"description", "incrementalRunConfig"} {
		if _, ok := supplied[member]; !ok {
			delete(document, member)
		}
	}
	return nil
}

// erWorkflowProjection adds the list-summary member derived from the stored
// technique and removes nothing else.
func erWorkflowProjection(document map[string]any) {
	techniques, _ := document["resolutionTechniques"].(map[string]any)
	if kind, ok := techniques["resolutionType"]; ok {
		document["resolutionType"] = kind
	}
}

// erHasWorkflows reports whether a workflow names the schema mapping. It is
// derived from the live workflow rows, so it cannot drift from them.
func (q *request) erHasWorkflows(r row) bool {
	n, err := erWorkflowsUsing(mskReader{q.ctx, q.e.store.db}, r.Region, r.Name)
	if err != nil && q.erFailure == nil {
		// The projection cannot return an error; execute reports it as the answer.
		q.erFailure = err
	}
	return err == nil && n > 0
}

// erNormalize applies the simulator's approximation of the documented
// normalization, which exists only for NAME, ADDRESS, PHONE and EMAIL_ADDRESS.
func erNormalize(field erField, value string) string {
	if field.hashed {
		return value
	}
	switch field.kind {
	case "NAME", "ADDRESS", "EMAIL_ADDRESS":
		return strings.ToLower(erSpaces.ReplaceAllString(strings.TrimSpace(value), " "))
	case "PHONE", "PHONE_NUMBER":
		return erNotDigit.ReplaceAllString(value, "")
	}
	return value
}

// erKeyValue is the comparable value of one matching key of a record, or
// false when the record has no non-empty value for it.
func erKeyValue(source erSource, attrs map[string]string, key string) (string, bool) {
	field, ok, err := erKeyField(source.fields, key)
	if err != nil || !ok {
		return "", false
	}
	value, present := attrs[field.name]
	if source.normalize {
		value = erNormalize(field, value)
	}
	return value, present && value != ""
}

type erRecord struct {
	source, id, matchID, rule string
	seq                       int64
	attrs                     map[string]string
}

func erMatchID(workflow, source, id string) string {
	sum := sha256.Sum256([]byte(workflow + "\x00" + source + "\x00" + id))
	return hex.EncodeToString(sum[:16])
}

// A surviving group can retain the ID derived from a deleted member.
// Reusing that member's key for an unrelated record must not join the groups.
func erUnusedMatchID(workflow, source, id string, used map[string]bool) string {
	candidate := erMatchID(workflow, source, id)
	for attempt := 1; used[candidate]; attempt++ {
		candidate = erMatchID(workflow, source, fmt.Sprintf("%s\x00%d", id, attempt))
	}
	return candidate
}

// erGenerateCheck refuses the processing types that need background work.
func erGenerateCheck(input map[string]any) error {
	if kind := erText(input["processingType"]); kind != "" && kind != "CONSISTENT" {
		return erRefuse("Only the CONSISTENT processingType is supported: the simulator has no background processing.")
	}
	return nil
}

// erGenerateMatchID implements GenerateMatchId for a rule-based workflow.
func erGenerateMatchID(q *request) (map[string]any, error) {
	name := erText(q.input["workflowName"])
	arn := q.formatARN(q.b.spec.resource("matchingWorkflow"), name, name, nil)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	records, _ := q.input["records"].([]any)
	if len(records) != 1 {
		return nil, erRefuse("Exactly one record is accepted per request.")
	}
	input, _ := records[0].(map[string]any)
	sourceARN, uniqueID := erText(input["inputSourceARN"]), erText(input["uniqueId"])
	attrs := map[string]string{}
	given, _ := input["recordAttributeMap"].(map[string]any)
	for key, value := range given {
		attrs[key] = erText(value)
	}
	var group []erRecord
	err := q.commit(func(tx *sql.Tx) error {
		workflow, err := findARN(tx, erModel, arn)
		if errors.Is(err, sql.ErrNoRows) {
			return &fault{kind: "notfound", message: fmt.Sprintf("The matching workflow %s does not exist.", name)}
		}
		if err != nil {
			return err
		}
		techniques, _ := workflow.Document["resolutionTechniques"].(map[string]any)
		props, _ := techniques["ruleBasedProperties"].(map[string]any)
		if erText(props["matchPurpose"]) == "INDEXING" {
			return erRefuse("The workflow indexes records without generating IDs; GenerateMatchId needs IDENTIFIER_GENERATION.")
		}
		sources, err := erSources(tx, q.region, workflow.Document)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(sources, func(s erSource) bool { return s.arn == sourceARN })
		if index < 0 {
			return erRefuse("The input source %s is not an input source of the workflow.", sourceARN)
		}
		for key := range attrs {
			if _, ok := sources[index].fields[key]; !ok {
				return erRefuse("The attribute %q is not a field of the schema mapping %s.", key, sources[index].schema)
			}
		}
		stored, err := erRecords(tx, arn)
		if err != nil {
			return err
		}
		for _, r := range stored {
			if r.source == sourceARN && r.id == uniqueID {
				// An existing record keeps its group and rule.
				group = erGroup(stored, r.matchID)
				return nil
			}
		}
		if len(stored) >= erMaxRecords {
			return erRefuse("The simulator keeps at most %d records per workflow.", erMaxRecords)
		}
		fresh := erRecord{source: sourceARN, id: uniqueID, attrs: attrs}
		rules := erList(props["rules"])
		matched := map[int]bool{}
		for _, rule := range rules {
			keys, _ := rule["matchingKeys"].([]any)
			var values []string
			usable := true
			for _, key := range keys {
				value, ok := erKeyValue(sources[index], attrs, erText(key))
				values = append(values, value)
				usable = usable && ok
			}
			if !usable {
				continue
			}
			for i, other := range stored {
				if erAgrees(sources, other, keys, values) {
					if len(matched) == 0 {
						fresh.rule = erText(rule["ruleName"])
					}
					matched[i] = true
				}
			}
		}
		if len(matched) == 0 {
			used := make(map[string]bool, len(stored))
			for _, record := range stored {
				used[record.matchID] = true
			}
			fresh.matchID = erUnusedMatchID(arn, sourceARN, uniqueID, used)
		} else {
			// The group holding the earliest submitted record of all merged groups
			// survives; that record is the founder of its group.
			merged := map[string]bool{}
			for i := range matched {
				merged[stored[i].matchID] = true
			}
			first := -1
			for i := range stored {
				if merged[stored[i].matchID] && (first < 0 || stored[i].seq < stored[first].seq) {
					first = i
				}
			}
			fresh.matchID = stored[first].matchID
			for id := range merged {
				if id == fresh.matchID {
					continue
				}
				if _, err := tx.ExecContext(q.ctx, "UPDATE aws_er_records SET match_id=? WHERE workflow=? AND match_id=?", fresh.matchID, arn, id); err != nil {
					return err
				}
				for i := range stored {
					if stored[i].matchID == id {
						stored[i].matchID = fresh.matchID
					}
				}
			}
		}
		fresh.seq = 1
		if len(stored) > 0 {
			fresh.seq = stored[len(stored)-1].seq + 1
		}
		raw, err := json.Marshal(attrs)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_er_records(workflow,source,unique_id,seq,attrs,match_id,match_rule) VALUES(?,?,?,?,?,?,?)",
			arn, sourceARN, uniqueID, fresh.seq, string(raw), fresh.matchID, fresh.rule)); err != nil {
			return err
		}
		group = erGroup(append(stored, fresh), fresh.matchID)
		return nil
	})
	if err != nil {
		return nil, err
	}
	matchRule := ""
	for _, r := range group {
		if r.source == sourceARN && r.id == uniqueID {
			matchRule = r.rule
		}
	}
	members := make([]any, 0, len(group))
	for _, r := range group {
		members = append(members, map[string]any{"inputSourceARN": r.source, "recordId": r.id})
	}
	out := map[string]any{
		"matchGroups":   []any{map[string]any{"records": members, "matchId": group[0].matchID, "matchRule": matchRule}},
		"failedRecords": []any{},
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("invalid entity resolution output")
	}
	return value.(map[string]any), nil
}

// erAgrees reports whether a stored record has the same value for every key.
func erAgrees(sources []erSource, other erRecord, keys []any, values []string) bool {
	index := slices.IndexFunc(sources, func(s erSource) bool { return s.arn == other.source })
	if index < 0 {
		return false
	}
	for i, key := range keys {
		value, ok := erKeyValue(sources[index], other.attrs, erText(key))
		if !ok || value != values[i] {
			return false
		}
	}
	return true
}

func erGroup(all []erRecord, matchID string) []erRecord {
	var out []erRecord
	for _, r := range all {
		if r.matchID == matchID {
			out = append(out, r)
		}
	}
	return out
}

func erRecords(db querier, workflow string) ([]erRecord, error) {
	rows, err := db.Query("SELECT source,unique_id,seq,attrs,match_id,match_rule FROM aws_er_records WHERE workflow=? ORDER BY seq", workflow)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []erRecord
	for rows.Next() {
		var r erRecord
		var raw string
		if err := rows.Scan(&r.source, &r.id, &r.seq, &raw, &r.matchID, &r.rule); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &r.attrs); err != nil {
			return nil, errors.New("stored entity resolution record is corrupt")
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
