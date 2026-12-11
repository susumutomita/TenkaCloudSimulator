package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Documented Amazon Keyspaces quotas (developer guide, "Quotas for Amazon
// Keyspaces (for Apache Cassandra)"). The per-Region counts span every
// keyspace of the Region.
const (
	keyspacesRegionLimit   = 256 // keyspaces, tables and user-defined types per Region, each
	keyspacesTablesPerType = 100 // tables that can reference the same type
	keyspacesTypesPerTable = 50  // types that a table can reference
	keyspacesTypeNesting   = 8   // level of nesting of user-defined types
	keyspacesTypeChildren  = 10  // direct child types per type
	keyspacesTypeParents   = 10  // direct parent types per type
	keyspacesFrozenNesting = 8   // nested frozen collections
)

// keyspacesResourceARN is the ARN of a keyspace or a table, the two resource
// types of the service that the simulator stores and tags.
var keyspacesResourceARN = regexp.MustCompile(`^arn:aws:cassandra:[a-z0-9-]+:[0-9]{12}:/keyspace/[A-Za-z0-9_]+/(table/[A-Za-z0-9_]+)?$`)

// keyspacesTagText is the documented character set of tag keys and values:
// letters, white space, numbers and + - = . _ : /.
var keyspacesTagText = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-]+$`)

func keyspacesQuota(format string, args ...any) error {
	return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf(format, args...)}
}

// keyspacesTags applies the documented tag restrictions to a tag list.
func keyspacesTags(value any) error {
	tags, _ := value.([]any)
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		key, text := dataText(tag["key"]), dataText(tag["value"])
		if strings.HasPrefix(key, "aws:") {
			return Failure("ValidationException", "Tag keys cannot start with aws:.")
		}
		if !keyspacesTagText.MatchString(key) || !keyspacesTagText.MatchString(text) {
			return Failure("ValidationException", "Tag keys and values may contain letters, white space, numbers and + - = . _ : / only.")
		}
	}
	return nil
}

// keyspacesTagTarget refuses an ARN that is not a keyspace or a table.
func keyspacesTagTarget(input map[string]any) error {
	if !keyspacesResourceARN.MatchString(dataText(input["resourceArn"])) {
		return Failure("ValidationException", "resourceArn must be the ARN of a keyspace or a table; user-defined types have no ARN and streams do not exist.")
	}
	return nil
}

func keyspacesTagInput(input map[string]any) error {
	if err := keyspacesTagTarget(input); err != nil {
		return err
	}
	return keyspacesTags(input["tags"])
}

// keyspacesSystemTable returns the IAM resource of the system table that
// holds the metadata a read operation returns.
func keyspacesSystemTable(table string) func(*request, string) string {
	return func(q *request, _ string) string { return q.keyspacesSystemARN(table) }
}

func (q *request) keyspacesSystemARN(table string) string {
	return "arn:aws:cassandra:" + q.region + ":" + q.e.cfg.Account + ":/keyspace/system_schema_mcs/table/" + table
}

// keyspacesOwningKeyspace is the IAM resource of the type operations: a
// user-defined type has no ARN and is authorized on its keyspace.
func keyspacesOwningKeyspace(q *request, _ string) string {
	return "arn:aws:cassandra:" + q.region + ":" + q.e.cfg.Account + ":/keyspace/" + dataText(q.input["keyspaceName"]) + "/"
}

func (q *request) keyspacesTableARN(keyspace, table string) string {
	return "arn:aws:cassandra:" + q.region + ":" + q.e.cfg.Account + ":/keyspace/" + keyspace + "/table/" + table
}

// keyspacesTypeRefs returns the user-defined types a stored CQL type names.
// A word is a collection keyword only where it opens a parameter list with
// "<"; any other word that is not a scalar type names a user-defined type,
// so a type called list, set, map, tuple or frozen is resolved like any other.
// Words are separated by the white space that keyspacesCQLType trims.
func keyspacesTypeRefs(text any) []string {
	refs := []string{}
	value := strings.ToLower(dataText(text))
	start := -1
	for i := 0; i <= len(value); {
		c, size := utf8.DecodeRuneInString(value[i:])
		if i < len(value) && c != '<' && c != '>' && c != ',' && !unicode.IsSpace(c) {
			if start < 0 {
				start = i
			}
			i += size
			continue
		}
		if start >= 0 {
			word := value[start:i]
			start = -1
			next := strings.TrimLeftFunc(value[i:], unicode.IsSpace)
			if !strings.HasPrefix(next, "<") && !slices.Contains(keyspacesScalars, word) && !slices.Contains(refs, word) {
				refs = append(refs, word)
			}
		}
		i += max(size, 1)
	}
	return refs
}

// keyspacesDefinitionRefs returns the user-defined types named by a list of
// column or field definitions as it is stored.
func keyspacesDefinitionRefs(definitions any) []string {
	refs := []string{}
	items, _ := definitions.([]any)
	for _, item := range items {
		definition, _ := item.(map[string]any)
		for _, ref := range keyspacesTypeRefs(definition["type"]) {
			if !slices.Contains(refs, ref) {
				refs = append(refs, ref)
			}
		}
	}
	return refs
}

func keyspacesTableRefs(table row) []string {
	schema, _ := table.Document["schemaDefinition"].(map[string]any)
	return keyspacesDefinitionRefs(schema["allColumns"])
}

func keyspacesFieldRefs(udt row) []string {
	return keyspacesDefinitionRefs(udt.Document["fieldDefinitions"])
}

func keyspacesRegionCount(tx querier, region, kind string) (int, error) {
	var n int
	err := tx.QueryRow("SELECT COUNT(*) FROM aws_catalog_resources WHERE service='keyspaces' AND region=? AND kind=?", region, kind).Scan(&n)
	return n, err
}

// keyspacesKnownTypes requires every referenced type to exist in the keyspace
// and returns the keyspace's types by name.
func keyspacesKnownTypes(tx querier, region, keyspace string, refs []string) (map[string]row, error) {
	rows, err := list(tx, "keyspaces", region, "type", keyspace)
	if err != nil {
		return nil, err
	}
	types := map[string]row{}
	for _, r := range rows {
		types[r.Name] = r
	}
	for _, ref := range refs {
		if _, ok := types[ref]; !ok {
			return nil, invalid("The user-defined type %s does not exist in the keyspace %s.", ref, keyspace)
		}
	}
	return types, nil
}

// keyspacesTableUses applies the quotas of a table that references the given
// types: types per table, and tables per type counting the other tables.
func keyspacesTableUses(tx querier, region, keyspace, table string, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	if _, err := keyspacesKnownTypes(tx, region, keyspace, refs); err != nil {
		return err
	}
	if len(refs) > keyspacesTypesPerTable {
		return keyspacesQuota("A table can reference at most %d user-defined types.", keyspacesTypesPerTable)
	}
	tables, err := list(tx, "keyspaces", region, "table", keyspace)
	if err != nil {
		return err
	}
	named := make([][]string, 0, len(tables))
	for _, other := range tables {
		if other.Name != table {
			named = append(named, keyspacesTableRefs(other))
		}
	}
	for _, ref := range refs {
		users := 0
		for _, uses := range named {
			if slices.Contains(uses, ref) {
				users++
			}
		}
		if users >= keyspacesTablesPerType {
			return keyspacesQuota("At most %d tables can reference the user-defined type %s.", keyspacesTablesPerType, ref)
		}
	}
	return nil
}

// keyspacesNewTable runs in the transaction that inserts a table.
func keyspacesNewTable(tx querier, r row) error {
	count, err := keyspacesRegionCount(tx, r.Region, "table")
	if err != nil {
		return err
	}
	if count >= keyspacesRegionLimit {
		return keyspacesQuota("A Region holds at most %d tables across all keyspaces.", keyspacesRegionLimit)
	}
	return keyspacesTableUses(tx, r.Region, r.Parent, r.Name, keyspacesTableRefs(r))
}

// keyspacesDepths returns, for every type of a keyspace, the number of
// user-defined types on the longest chain of nested types that starts at it.
// Each type is visited once, so the cost grows with the number of references,
// not with the number of paths. A type on a cycle counts as over the nesting
// limit. Only rows stored by an earlier release form cycles: CreateType
// refuses a type that would close one with them.
func keyspacesDepths(fields map[string][]string) map[string]int {
	depths := map[string]int{}
	visiting := map[string]bool{}
	var depth func(name string) int
	depth = func(name string) int {
		if d, ok := depths[name]; ok {
			return d
		}
		if visiting[name] {
			return keyspacesTypeNesting
		}
		visiting[name] = true
		deepest := 0
		for _, ref := range fields[name] {
			if _, ok := fields[ref]; ok {
				deepest = max(deepest, depth(ref))
			}
		}
		delete(visiting, name)
		depths[name] = min(1+deepest, keyspacesTypeNesting+1)
		return depths[name]
	}
	for name := range fields {
		depth(name)
	}
	return depths
}

// keyspacesNewType runs in the transaction that inserts a user-defined type.
func keyspacesNewType(tx querier, r row) error {
	count, err := keyspacesRegionCount(tx, r.Region, "type")
	if err != nil {
		return err
	}
	if count >= keyspacesRegionLimit {
		return keyspacesQuota("A Region holds at most %d user-defined types across all keyspaces.", keyspacesRegionLimit)
	}
	refs := keyspacesFieldRefs(r)
	types, err := keyspacesKnownTypes(tx, r.Region, r.Parent, refs)
	if err != nil {
		return err
	}
	if len(refs) > keyspacesTypeChildren {
		return keyspacesQuota("A user-defined type can have at most %d direct child types.", keyspacesTypeChildren)
	}
	fields := map[string][]string{}
	for name, other := range types {
		fields[name] = keyspacesFieldRefs(other)
	}
	// An earlier release could store types that name this one before it
	// existed. With the new type in place their chains get longer, and one
	// that this type names in turn would become a cycle: refuse any chain the
	// new type makes deeper than the limit, but not one that already was.
	before := keyspacesDepths(fields)
	fields[r.Name] = refs
	for name, depth := range keyspacesDepths(fields) {
		if depth > keyspacesTypeNesting && (name == r.Name || before[name] <= keyspacesTypeNesting) {
			return keyspacesQuota("User-defined types can be nested at most %d levels deep.", keyspacesTypeNesting)
		}
	}
	for _, ref := range append(slices.Clone(refs), r.Name) {
		parents := 0
		for name, named := range fields {
			if name != r.Name && slices.Contains(named, ref) {
				parents++
			}
		}
		// The new type is one more parent of each type it names.
		if ref != r.Name {
			parents++
		}
		if parents > keyspacesTypeParents {
			return keyspacesQuota("The user-defined type %s can have at most %d direct parent types.", ref, keyspacesTypeParents)
		}
	}
	return nil
}

// keyspacesTypeUsers returns the tables and the types of a keyspace that
// name the given type, each in creation order.
func keyspacesTypeUsers(tx querier, region, keyspace, name string) ([]any, []any, error) {
	tables, parents := []any{}, []any{}
	rows, err := list(tx, "keyspaces", region, "table", keyspace)
	if err != nil {
		return nil, nil, err
	}
	for _, table := range rows {
		if slices.Contains(keyspacesTableRefs(table), name) {
			tables = append(tables, table.Name)
		}
	}
	if rows, err = list(tx, "keyspaces", region, "type", keyspace); err != nil {
		return nil, nil, err
	}
	for _, other := range rows {
		if slices.Contains(keyspacesFieldRefs(other), name) {
			parents = append(parents, other.Name)
		}
	}
	return tables, parents, nil
}

// keyspacesTypeInUse refuses deleting a type that a table or another type uses.
func keyspacesTypeInUse(_ *request, tx querier, r row) error {
	tables, parents, err := keyspacesTypeUsers(tx, r.Region, r.Parent, r.Name)
	if err != nil {
		return err
	}
	// A type that names itself, which only an earlier release could store,
	// does not keep itself from being deleted.
	parents = slices.DeleteFunc(parents, func(name any) bool { return name == r.Name })
	if len(tables)+len(parents) > 0 {
		return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("The user-defined type %s is used by %d tables and %d types of the keyspace.", r.Name, len(tables), len(parents))}
	}
	return nil
}

func (q *request) keyspacesMissing(what string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: what + " does not exist."}
}

func (q *request) keyspacesProject(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(q.official.Output, value, 0)
	return out.(map[string]any), nil
}

// keyspacesGetTable authorizes Select on the table and on the system table
// that holds table metadata, then reads the table with one query.
func keyspacesGetTable(q *request) (map[string]any, error) {
	keyspace, name := dataText(q.input["keyspaceName"]), dataText(q.input["tableName"])
	if err := q.authorize(q.keyspacesSystemARN("tables")); err != nil {
		return nil, err
	}
	if err := q.authorize(q.keyspacesTableARN(keyspace, name)); err != nil {
		return nil, err
	}
	r, err := findBy(q.e.store.db, "keyspaces", q.region, "table", keyspace, name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, q.keyspacesMissing("The table " + keyspace + "." + name)
	}
	if err != nil {
		return nil, err
	}
	keyspacesTableDefaults(r.Document)
	return q.output(r, nil), nil
}

// keyspacesTableDefaults fills the members that the get-table example of
// "Create a table in Amazon Keyspaces" reports for a table created without
// them: an empty comment, a default time to live of 0, no static columns and,
// for a table that was always on-demand, its creation time as the last change
// to PAY_PER_REQUEST. Nothing is stored; rows of every release are read alike.
func keyspacesTableDefaults(document map[string]any) {
	if _, ok := document["comment"]; !ok {
		document["comment"] = map[string]any{"message": ""}
	}
	if _, ok := document["defaultTimeToLive"]; !ok {
		document["defaultTimeToLive"] = int64(0)
	}
	if schema, ok := document["schemaDefinition"].(map[string]any); ok {
		if _, ok := schema["staticColumns"]; !ok {
			schema["staticColumns"] = []any{}
		}
	}
	capacity, _ := document["capacitySpecification"].(map[string]any)
	created, ok := document["creationTimestamp"]
	if _, set := capacity["lastUpdateToPayPerRequestTimestamp"]; capacity != nil && ok && !set && capacity["throughputMode"] == "PAY_PER_REQUEST" {
		capacity["lastUpdateToPayPerRequestTimestamp"] = created
	}
}

// keyspacesGetType reads a type and the tables and types that use it in one
// read transaction.
func keyspacesGetType(q *request) (map[string]any, error) {
	keyspace, name := dataText(q.input["keyspaceName"]), dataText(q.input["typeName"])
	if err := q.authorize(q.keyspacesSystemARN("types")); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	r, err := findBy(tx, "keyspaces", q.region, "type", keyspace, name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, q.keyspacesMissing("The type " + keyspace + "." + name)
	}
	if err != nil {
		return nil, err
	}
	tables, parents, err := keyspacesTypeUsers(tx, q.region, keyspace, name)
	if err != nil {
		return nil, err
	}
	document := map[string]any{}
	for key, value := range r.Document {
		document[key] = value
	}
	document["directReferringTables"], document["directParentTypes"] = tables, parents
	delete(document, "maxNestingDepth")
	return q.keyspacesProject(document)
}

// keyspacesAlterTable changes one setting of a table or adds columns.
func keyspacesAlterTable(q *request) (map[string]any, error) {
	keyspace, name := dataText(q.input["keyspaceName"]), dataText(q.input["tableName"])
	if err := q.authorize(q.keyspacesTableARN(keyspace, name)); err != nil {
		return nil, err
	}
	r, err := findBy(q.e.store.db, "keyspaces", q.region, "table", keyspace, name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, q.keyspacesMissing("The table " + keyspace + "." + name)
	}
	if err != nil {
		return nil, err
	}
	for _, member := range []string{"encryptionSpecification", "pointInTimeRecovery", "ttl", "defaultTimeToLive", "clientSideTimestamps"} {
		if value, ok := q.input[member]; ok {
			r.Document[member] = stored(value)
		}
	}
	if capacity, ok := q.input["capacitySpecification"].(map[string]any); ok {
		previous, _ := r.Document["capacitySpecification"].(map[string]any)
		next, _ := stored(capacity).(map[string]any)
		if last, ok := previous["lastUpdateToPayPerRequestTimestamp"]; ok {
			next["lastUpdateToPayPerRequestTimestamp"] = last
		}
		if capacity["throughputMode"] == "PAY_PER_REQUEST" && previous["throughputMode"] == "PROVISIONED" {
			next["lastUpdateToPayPerRequestTimestamp"] = q.now().Format(time.RFC3339Nano)
		}
		r.Document["capacitySpecification"] = next
	}
	added, _ := q.input["addColumns"].([]any)
	if len(added) > 0 {
		schema, _ := r.Document["schemaDefinition"].(map[string]any)
		columns, _ := schema["allColumns"].([]any)
		if schema == nil {
			return nil, errors.New("stored keyspaces table has no schema definition")
		}
		existing := map[string]bool{}
		for _, item := range columns {
			column, _ := item.(map[string]any)
			existing[strings.ToLower(dataText(column["name"]))] = true
		}
		for _, item := range added {
			column := item.(map[string]any)
			if existing[strings.ToLower(column["name"].(string))] {
				return nil, invalid("The column %s already exists in the table.", column["name"])
			}
			columns = append(columns, stored(column))
		}
		schema["allColumns"] = columns
	}
	if err := q.commit(func(tx *sql.Tx) error {
		// The generation check of updateRow makes the row read above the one
		// that is written; type references are resolved in this transaction.
		if err := updateRow(tx, r); err != nil {
			return err
		}
		if len(added) == 0 {
			return nil
		}
		return keyspacesTableUses(tx, r.Region, r.Parent, r.Name, keyspacesTableRefs(r))
	}); err != nil {
		return nil, err
	}
	return q.keyspacesProject(map[string]any{"resourceArn": r.ARN})
}

// keyspacesTagged authorizes the documented actions on a keyspace or table
// ARN and returns its row in the request's Region.
func (q *request) keyspacesTagged(actions ...string) (row, error) {
	arn := dataText(q.input["resourceArn"])
	for _, action := range actions {
		if err := q.authorizeAction("cassandra:"+action, arn); err != nil {
			return row{}, err
		}
	}
	r, err := findARN(q.e.store.db, "keyspaces", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Region != q.region {
		return row{}, q.keyspacesMissing("The resource " + arn)
	}
	return r, err
}

// keyspacesTag adds tags after the Alter check that TagResource also needs.
func keyspacesTag(q *request) (map[string]any, error) {
	if err := q.authorizeAction("cassandra:Alter", dataText(q.input["resourceArn"])); err != nil {
		return nil, err
	}
	return q.executeKind()
}

// keyspacesUntag removes the given tags. Each pair must equal a tag of the
// resource; otherwise nothing is removed.
func keyspacesUntag(q *request) (map[string]any, error) {
	r, err := q.keyspacesTagged("Alter", "UntagResource")
	if err != nil {
		return nil, err
	}
	for _, item := range q.input["tags"].([]any) {
		tag := item.(map[string]any)
		key := tag["key"].(string)
		if value, ok := r.Tags[key]; !ok || value != tag["value"] {
			return nil, invalid("The resource has no tag %s with the given value.", key)
		}
	}
	for _, item := range q.input["tags"].([]any) {
		delete(r.Tags, item.(map[string]any)["key"].(string))
	}
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, r) }); err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// keyspacesListTags pages through the tags of a keyspace or table by key.
func keyspacesListTags(q *request) (map[string]any, error) {
	if err := q.authorizeAction("cassandra:Select", q.keyspacesSystemARN("tags")); err != nil {
		return nil, err
	}
	r, err := q.keyspacesTagged("Select")
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(r.Tags))
	for key := range r.Tags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	start := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		after, valid := pageAfter(token, q.op.Name, q.region, r.ARN)
		if !valid || after > int64(len(keys)) {
			return nil, invalid("Invalid pagination token for this request.")
		}
		start = after
	}
	end := int64(len(keys))
	if limit, ok := q.input["maxResults"].(int64); ok && start+limit < end {
		end = start + limit
	}
	tags := []any{}
	for _, key := range keys[start:end] {
		tags = append(tags, map[string]any{"key": key, "value": r.Tags[key]})
	}
	out := map[string]any{"tags": tags}
	if end < int64(len(keys)) {
		out["nextToken"] = pageToken(q.op.Name, q.region, r.ARN, end)
	}
	return q.keyspacesProject(out)
}
