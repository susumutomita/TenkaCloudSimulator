package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// AWS IoT FleetWise: signal catalogs with their nodes, vehicle models (model
// manifests), decoder manifests, vehicles, fleet membership and data
// collection campaigns. Resources are rows of aws_catalog_resources; the
// lists a resource holds (nodes, model nodes, signal decoders, network
// interfaces) live in their own tables keyed by the row id, so a resource
// deleted and created again under the same name starts empty. The pinned
// model has no ingestion operation and no Edge Agent checks in;
// fleetwise_telemetry.go applies the campaigns to samples of the operator.

const fwModel = "iotfleetwise"

const fwSchema = `CREATE TABLE IF NOT EXISTS aws_fleetwise_nodes(
	owner TEXT NOT NULL, fqn TEXT NOT NULL, kind TEXT NOT NULL, node TEXT NOT NULL,
	PRIMARY KEY(owner, fqn));
CREATE TABLE IF NOT EXISTS aws_fleetwise_model_nodes(
	owner TEXT NOT NULL, fqn TEXT NOT NULL, PRIMARY KEY(owner, fqn));
CREATE TABLE IF NOT EXISTS aws_fleetwise_decoders(
	owner TEXT NOT NULL, fqn TEXT NOT NULL, interface_id TEXT NOT NULL, decoder TEXT NOT NULL,
	PRIMARY KEY(owner, fqn));
CREATE TABLE IF NOT EXISTS aws_fleetwise_interfaces(
	owner TEXT NOT NULL, interface_id TEXT NOT NULL, interface TEXT NOT NULL,
	PRIMARY KEY(owner, interface_id));`

const (
	// Documented quotas ("AWS IoT FleetWise endpoints and quotas").
	fwMaxCatalogNodes    = 5000 // nodes in a signal catalog
	fwMaxDecoderPerModel = 100  // decoder manifests for a model manifest
	fwMaxFleetVehicles   = 2000 // vehicles in a fleet
	fwMaxCampaignSignals = 500  // signals in a campaign
	// AWS IoT Core quota for things, which CreateVehicle may create; the iot
	// model keeps the same live limit for its thing kind.
	fwPageSize    = 100   // list page when maxResults is absent (a simulator choice)
	fwMaxVehicles = 10000 // vehicles per Region (a simulator choice; no quota is documented)
)

func (e *Engine) initFleetWise() error {
	_, err := e.store.db.Exec(fwSchema)
	return err
}

// fwFault is a modeled FleetWise exception whose required members are set.
func fwFault(kind, code, message, resourceID, resourceType string) error {
	fields := map[string]any{"resourceId": resourceID, "resourceType": resourceType}
	if code == "ConflictException" {
		fields = map[string]any{"resource": resourceID, "resourceType": resourceType}
	}
	return &fault{kind: kind, code: code, message: message, fields: fields}
}

func fwNotFound(kind, id string) error {
	return fwFault("notfound", "ResourceNotFoundException", fmt.Sprintf("The %s %s does not exist.", kind, id), id, kind)
}

func fwInvalid(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...))
}

func fwTime(t time.Time) string { return t.Format(time.RFC3339Nano) }

// fwGeneric runs a generic catalog operation and gives its missing,
// conflicting and over-limit refusals the members the model requires.
func fwGeneric(run func(*request) (map[string]any, error)) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		out, err := run(q)
		var f *fault
		if errors.As(err, &f) && f.fields == nil {
			id := q.identifier()
			if id == "" {
				id = dataText(q.input[q.resource().NameMember])
			}
			switch f.kind {
			case "notfound":
				f.code, f.fields = "ResourceNotFoundException", map[string]any{"resourceId": id, "resourceType": q.resource().Kind}
			case "limit":
				f.code, f.fields = "LimitExceededException", map[string]any{"resourceId": id, "resourceType": q.resource().Kind}
			case "conflict":
				f.code, f.fields = "ConflictException", map[string]any{"resource": id, "resourceType": q.resource().Kind}
			case "dependents":
				if f.code == "ConflictException" {
					f.fields = map[string]any{"resource": id, "resourceType": q.resource().Kind}
				}
			}
		}
		return out, err
	}
}

var (
	fwCreate = fwGeneric(func(q *request) (map[string]any, error) { return q.create(0) })
	fwRead   = fwGeneric(func(q *request) (map[string]any, error) { return q.read() })
	fwList   = fwGeneric(func(q *request) (map[string]any, error) { return q.list() })
	fwDelete = fwGeneric(func(q *request) (map[string]any, error) { return q.remove() })
	fwUpdate = fwGeneric(func(q *request) (map[string]any, error) { return q.update() })
)

// ---- Nodes ----

// fwNodeKinds are the node members the simulator stores; custom structs and
// properties (vision system data, a gated feature) are refused.
var fwNodeKinds = []string{"branch", "sensor", "actuator", "attribute"}

// fwNode reads one Node union: its member name, fully qualified name and
// body. The model decoder admits exactly one member of the union.
func fwNode(value any) (string, string, map[string]any, error) {
	var kind string
	var fields map[string]any
	for member, body := range value.(map[string]any) {
		kind, fields = member, body.(map[string]any)
	}
	fqn := dataText(fields["fullyQualifiedName"])
	if !slices.Contains(fwNodeKinds, kind) {
		return "", "", nil, fwInvalid("Custom structs and properties (vision system data) are not supported by the simulator: %s.", fqn)
	}
	if dataType := dataText(fields["dataType"]); dataType == "STRUCT" || dataType == "STRUCT_ARRAY" {
		return "", "", nil, fwInvalid("Node %s: STRUCT and STRUCT_ARRAY data types (vision system data) are not supported by the simulator.", fqn)
	}
	if _, ok := fields["structFullyQualifiedName"]; ok {
		return "", "", nil, fwInvalid("Node %s: structFullyQualifiedName (vision system data) is not supported by the simulator.", fqn)
	}
	return kind, fqn, fields, nil
}

// fwCheckNodes validates node lists of a request: supported kinds and no
// fully qualified name twice across them.
func fwCheckNodes(input map[string]any, members ...string) error {
	if err := fwNoControl(input); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, member := range members {
		nodes, _ := input[member].([]any)
		for _, value := range nodes {
			_, fqn, _, err := fwNode(value)
			if err != nil {
				return err
			}
			if seen[fqn] {
				return invalidNodes(fmt.Sprintf("The node %s is named more than once.", fqn), value)
			}
			seen[fqn] = true
		}
	}
	if paths, ok := input["nodesToRemove"].([]any); ok {
		for _, path := range paths {
			if seen[dataText(path)] {
				return fwInvalid("The node %s cannot be removed and added or updated in the same request.", dataText(path))
			}
			seen[dataText(path)] = true
		}
	}
	return nil
}

// fwNoControl refuses control characters in every string of a request:
// members such as node units, allowed values, attribute values and
// condition expressions carry no model pattern.
func fwNoControl(value any) error {
	switch v := value.(type) {
	case string:
		for _, r := range v {
			if r < 0x20 || r == 0x7f {
				return fwInvalid("Request strings must not contain control characters.")
			}
		}
	case []any:
		for _, item := range v {
			if err := fwNoControl(item); err != nil {
				return err
			}
		}
	case map[string]any:
		// Map keys (attribute names) have model patterns without control characters.
		for _, item := range v {
			if err := fwNoControl(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func invalidNodes(reason string, nodes ...any) error {
	fields := map[string]any{"reason": reason}
	if len(nodes) > 0 {
		fields["invalidNodes"] = nodes
	}
	return &fault{kind: "validation", code: "InvalidNodeException", message: reason, fields: fields}
}

// fwCatalogNodes reads the nodes of a signal catalog row id in insertion order.
func fwCatalogNodes(db querier, owner string) ([]fwStoredNode, error) {
	rows, err := db.Query("SELECT fqn, kind, node FROM aws_fleetwise_nodes WHERE owner=? ORDER BY rowid", owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []fwStoredNode
	for rows.Next() {
		var n fwStoredNode
		var body string
		if err := rows.Scan(&n.fqn, &n.kind, &body); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(body), &n.body); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

type fwStoredNode struct {
	fqn, kind string
	body      map[string]any
}

func (n fwStoredNode) union() map[string]any { return map[string]any{n.kind: n.body} }

// fwCounts is the NodeCounts structure of a node list.
func fwCounts(nodes []fwStoredNode) map[string]any {
	counts := map[string]int64{}
	for _, n := range nodes {
		counts[n.kind]++
	}
	return map[string]any{"totalNodes": int64(len(nodes)), "totalBranches": counts["branch"], "totalSensors": counts["sensor"],
		"totalAttributes": counts["attribute"], "totalActuators": counts["actuator"], "totalStructs": int64(0), "totalProperties": int64(0)}
}

func fwPutNode(tx *sql.Tx, owner string, value any, replace bool) error {
	kind, fqn, body, _ := fwNode(value) // validated by the request's Check
	data, _ := json.Marshal(body)       // decoded JSON always encodes
	if replace {
		return exactlyOne(tx.Exec("UPDATE aws_fleetwise_nodes SET kind=?, node=? WHERE owner=? AND fqn=?", kind, string(data), owner, fqn))
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_fleetwise_nodes(owner, fqn, kind, node) VALUES(?,?,?,?)", owner, fqn, kind, string(data)))
}

// fwPurge deletes the child rows of resources that no longer exist.
func fwPurge(tx *sql.Tx) error {
	for _, table := range []string{"aws_fleetwise_nodes", "aws_fleetwise_model_nodes", "aws_fleetwise_decoders", "aws_fleetwise_interfaces"} {
		if _, err := tx.Exec("DELETE FROM " + table + " WHERE owner NOT IN (SELECT id FROM aws_catalog_resources WHERE service='iotfleetwise')"); err != nil {
			return err
		}
	}
	return nil
}

// fwCreateCatalog stores the nodes of a new signal catalog in the creating
// transaction and keeps only their counts in the catalog's document.
func fwCreateCatalog(tx querier, r row) error {
	db := tx.(*sql.Tx)
	if err := fwPurge(db); err != nil {
		return err
	}
	nodes, _ := r.Document["nodes"].([]any)
	delete(r.Document, "nodes")
	var stored []fwStoredNode
	for _, value := range nodes {
		if err := fwPutNode(db, r.ID, value, false); err != nil {
			return err
		}
		kind, fqn, body, _ := fwNode(value)
		stored = append(stored, fwStoredNode{fqn: fqn, kind: kind, body: body})
	}
	r.Document["nodeCounts"] = fwCounts(stored)
	return nil
}

// fwLoad reads a resource of this Region by its name inside tx.
func fwLoad(q *request, tx querier, kind, name string) (row, error) {
	r, err := findBy(tx, fwModel, q.region, kind, "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, fwNotFound(kind, name)
	}
	return r, err
}

// fwByARN reads a resource of this Region by its ARN inside tx.
func fwByARN(tx querier, region, kind, arn string) (row, error) {
	r, err := findARN(tx, fwModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != region) {
		return row{}, fwNotFound(kind, arn)
	}
	return r, err
}

func fwARN(q *request, path, name string) string {
	return "arn:aws:iotfleetwise:" + q.region + ":" + q.e.cfg.Account + ":" + path + "/" + name
}

// fwChange authorizes a resource by the ARN its name forms, then applies
// change to its row and stamps lastModificationTime in one transaction.
func fwChange(q *request, kind, path, name string, change func(tx *sql.Tx, r *row) error) (row, error) {
	if err := q.authorize(fwARN(q, path, name)); err != nil {
		return row{}, err
	}
	var out row
	err := q.commit(func(tx *sql.Tx) error {
		r, err := fwLoad(q, tx, kind, name)
		if err != nil {
			return err
		}
		if err := change(tx, &r); err != nil {
			return err
		}
		r.Document["lastModificationTime"] = fwTime(q.now())
		out = r
		return updateRow(tx, r)
	})
	return out, err
}

func fwNameARN(q *request, r row, nameMember string) (map[string]any, error) {
	return q.fwOutput(map[string]any{nameMember: r.Name, "arn": r.ARN})
}

func (q *request) fwOutput(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("cannot encode AWS IoT FleetWise output")
	}
	return raw.(map[string]any), nil
}

func fwCheckUpdateCatalog(input map[string]any) error {
	return fwCheckNodes(input, "nodesToAdd", "nodesToUpdate")
}

func fwUpdateCatalog(q *request) (map[string]any, error) {
	name := dataText(q.input["name"])
	r, err := fwChange(q, "signalCatalog", "signal-catalog", name, func(tx *sql.Tx, r *row) error {
		if err := fwPurge(tx); err != nil {
			return err
		}
		nodes, err := fwCatalogNodes(tx, r.ID)
		if err != nil {
			return err
		}
		existing := map[string]string{}
		for _, n := range nodes {
			existing[n.fqn] = n.kind
		}
		used, err := fwUsedNodes(tx, q.region, r.ARN)
		if err != nil {
			return err
		}
		removes, _ := q.input["nodesToRemove"].([]any)
		for _, path := range removes {
			fqn := dataText(path)
			if existing[fqn] == "" {
				return invalidNodes(fmt.Sprintf("The node %s is not in the signal catalog.", fqn))
			}
			if owner := used[fqn]; owner != "" {
				return invalidNodes(fmt.Sprintf("The node %s is used by %s.", fqn, owner))
			}
			if _, err := tx.Exec("DELETE FROM aws_fleetwise_nodes WHERE owner=? AND fqn=?", r.ID, fqn); err != nil {
				return err
			}
			delete(existing, fqn)
		}
		updates, _ := q.input["nodesToUpdate"].([]any)
		for _, value := range updates {
			kind, fqn, _, _ := fwNode(value)
			if existing[fqn] == "" {
				return invalidNodes(fmt.Sprintf("The node %s is not in the signal catalog.", fqn), value)
			}
			if existing[fqn] != kind && used[fqn] != "" {
				return invalidNodes(fmt.Sprintf("The node %s is used by %s and cannot change from %s to %s.", fqn, used[fqn], existing[fqn], kind), value)
			}
			if err := fwPutNode(tx, r.ID, value, true); err != nil {
				return err
			}
			existing[fqn] = kind
		}
		adds, _ := q.input["nodesToAdd"].([]any)
		if len(existing)+len(adds) > fwMaxCatalogNodes {
			return fwFault("limit", "LimitExceededException", fmt.Sprintf("A signal catalog holds at most %d nodes.", fwMaxCatalogNodes), r.Name, "signalCatalog")
		}
		for _, value := range adds {
			_, fqn, _, _ := fwNode(value)
			if existing[fqn] != "" {
				return invalidNodes(fmt.Sprintf("The node %s is already in the signal catalog.", fqn), value)
			}
			if err := fwPutNode(tx, r.ID, value, false); err != nil {
				return err
			}
			existing[fqn] = "added"
		}
		if text, ok := q.input["description"].(string); ok {
			r.Document["description"] = text
		}
		after, err := fwCatalogNodes(tx, r.ID)
		if err != nil {
			return err
		}
		r.Document["nodeCounts"] = fwCounts(after)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fwNameARN(q, r, "name")
}

// fwUsedNodes maps each node that a model manifest of the catalog uses, or
// that a campaign of the catalog names as a signal to collect or an extra
// dimension, to the kind of that user. Refusals never name the user, which
// the caller may not be allowed to read. Wildcard signal names match no
// single node and are not counted.
func fwUsedNodes(tx querier, region, catalogARN string) (map[string]string, error) {
	used, err := fwModelUsedNodes(tx, region, catalogARN)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(`SELECT name, document FROM aws_catalog_resources WHERE service='iotfleetwise' AND kind='campaign' AND region=?
		AND json_extract(document, '$.signalCatalogArn')=? ORDER BY name`, region, catalogARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, text string
		if err := rows.Scan(&name, &text); err != nil {
			return nil, err
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			return nil, err
		}
		names := []string{}
		signals, _ := doc["signalsToCollect"].([]any)
		for _, signal := range signals {
			if entry, ok := signal.(map[string]any); ok && !strings.Contains(dataText(entry["name"]), "*") {
				names = append(names, dataText(entry["name"]))
			}
		}
		dimensions, _ := doc["dataExtraDimensions"].([]any)
		for _, dimension := range dimensions {
			names = append(names, dataText(dimension))
		}
		for _, fqn := range names {
			if used[fqn] == "" {
				used[fqn] = "a campaign"
			}
		}
	}
	return used, rows.Err()
}

func fwModelUsedNodes(tx querier, region, catalogARN string) (map[string]string, error) {
	rows, err := tx.Query(`SELECT m.fqn, r.name FROM aws_fleetwise_model_nodes m JOIN aws_catalog_resources r ON r.service='iotfleetwise' AND r.kind='modelManifest' AND r.id=m.owner
		WHERE r.region=? AND json_extract(r.document, '$.signalCatalogArn')=?`, region, catalogARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	used := map[string]string{}
	for rows.Next() {
		var fqn, name string
		if err := rows.Scan(&fqn, &name); err != nil {
			return nil, err
		}
		used[fqn] = "a vehicle model"
	}
	return used, rows.Err()
}

// fwSameRegion is the CheckRef of every FleetWise resource: a reference
// resolves only to a resource of the request's Region, as each Region's
// resources are separate; another Region's ARN answers as missing.
func fwSameRegion(region, _ string, _ map[string]any, target row) error {
	if target.Region != region {
		return fwNotFound(target.Kind, target.ARN)
	}
	return nil
}

// fwCheckTargetDelete is the CheckDelete of DeleteVehicle and DeleteFleet: a
// vehicle or fleet that a campaign targets cannot be deleted, so a campaign
// never follows a deleted target to a new resource of the same name (a
// simulator choice; the operations model only ValidationException).
func fwCheckTargetDelete(tx querier, r row) error {
	var campaign string
	err := tx.QueryRow(`SELECT name FROM aws_catalog_resources WHERE service='iotfleetwise' AND kind='campaign' AND region=?
		AND json_extract(document, '$.targetArn')=? ORDER BY name LIMIT 1`, r.Region, r.ARN).Scan(&campaign)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fwInvalid("The %s %s is the target of a campaign; delete the campaign first.", r.Kind, r.Name)
}

// fwPage slices items by a signed position token.
func fwPage[T any](q *request, scope string, items []T) ([]T, string, error) {
	limit := int64(fwPageSize)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	var start int64
	if token, ok := q.input["nextToken"].(string); ok {
		after, valid := pageAfter(token, q.op.Name, q.region, q.principal+"\x00"+scope)
		if !valid || after > int64(len(items)) {
			return nil, "", fwInvalid("The nextToken was not issued for this request.")
		}
		start = after
	}
	end := min(start+limit, int64(len(items)))
	next := ""
	if end < int64(len(items)) {
		next = pageToken(q.op.Name, q.region, q.principal+"\x00"+scope, end)
	}
	return items[start:end], next, nil
}

func fwListCatalogNodes(q *request) (map[string]any, error) {
	name := dataText(q.input["name"])
	if err := q.authorize(fwARN(q, "signal-catalog", name)); err != nil {
		return nil, err
	}
	r, err := fwLoad(q, q.e.store.db, "signalCatalog", name)
	if err != nil {
		return nil, err
	}
	nodes, err := fwCatalogNodes(q.e.store.db, r.ID)
	if err != nil {
		return nil, err
	}
	want := strings.ToLower(strings.ReplaceAll(dataText(q.input["signalNodeType"]), "_", ""))
	items := []any{}
	for _, n := range nodes {
		if want == "" || want == n.kind {
			items = append(items, n.union())
		}
	}
	page, next, err := fwPage(q, fingerprint(q.input, "nextToken", "maxResults"), items)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"nodes": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fwOutput(out)
}

// ---- Model manifests ----

func fwCheckModel(input map[string]any) error {
	if err := fwNoControl(input); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, member := range []string{"nodes", "nodesToAdd", "nodesToRemove"} {
		paths, _ := input[member].([]any)
		for _, path := range paths {
			if seen[dataText(path)] {
				return fwInvalid("The node %s is named more than once.", dataText(path))
			}
			seen[dataText(path)] = true
		}
	}
	if status, ok := input["status"].(string); ok && status != "ACTIVE" && status != "DRAFT" {
		return fwInvalid("status %s is set only by AWS IoT FleetWise for vision system data, which the simulator does not support.", status)
	}
	return nil
}

func fwInvalidSignals(reason string, names ...string) error {
	signals := []any{}
	for _, name := range names {
		signals = append(signals, map[string]any{"name": name, "reason": reason})
	}
	return &fault{kind: "validation", code: "InvalidSignalsException", message: reason, fields: map[string]any{"invalidSignals": signals}}
}

// fwCreateModel checks the nodes of a new vehicle model against its signal
// catalog and stores them in the creating transaction.
func fwCreateModel(tx querier, r row) error {
	db := tx.(*sql.Tx)
	if err := fwPurge(db); err != nil {
		return err
	}
	catalog, err := findARN(tx, fwModel, dataText(r.Document["signalCatalogArn"]))
	if err != nil {
		return err // checkRefsIn resolved it in this transaction
	}
	paths, _ := r.Document["nodes"].([]any)
	delete(r.Document, "nodes")
	return fwAddModelNodes(db, catalog.ID, r.ID, paths)
}

func fwAddModelNodes(tx *sql.Tx, catalogID, owner string, paths []any) error {
	nodes, err := fwCatalogNodes(tx, catalogID)
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, n := range nodes {
		known[n.fqn] = true
	}
	for _, path := range paths {
		fqn := dataText(path)
		if !known[fqn] {
			return fwInvalidSignals("The node is not in the signal catalog.", fqn)
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_fleetwise_model_nodes(owner, fqn) VALUES(?,?)", owner, fqn)); err != nil {
			var f *fault
			if errors.As(err, &f) {
				return fwInvalidSignals("The node is already in the vehicle model.", fqn)
			}
			return err
		}
	}
	return nil
}

func fwModelNodes(db querier, owner string) ([]string, error) {
	rows, err := db.Query("SELECT fqn FROM aws_fleetwise_model_nodes WHERE owner=? ORDER BY rowid", owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var fqn string
		if err := rows.Scan(&fqn); err != nil {
			return nil, err
		}
		out = append(out, fqn)
	}
	return out, rows.Err()
}

// fwReferencedBy returns the name of a live row of kind whose member names arn.
func fwReferencedBy(tx querier, region, kind, member, arn string) (string, error) {
	var name string
	err := tx.QueryRow("SELECT name FROM aws_catalog_resources WHERE service='iotfleetwise' AND region=? AND kind=? AND json_extract(document, '$."+member+"')=? ORDER BY seq LIMIT 1", region, kind, arn).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

func fwUpdateModel(q *request) (map[string]any, error) {
	name := dataText(q.input["name"])
	r, err := fwChange(q, "modelManifest", "model-manifest", name, func(tx *sql.Tx, r *row) error {
		if vehicle, err := fwReferencedBy(tx, q.region, "vehicle", "modelManifestArn", r.ARN); err != nil || vehicle != "" {
			if err != nil {
				return err
			}
			return fwFault("conflict", "ConflictException", "The vehicle model is used by the vehicle "+vehicle+" and cannot be updated.", r.Name, "modelManifest")
		}
		if r.Document["status"] == "ACTIVE" {
			return fwInvalid("The vehicle model %s is ACTIVE and cannot be edited.", r.Name)
		}
		removes, _ := q.input["nodesToRemove"].([]any)
		for _, path := range removes {
			if err := exactlyOne(tx.Exec("DELETE FROM aws_fleetwise_model_nodes WHERE owner=? AND fqn=?", r.ID, dataText(path))); err != nil {
				return fwInvalidSignals("The node is not in the vehicle model.", dataText(path))
			}
			// A decoder manifest of the model must not keep a decoder for a
			// node the model no longer has (a simulator choice).
			var decoder string
			err := tx.QueryRow(`SELECT r.name FROM aws_fleetwise_decoders d JOIN aws_catalog_resources r ON r.service='iotfleetwise' AND r.kind='decoderManifest' AND r.id=d.owner
				WHERE r.region=? AND json_extract(r.document, '$.modelManifestArn')=? AND d.fqn=? LIMIT 1`, q.region, r.ARN, dataText(path)).Scan(&decoder)
			if err == nil {
				return fwInvalidSignals("The node is decoded by a decoder manifest of the model.", dataText(path))
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if adds, ok := q.input["nodesToAdd"].([]any); ok {
			catalog, err := fwByARN(tx, q.region, "signalCatalog", dataText(r.Document["signalCatalogArn"]))
			if err != nil {
				return err
			}
			if err := fwAddModelNodes(tx, catalog.ID, r.ID, adds); err != nil {
				return err
			}
		}
		if text, ok := q.input["description"].(string); ok {
			r.Document["description"] = text
		}
		if status, ok := q.input["status"].(string); ok {
			r.Document["status"] = status
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fwNameARN(q, r, "name")
}

func fwListModelNodes(q *request) (map[string]any, error) {
	name := dataText(q.input["name"])
	if err := q.authorize(fwARN(q, "model-manifest", name)); err != nil {
		return nil, err
	}
	db := q.e.store.db
	r, err := fwLoad(q, db, "modelManifest", name)
	if err != nil {
		return nil, err
	}
	paths, err := fwModelNodes(db, r.ID)
	if err != nil {
		return nil, err
	}
	nodes := map[string]fwStoredNode{}
	// Only the catalog of the model's own Region is read; a model never
	// outlives its catalog, which refuses deletion while models use it.
	catalog, err := fwByARN(db, r.Region, "signalCatalog", dataText(r.Document["signalCatalogArn"]))
	if err != nil {
		return nil, err
	}
	all, err := fwCatalogNodes(db, catalog.ID)
	if err != nil {
		return nil, err
	}
	for _, n := range all {
		nodes[n.fqn] = n
	}
	items := []any{}
	for _, fqn := range paths {
		if n, ok := nodes[fqn]; ok {
			items = append(items, n.union())
		}
	}
	page, next, err := fwPage(q, fingerprint(q.input, "nextToken", "maxResults"), items)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"nodes": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fwOutput(out)
}

// ---- Decoder manifests ----

// fwPairs are the decoder types the simulator stores, with their detail
// member, the network interface type they need and its detail member (CAN
// and OBD II; vehicle middleware and custom decoding carry vision system
// data or are gated features).
var fwPairs = map[string]struct{ member, missing, iface, ifaceMember, ifaceMissing string }{
	"CAN_SIGNAL": {"canSignal", "CAN_SIGNAL_INFO_IS_NULL", "CAN_INTERFACE", "canInterface", "CAN_NETWORK_INTERFACE_INFO_IS_NULL"},
	"OBD_SIGNAL": {"obdSignal", "OBD_SIGNAL_INFO_IS_NULL", "OBD_INTERFACE", "obdInterface", "OBD_NETWORK_INTERFACE_INFO_IS_NULL"},
}

func fwBadSignal(message, name, reason string) error {
	return fwDecoderFault(message, []any{map[string]any{"name": name, "reason": reason}}, nil)
}

func fwBadInterface(message, id, reason string) error {
	return fwDecoderFault(message, nil, []any{map[string]any{"interfaceId": id, "reason": reason}})
}

// fwCheckDecoders validates the decoder and interface lists of a request
// before authorization: supported types, their detail members and no name
// twice.
func fwCheckDecoders(input map[string]any) error {
	if err := fwNoControl(input); err != nil {
		return err
	}
	if _, ok := input["defaultForUnmappedSignals"]; ok {
		return fwInvalid("defaultForUnmappedSignals is a gated feature that the simulator does not support.")
	}
	if status, ok := input["status"].(string); ok && status != "ACTIVE" && status != "DRAFT" {
		return fwInvalid("status %s is set only by AWS IoT FleetWise for vision system data, which the simulator does not support.", status)
	}
	ifaces := map[string]bool{}
	for _, member := range []string{"networkInterfaces", "networkInterfacesToAdd", "networkInterfacesToUpdate"} {
		list, _ := input[member].([]any)
		for _, value := range list {
			iface, _ := value.(map[string]any)
			id, kind := dataText(iface["interfaceId"]), dataText(iface["type"])
			if ifaces[id] {
				return fwBadInterface("The network interface "+id+" is named more than once.", id, "DUPLICATE_NETWORK_INTERFACE")
			}
			ifaces[id] = true
			found := false
			for _, pair := range fwPairs {
				if pair.iface != kind {
					continue
				}
				found = true
				if iface[pair.ifaceMember] == nil {
					return fwBadInterface("The network interface "+id+" of type "+kind+" must set "+pair.ifaceMember+".", id, pair.ifaceMissing)
				}
				if len(iface) != 3 {
					return fwInvalid("Network interface %s of type %s must set only interfaceId, type and %s.", id, kind, pair.ifaceMember)
				}
			}
			if !found {
				return fwInvalid("Network interface %s: type %s is not supported by the simulator; use CAN_INTERFACE or OBD_INTERFACE.", id, kind)
			}
		}
	}
	signals := map[string]bool{}
	for _, member := range []string{"signalDecoders", "signalDecodersToAdd", "signalDecodersToUpdate"} {
		list, _ := input[member].([]any)
		for _, value := range list {
			decoder, _ := value.(map[string]any)
			fqn, kind := dataText(decoder["fullyQualifiedName"]), dataText(decoder["type"])
			if signals[fqn] {
				return fwBadSignal("The signal decoder "+fqn+" is named more than once.", fqn, "DUPLICATE_SIGNAL")
			}
			signals[fqn] = true
			pair, ok := fwPairs[kind]
			if !ok {
				return fwInvalid("Signal decoder %s: type %s is not supported by the simulator; use CAN_SIGNAL or OBD_SIGNAL.", fqn, kind)
			}
			if decoder[pair.member] == nil {
				return fwBadSignal("The signal decoder "+fqn+" of type "+kind+" must set "+pair.member+".", fqn, pair.missing)
			}
			if len(decoder) != 4 {
				return fwInvalid("Signal decoder %s of type %s must set only fullyQualifiedName, type, interfaceId and %s.", fqn, kind, pair.member)
			}
		}
	}
	removed, _ := input["signalDecodersToRemove"].([]any)
	for _, value := range removed {
		if signals[dataText(value)] {
			return fwInvalid("The signal decoder %s cannot be removed and added or updated in the same request.", dataText(value))
		}
	}
	removedIfaces, _ := input["networkInterfacesToRemove"].([]any)
	for _, value := range removedIfaces {
		if ifaces[dataText(value)] {
			return fwInvalid("The network interface %s cannot be removed and added or updated in the same request.", dataText(value))
		}
	}
	return nil
}

func fwDecoderFault(message string, signals, interfaces []any) error {
	fields := map[string]any{}
	if len(signals) > 0 {
		fields["invalidSignals"] = signals
	}
	if len(interfaces) > 0 {
		fields["invalidNetworkInterfaces"] = interfaces
	}
	return &fault{kind: "validation", code: "DecoderManifestValidationException", message: message, fields: fields}
}

// fwOrdered is a list of JSON objects keyed by one member, in stored order.
type fwOrdered struct {
	keys   []string
	values map[string]map[string]any
}

func (o *fwOrdered) put(key string, value map[string]any) {
	if _, ok := o.values[key]; !ok {
		o.keys = append(o.keys, key)
	}
	o.values[key] = value
}

func (o *fwOrdered) remove(key string) {
	delete(o.values, key)
	o.keys = slices.DeleteFunc(o.keys, func(k string) bool { return k == key })
}

func (o *fwOrdered) list() []any {
	out := []any{}
	for _, key := range o.keys {
		out = append(out, o.values[key])
	}
	return out
}

// fwDecoderState reads a decoder manifest's network interfaces and decoders.
func fwDecoderState(db querier, owner string) (*fwOrdered, *fwOrdered, error) {
	read := func(query string, member string) (*fwOrdered, error) {
		out := &fwOrdered{values: map[string]map[string]any{}}
		rows, err := db.Query(query, owner)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var text string
			var value map[string]any
			if err := rows.Scan(&text); err != nil {
				return nil, err
			}
			if err := json.Unmarshal([]byte(text), &value); err != nil {
				return nil, err
			}
			out.put(dataText(value[member]), value)
		}
		return out, rows.Err()
	}
	ifaces, err := read("SELECT interface FROM aws_fleetwise_interfaces WHERE owner=? ORDER BY rowid", "interfaceId")
	if err != nil {
		return nil, nil, err
	}
	decoders, err := read("SELECT decoder FROM aws_fleetwise_decoders WHERE owner=? ORDER BY rowid", "fullyQualifiedName")
	return ifaces, decoders, err
}

// fwApplyDecoders applies the decoder and interface lists of a request to a
// draft decoder manifest, checks the result against its vehicle model (each
// decoder names a node of the model and an interface of the paired type)
// and stores it.
func fwApplyDecoders(tx *sql.Tx, region string, input map[string]any, owner, modelARN string, create bool) error {
	model, err := fwByARN(tx, region, "modelManifest", modelARN)
	if err != nil {
		return err
	}
	modelNodes, err := fwModelNodes(tx, model.ID)
	if err != nil {
		return err
	}
	ifaces, decoders, err := fwDecoderState(tx, owner)
	if err != nil {
		return err
	}
	suffix := "ToAdd"
	if create {
		suffix = ""
	}
	each := func(member string, apply func(map[string]any) error) error {
		list, _ := input[member].([]any)
		for _, value := range list {
			if err := apply(value.(map[string]any)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := each("networkInterfaces"+suffix, func(iface map[string]any) error {
		id := dataText(iface["interfaceId"])
		if ifaces.values[id] != nil {
			return fwBadInterface("The network interface "+id+" is already in the decoder manifest.", id, "NETWORK_INTERFACE_TO_ADD_ALREADY_EXISTS")
		}
		ifaces.put(id, iface)
		return nil
	}); err != nil {
		return err
	}
	if err := each("networkInterfacesToUpdate", func(iface map[string]any) error {
		id := dataText(iface["interfaceId"])
		if ifaces.values[id] == nil {
			return fwInvalid("The network interface %s is not in the decoder manifest.", id)
		}
		ifaces.put(id, iface)
		return nil
	}); err != nil {
		return err
	}
	removed, _ := input["signalDecodersToRemove"].([]any)
	for _, value := range removed {
		if decoders.values[dataText(value)] == nil {
			return fwInvalid("The signal decoder %s is not in the decoder manifest.", dataText(value))
		}
		decoders.remove(dataText(value))
	}
	inModel := func(fqn string) error {
		if !slices.Contains(modelNodes, fqn) {
			return fwBadSignal("The signal "+fqn+" is not in the vehicle model.", fqn, "SIGNAL_NOT_IN_MODEL")
		}
		return nil
	}
	if err := each("signalDecoders"+suffix, func(decoder map[string]any) error {
		fqn := dataText(decoder["fullyQualifiedName"])
		if decoders.values[fqn] != nil {
			return fwBadSignal("The signal decoder "+fqn+" is already in the decoder manifest.", fqn, "SIGNAL_TO_ADD_ALREADY_EXISTS")
		}
		decoders.put(fqn, decoder)
		return inModel(fqn)
	}); err != nil {
		return err
	}
	if err := each("signalDecodersToUpdate", func(decoder map[string]any) error {
		fqn := dataText(decoder["fullyQualifiedName"])
		if decoders.values[fqn] == nil {
			return fwInvalid("The signal decoder %s is not in the decoder manifest.", fqn)
		}
		decoders.put(fqn, decoder)
		return inModel(fqn)
	}); err != nil {
		return err
	}
	removedIfaces, _ := input["networkInterfacesToRemove"].([]any)
	for _, value := range removedIfaces {
		id := dataText(value)
		if ifaces.values[id] == nil {
			return fwInvalid("The network interface %s is not in the decoder manifest.", id)
		}
		ifaces.remove(id)
	}
	for _, fqn := range decoders.keys {
		decoder := decoders.values[fqn]
		id := dataText(decoder["interfaceId"])
		iface := ifaces.values[id]
		if iface == nil {
			if slices.Contains(removedIfaces, any(id)) {
				return fwBadInterface("The network interface "+id+" is still used by the signal decoder "+fqn+".", id, "NETWORK_INTERFACE_TO_REMOVE_ASSOCIATED_WITH_SIGNALS")
			}
			return fwBadSignal("The signal decoder "+fqn+" names the network interface "+id+", which the decoder manifest does not have.", fqn, "SIGNAL_NOT_ASSOCIATED_WITH_NETWORK_INTERFACE")
		}
		if fwPairs[dataText(decoder["type"])].iface != dataText(iface["type"]) {
			return fwBadSignal("The signal decoder "+fqn+" of type "+dataText(decoder["type"])+" cannot use the "+dataText(iface["type"])+" network interface "+id+".", fqn, "NETWORK_INTERFACE_TYPE_INCOMPATIBLE_WITH_SIGNAL_DECODER_TYPE")
		}
	}
	for _, table := range []string{"aws_fleetwise_interfaces", "aws_fleetwise_decoders"} {
		if _, err := tx.Exec("DELETE FROM "+table+" WHERE owner=?", owner); err != nil {
			return err
		}
	}
	for _, id := range ifaces.keys {
		data, _ := json.Marshal(ifaces.values[id]) // decoded JSON always encodes
		if _, err := tx.Exec("INSERT INTO aws_fleetwise_interfaces(owner, interface_id, interface) VALUES(?,?,?)", owner, id, string(data)); err != nil {
			return err
		}
	}
	for _, fqn := range decoders.keys {
		decoder := decoders.values[fqn]
		data, _ := json.Marshal(decoder) // decoded JSON always encodes
		if _, err := tx.Exec("INSERT INTO aws_fleetwise_decoders(owner, fqn, interface_id, decoder) VALUES(?,?,?,?)", owner, fqn, dataText(decoder["interfaceId"]), string(data)); err != nil {
			return err
		}
	}
	return nil
}

// fwActivationGaps lists the sensors and actuators of a vehicle model that a
// decoder manifest does not decode ("every signal specified in the vehicle
// model must be paired with a signal decoder").
func fwActivationGaps(tx querier, region, owner, modelARN string) ([]string, error) {
	model, err := fwByARN(tx, region, "modelManifest", modelARN)
	if err != nil {
		return nil, err
	}
	catalog, err := fwByARN(tx, region, "signalCatalog", dataText(model.Document["signalCatalogArn"]))
	if err != nil {
		return nil, err
	}
	nodes, err := fwCatalogNodes(tx, catalog.ID)
	if err != nil {
		return nil, err
	}
	kinds := map[string]string{}
	for _, n := range nodes {
		kinds[n.fqn] = n.kind
	}
	paths, err := fwModelNodes(tx, model.ID)
	if err != nil {
		return nil, err
	}
	_, decoders, err := fwDecoderState(tx, owner)
	if err != nil {
		return nil, err
	}
	var gaps []string
	for _, fqn := range paths {
		if (kinds[fqn] == "sensor" || kinds[fqn] == "actuator") && decoders.values[fqn] == nil {
			gaps = append(gaps, fqn)
		}
	}
	return gaps, nil
}

// fwCreateDecoder stores the lists of a new decoder manifest in the creating
// transaction, within the documented number of decoder manifests per model.
func fwCreateDecoder(tx querier, r row) error {
	db := tx.(*sql.Tx)
	if err := fwPurge(db); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='iotfleetwise' AND region=? AND kind='decoderManifest' AND json_extract(document, '$.modelManifestArn')=?",
		r.Region, r.Document["modelManifestArn"]).Scan(&count); err != nil {
		return err
	}
	if count >= fwMaxDecoderPerModel {
		return fwFault("limit", "LimitExceededException", fmt.Sprintf("A vehicle model has at most %d decoder manifests.", fwMaxDecoderPerModel), dataText(r.Document["modelManifestArn"]), "modelManifest")
	}
	input := map[string]any{"signalDecoders": r.Document["signalDecoders"], "networkInterfaces": r.Document["networkInterfaces"]}
	delete(r.Document, "signalDecoders")
	delete(r.Document, "networkInterfaces")
	return fwApplyDecoders(db, r.Region, input, r.ID, dataText(r.Document["modelManifestArn"]), true)
}

func fwUpdateDecoder(q *request) (map[string]any, error) {
	name := dataText(q.input["name"])
	r, err := fwChange(q, "decoderManifest", "decoder-manifest", name, func(tx *sql.Tx, r *row) error {
		if vehicle, err := fwReferencedBy(tx, q.region, "vehicle", "decoderManifestArn", r.ARN); err != nil || vehicle != "" {
			if err != nil {
				return err
			}
			return fwFault("conflict", "ConflictException", "The decoder manifest is used by the vehicle "+vehicle+" and cannot be updated.", r.Name, "decoderManifest")
		}
		if r.Document["status"] == "ACTIVE" {
			return fwInvalid("The decoder manifest %s is ACTIVE and cannot be edited.", r.Name)
		}
		if err := fwApplyDecoders(tx, q.region, q.input, r.ID, dataText(r.Document["modelManifestArn"]), false); err != nil {
			return err
		}
		if text, ok := q.input["description"].(string); ok {
			r.Document["description"] = text
		}
		if status, ok := q.input["status"].(string); ok {
			if status == "ACTIVE" {
				gaps, err := fwActivationGaps(tx, q.region, r.ID, dataText(r.Document["modelManifestArn"]))
				if err != nil {
					return err
				}
				if len(gaps) > 0 {
					signals := []any{}
					for _, fqn := range gaps {
						signals = append(signals, map[string]any{"name": fqn, "reason": "NO_DECODER_INFO_FOR_SIGNAL_IN_MODEL"})
					}
					return fwDecoderFault("Every sensor and actuator of the vehicle model needs a signal decoder before the decoder manifest can be ACTIVE: "+strings.Join(gaps, ", ")+".", signals, nil)
				}
			}
			r.Document["status"] = status
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return fwNameARN(q, r, "name")
}

func fwListDecoderParts(q *request) (map[string]any, error) {
	name := dataText(q.input["name"])
	if err := q.authorize(fwARN(q, "decoder-manifest", name)); err != nil {
		return nil, err
	}
	db := q.e.store.db
	r, err := fwLoad(q, db, "decoderManifest", name)
	if err != nil {
		return nil, err
	}
	ifaces, decoders, err := fwDecoderState(db, r.ID)
	if err != nil {
		return nil, err
	}
	items, member := decoders.list(), "signalDecoders"
	if q.op.Name == "ListDecoderManifestNetworkInterfaces" {
		items, member = ifaces.list(), "networkInterfaces"
	}
	page, next, err := fwPage(q, fingerprint(q.input, "nextToken", "maxResults"), items)
	if err != nil {
		return nil, err
	}
	out := map[string]any{member: page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fwOutput(out)
}

// ---- Vehicles ----

// fwCheckUpdateVehicle requires attributeUpdateMode with attributes: "This
// is required if attributes are present in the input."
func fwCheckUpdateVehicle(input map[string]any) error {
	_, attributes := input["attributes"]
	_, mode := input["attributeUpdateMode"]
	if attributes != mode {
		return fwInvalid("attributeUpdateMode is sent together with attributes, and only then.")
	}
	return fwCheckVehicle(input)
}

func fwCheckVehicle(input map[string]any) error {
	if err := fwNoControl(input); err != nil {
		return err
	}
	for _, member := range []string{"stateTemplates", "stateTemplatesToAdd", "stateTemplatesToRemove", "stateTemplatesToUpdate"} {
		if _, ok := input[member]; ok {
			return fwInvalid("%s is not supported by the simulator: state templates are not implemented.", member)
		}
	}
	return nil
}

// fwVehicleModels checks that a vehicle's model and decoder manifests are
// ACTIVE and belong together, and that its attributes are attribute nodes
// of the model ("Attributes must be defined in the associated vehicle model").
func fwVehicleModels(tx querier, region string, document map[string]any) error {
	model, err := fwByARN(tx, region, "modelManifest", dataText(document["modelManifestArn"]))
	if err != nil {
		return err
	}
	decoder, err := fwByARN(tx, region, "decoderManifest", dataText(document["decoderManifestArn"]))
	if err != nil {
		return err
	}
	if model.Document["status"] != "ACTIVE" || decoder.Document["status"] != "ACTIVE" {
		return fwInvalid("The vehicle model and the decoder manifest must both be ACTIVE.")
	}
	if decoder.Document["modelManifestArn"] != model.ARN {
		return fwInvalid("The decoder manifest %s belongs to another vehicle model.", decoder.Name)
	}
	// The model may have gained a node after the decoder manifest became
	// ACTIVE; a vehicle needs a decoder for each of its sensors and actuators.
	if gaps, err := fwActivationGaps(tx, region, decoder.ID, model.ARN); err != nil || len(gaps) > 0 {
		if err != nil {
			return err
		}
		return fwInvalid("The decoder manifest %s has no decoder for %s of the vehicle model.", decoder.Name, strings.Join(gaps, ", "))
	}
	attributes, _ := document["attributes"].(map[string]any)
	if len(attributes) == 0 {
		return nil
	}
	catalog, err := fwByARN(tx, region, "signalCatalog", dataText(model.Document["signalCatalogArn"]))
	if err != nil {
		return err
	}
	nodes, err := fwCatalogNodes(tx, catalog.ID)
	if err != nil {
		return err
	}
	paths, err := fwModelNodes(tx, model.ID)
	if err != nil {
		return err
	}
	for name := range attributes {
		ok := false
		for _, n := range nodes {
			ok = ok || n.fqn == name && n.kind == "attribute" && slices.Contains(paths, name)
		}
		if !ok {
			return fwInvalid("The attribute %s is not an attribute of the vehicle model.", name)
		}
	}
	return nil
}

// fwCreateVehicle checks the manifests and creates or validates the AWS IoT
// thing of the new vehicle in the creating transaction.
func fwCreateVehicle(tx querier, r row) error {
	if err := fwVehicleModels(tx, r.Region, r.Document); err != nil {
		return err
	}
	behavior := dataText(r.Document["associationBehavior"])
	delete(r.Document, "associationBehavior")
	account := strings.Split(r.ARN, ":")[4]
	thingARN := "arn:aws:iot:" + r.Region + ":" + account + ":thing/" + r.Name
	_, err := findBy(tx, "iot", r.Region, "thing", "", r.Name, "name")
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	switch {
	case behavior == "ValidateIotThingExists" && !exists:
		return fwNotFound("thing", r.Name)
	case behavior != "ValidateIotThingExists" && exists:
		return fwFault("conflict", "ConflictException", "The AWS IoT thing "+r.Name+" already exists; create the vehicle with associationBehavior ValidateIotThingExists.", r.Name, "thing")
	case behavior != "ValidateIotThingExists":
		if err := fwCreateThing(tx.(*sql.Tx), r.Region, r.Name, thingARN); err != nil {
			return err
		}
	}
	r.Document["thingArn"] = thingARN
	return nil
}

// fwCreateThing stores an AWS IoT thing as the iot model's CreateThing
// does, within that kind's live limit.
func fwCreateThing(tx *sql.Tx, region, name, arn string) error {
	thing := iotCore.resource("thing")
	count, err := countKind(tx, "iot", region, "thing", "")
	if err != nil {
		return err
	}
	if count >= thing.liveLimit() {
		return fwFault("limit", "LimitExceededException", fmt.Sprintf("The Region already has %d AWS IoT things, the simulator's limit.", count), name, "thing")
	}
	id, err := newID("uuid", "")
	if err != nil {
		return err
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	return insertRow(tx, row{Service: "iot", Region: region, Kind: "thing", ID: id, Name: name, ARN: arn, Seq: seq, Tags: map[string]string{},
		Document: map[string]any{"thingName": name, "thingArn": arn, "thingId": id, "defaultClientId": name, "version": 1, "attributes": map[string]any{}}})
}

func fwUpdateVehicle(q *request) (map[string]any, error) {
	name := dataText(q.input["vehicleName"])
	r, err := fwChange(q, "vehicle", "vehicle", name, func(tx *sql.Tx, r *row) error {
		for _, member := range []string{"modelManifestArn", "decoderManifestArn"} {
			if value, ok := q.input[member].(string); ok {
				r.Document[member] = value
			}
		}
		if given, ok := q.input["attributes"].(map[string]any); ok {
			attributes := map[string]any{}
			if dataText(q.input["attributeUpdateMode"]) == "Merge" {
				current, _ := r.Document["attributes"].(map[string]any)
				for key, value := range current {
					attributes[key] = value
				}
			}
			for key, value := range given {
				attributes[key] = value
			}
			r.Document["attributes"] = attributes
		}
		return fwVehicleModels(tx, q.region, r.Document)
	})
	if err != nil {
		return nil, err
	}
	return fwNameARN(q, r, "vehicleName")
}

// ---- Fleet membership ----

func fwFleetARNs(r row) []string {
	return refValues(r.Document, "fleetArns[]")
}

func fwMembership(q *request) (map[string]any, error) {
	vehicle, fleetID := dataText(q.input["vehicleName"]), dataText(q.input["fleetId"])
	for _, arn := range []string{fwARN(q, "fleet", fleetID), fwARN(q, "vehicle", vehicle)} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	associate := q.op.Name == "AssociateVehicleFleet"
	err := q.commit(func(tx *sql.Tx) error {
		fleet, err := fwLoad(q, tx, "fleet", fleetID)
		if err != nil {
			return err
		}
		v, err := fwLoad(q, tx, "vehicle", vehicle)
		if err != nil {
			return err
		}
		current := fwFleetARNs(v)
		member := slices.Contains(current, fleet.ARN)
		if associate == member {
			return nil // already in the requested state (a simulator choice)
		}
		if associate {
			var count int
			if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources r, json_each(r.document, '$.fleetArns') f WHERE r.service='iotfleetwise' AND r.region=? AND r.kind='vehicle' AND f.value=?", q.region, fleet.ARN).Scan(&count); err != nil {
				return err
			}
			if count >= fwMaxFleetVehicles {
				return fwFault("limit", "LimitExceededException", fmt.Sprintf("A fleet holds at most %d vehicles.", fwMaxFleetVehicles), fleetID, "fleet")
			}
			current = append(current, fleet.ARN)
		} else {
			current = slices.DeleteFunc(current, func(arn string) bool { return arn == fleet.ARN })
		}
		list := []any{}
		for _, arn := range current {
			list = append(list, arn)
		}
		v.Document["fleetArns"] = list
		v.Document["lastModificationTime"] = fwTime(q.now())
		return updateRow(tx, v)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func fwListMembership(q *request) (map[string]any, error) {
	byFleet := q.op.Name == "ListVehiclesInFleet"
	db := q.e.store.db
	var items []any
	if byFleet {
		id := dataText(q.input["fleetId"])
		if err := q.authorize(fwARN(q, "fleet", id)); err != nil {
			return nil, err
		}
		fleet, err := fwLoad(q, db, "fleet", id)
		if err != nil {
			return nil, err
		}
		rows, err := db.Query("SELECT r.name FROM aws_catalog_resources r, json_each(r.document, '$.fleetArns') f WHERE r.service='iotfleetwise' AND r.region=? AND r.kind='vehicle' AND f.value=? ORDER BY r.seq", q.region, fleet.ARN)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				return nil, err
			}
			items = append(items, name)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		name := dataText(q.input["vehicleName"])
		if err := q.authorize(fwARN(q, "vehicle", name)); err != nil {
			return nil, err
		}
		v, err := fwLoad(q, db, "vehicle", name)
		if err != nil {
			return nil, err
		}
		for _, arn := range fwFleetARNs(v) {
			items = append(items, arn[strings.LastIndex(arn, "/")+1:])
		}
	}
	if items == nil {
		items = []any{}
	}
	page, next, err := fwPage(q, fingerprint(q.input, "nextToken", "maxResults"), items)
	if err != nil {
		return nil, err
	}
	member := "fleets"
	if byFleet {
		member = "vehicles"
	}
	out := map[string]any{member: page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fwOutput(out)
}

// ---- Campaigns ----

var fwCampaignUnsupported = map[string]string{
	"dataPartitions": "data partitions are a gated feature",
	"signalsToFetch": "signal fetching is a gated feature",
}

func fwCheckCampaign(input map[string]any) error {
	if err := fwNoControl(input); err != nil {
		return err
	}
	for _, member := range []string{"dataPartitions", "signalsToFetch"} {
		if _, ok := input[member]; ok {
			return fwInvalid("%s is not supported by the simulator: %s.", member, fwCampaignUnsupported[member])
		}
	}
	// The model decoder admits exactly one member of the collection scheme
	// and of each destination union.
	destinations, _ := input["dataDestinationConfigs"].([]any)
	for _, value := range destinations {
		if _, ok := value.(map[string]any)["mqttTopicConfig"]; ok {
			return fwInvalid("mqttTopicConfig is a gated feature that the simulator does not support.")
		}
	}
	signals, _ := input["signalsToCollect"].([]any)
	if len(signals) > fwMaxCampaignSignals {
		return fwFault("limit", "LimitExceededException", fmt.Sprintf("A campaign collects at most %d signals.", fwMaxCampaignSignals), dataText(input["name"]), "campaign")
	}
	seen := map[string]bool{}
	for _, value := range signals {
		signal, _ := value.(map[string]any)
		name := dataText(signal["name"])
		if seen[name] {
			return fwInvalid("The signal %s is collected more than once.", name)
		}
		seen[name] = true
		if _, ok := signal["dataPartitionId"]; ok {
			return fwInvalid("dataPartitionId is not supported by the simulator: data partitions are a gated feature.")
		}
	}
	if start, ok := input["startTime"].(time.Time); ok {
		if expiry, ok := input["expiryTime"].(time.Time); ok && !expiry.After(start) {
			return fwInvalid("expiryTime must be later than startTime.")
		}
	}
	return nil
}

// fwCampaignChecks validates a new campaign against stored state: its
// target is a vehicle or fleet of the Region, and each collected signal and
// data extra dimension that is not a wildcard pattern is a sensor, actuator
// or attribute of its signal catalog.
func fwCampaignChecks(tx querier, r row) error {
	target := dataText(r.Document["targetArn"])
	found, err := findARN(tx, fwModel, target)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (found.Region != r.Region || found.Kind != "vehicle" && found.Kind != "fleet") {
		return fwNotFound("target", target)
	}
	if err != nil {
		return err
	}
	catalog, err := fwByARN(tx, r.Region, "signalCatalog", dataText(r.Document["signalCatalogArn"]))
	if err != nil {
		return err
	}
	known, err := fwSignals(tx, catalog.ID)
	if err != nil {
		return err
	}
	signals, _ := r.Document["signalsToCollect"].([]any)
	for _, value := range signals {
		name := dataText(value.(map[string]any)["name"])
		if !strings.Contains(name, "*") && !known[name] {
			return fwInvalid("The signal %s is not a sensor, actuator or attribute of the signal catalog.", name)
		}
	}
	dimensions, _ := r.Document["dataExtraDimensions"].([]any)
	return fwDimensions(known, dimensions)
}

// fwSignals is the set of nodes of a signal catalog, true for the
// sensors, actuators and attributes.
func fwSignals(tx querier, catalogID string) (map[string]bool, error) {
	nodes, err := fwCatalogNodes(tx, catalogID)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, n := range nodes {
		known[n.fqn] = n.kind != "branch"
	}
	return known, nil
}

func fwDimensions(known map[string]bool, dimensions []any) error {
	for _, value := range dimensions {
		if !known[dataText(value)] {
			return fwInvalid("The data extra dimension %s is not a sensor, actuator or attribute of the signal catalog.", dataText(value))
		}
	}
	return nil
}

// fwAuthorizeRefs authorizes the request's action on the resources that
// the named members reference, before run. The service authorization
// reference lists those resource types for the action next to the
// resource the action creates or updates; an absent member is skipped.
func fwAuthorizeRefs(run func(*request) (map[string]any, error), members ...string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		for _, member := range members {
			if arn := dataText(q.input[member]); arn != "" {
				if err := q.authorize(arn); err != nil {
					return nil, err
				}
			}
		}
		return run(q)
	}
}

func fwCreateCampaign(q *request) (map[string]any, error) {
	// iam:PassRole is a dependent action of CreateCampaign (service
	// authorization reference); the Timestream destination names the role.
	destinations, _ := q.input["dataDestinationConfigs"].([]any)
	for _, value := range destinations {
		if config, ok := value.(map[string]any)["timestreamConfig"].(map[string]any); ok {
			if err := q.authorizeAction("iam:PassRole", dataText(config["executionRoleArn"])); err != nil {
				return nil, err
			}
		}
	}
	return fwCreate(q)
}

// fwCampaignMoves are the UpdateCampaign actions and the status each one
// leaves from and moves to (the API reference's action descriptions).
var fwCampaignMoves = map[string]struct{ from, to string }{
	"APPROVE": {"WAITING_FOR_APPROVAL", "RUNNING"},
	"SUSPEND": {"RUNNING", "SUSPENDED"},
	"RESUME":  {"SUSPENDED", "RUNNING"},
}

func fwUpdateCampaign(q *request) (map[string]any, error) {
	name, action := dataText(q.input["name"]), dataText(q.input["action"])
	r, err := fwChange(q, "campaign", "campaign", name, func(tx *sql.Tx, r *row) error {
		if move, ok := fwCampaignMoves[action]; ok {
			if r.Document["status"] != move.from {
				return fwInvalid("%s applies to a %s campaign; the campaign %s is %v.", action, move.from, r.Name, r.Document["status"])
			}
			r.Document["status"] = move.to
			if _, sent := q.input["description"]; sent {
				return fwInvalid("description is changed only by the UPDATE action.")
			}
			if _, sent := q.input["dataExtraDimensions"]; sent {
				return fwInvalid("dataExtraDimensions are changed only by the UPDATE action.")
			}
			return nil
		}
		if text, ok := q.input["description"].(string); ok {
			r.Document["description"] = text
		}
		if dimensions, ok := q.input["dataExtraDimensions"].([]any); ok {
			catalog, err := fwByARN(tx, q.region, "signalCatalog", dataText(r.Document["signalCatalogArn"]))
			if err != nil {
				return err
			}
			known, err := fwSignals(tx, catalog.ID)
			if err != nil {
				return err
			}
			if err := fwDimensions(known, dimensions); err != nil {
				return err
			}
			r.Document["dataExtraDimensions"] = dimensions
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.fwOutput(map[string]any{"name": r.Name, "arn": r.ARN, "status": r.Document["status"]})
}

// fwVehicleCampaigns lists the campaigns that target the vehicle or one of its fleets.
func fwVehicleCampaigns(db querier, v row) ([]row, error) {
	targets := append([]string{v.ARN}, fwFleetARNs(v)...)
	campaigns, err := listKind(db, fwModel, "campaign")
	return slices.DeleteFunc(campaigns, func(c row) bool {
		return c.Region != v.Region || !slices.Contains(targets, dataText(c.Document["targetArn"]))
	}), err
}

// fwVehicleStatus reports each campaign that targets the vehicle or one of
// its fleets. No vehicle ever checks in, so an approved campaign stays READY.
func fwVehicleStatus(q *request) (map[string]any, error) {
	name := dataText(q.input["vehicleName"])
	if err := q.authorize(fwARN(q, "vehicle", name)); err != nil {
		return nil, err
	}
	db := q.e.store.db
	v, err := fwLoad(q, db, "vehicle", name)
	if err != nil {
		return nil, err
	}
	campaigns, err := fwVehicleCampaigns(db, v)
	if err != nil {
		return nil, err
	}
	state := map[string]string{"WAITING_FOR_APPROVAL": "CREATED", "RUNNING": "READY", "SUSPENDED": "SUSPENDED"}
	items := []any{}
	for _, c := range campaigns {
		items = append(items, map[string]any{"campaignName": c.Name, "vehicleName": v.Name, "status": state[dataText(c.Document["status"])]})
	}
	page, next, err := fwPage(q, fingerprint(q.input, "nextToken", "maxResults"), items)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"campaigns": page}
	if next != "" {
		out["nextToken"] = next
	}
	return q.fwOutput(out)
}

func fwRefuseScope(input map[string]any) error {
	if _, ok := input["listResponseScope"]; ok {
		return fwInvalid("listResponseScope is not supported by the simulator; lists return full summaries.")
	}
	for _, member := range []string{"attributeNames", "attributeValues"} {
		if _, ok := input[member]; ok {
			return fwInvalid("%s filters are not supported by the simulator.", member)
		}
	}
	return nil
}

var fwTimes = map[string]any{"creationTime": "$now", "lastModificationTime": "$now"}

func fwGenerate(extra map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range fwTimes {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

var iotFleetWise = &Service{
	Model: fwModel, Title: "AWS IoT FleetWise", IAMPrefix: "iotfleetwise", Issues: []int{156},
	Resources: []*Resource{
		{Kind: "signalCatalog", Shape: "GetSignalCatalogResponse", Summary: "SignalCatalogSummary", ID: "uuid",
			ARN:       "arn:{partition}:iotfleetwise:{region}:{account}:signal-catalog/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 1, Beside: []string{"nodes"}, TagOnCreate: "TagResource",
			InUse: "ConflictException", CheckCreate: fwCreateCatalog, Generate: fwGenerate(nil)},
		{Kind: "fleet", Shape: "GetFleetResponse", Summary: "FleetSummary", ID: "name",
			ARN:       "arn:{partition}:iotfleetwise:{region}:{account}:fleet/{name}",
			ARNMember: "arn", NameMember: "id", Unique: true, Limit: 100, TagOnCreate: "TagResource", InUse: "ValidationException",
			Aliases: map[string]string{"fleetId": "id"}, CheckRef: fwSameRegion, Refs: map[string]string{"signalCatalogArn": "signalCatalog"},
			Generate: fwGenerate(nil)},
		{Kind: "modelManifest", Shape: "GetModelManifestResponse", Summary: "ModelManifestSummary", ID: "uuid",
			ARN:       "arn:{partition}:iotfleetwise:{region}:{account}:model-manifest/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 150, Beside: []string{"nodes"}, TagOnCreate: "TagResource",
			InUse: "ConflictException", CheckRef: fwSameRegion, Refs: map[string]string{"signalCatalogArn": "signalCatalog"}, CheckCreate: fwCreateModel,
			Generate: fwGenerate(map[string]any{"status": "DRAFT"})},
		{Kind: "decoderManifest", Shape: "GetDecoderManifestResponse", Summary: "DecoderManifestSummary", ID: "uuid",
			ARN:       "arn:{partition}:iotfleetwise:{region}:{account}:decoder-manifest/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Beside: []string{"signalDecoders", "networkInterfaces"}, TagOnCreate: "TagResource",
			InUse: "ConflictException", CheckRef: fwSameRegion, Refs: map[string]string{"modelManifestArn": "modelManifest"}, CheckCreate: fwCreateDecoder,
			Generate: fwGenerate(map[string]any{"status": "DRAFT"})},
		{Kind: "vehicle", Shape: "GetVehicleResponse", Summary: "VehicleSummary", ID: "name",
			ARN:       "arn:{partition}:iotfleetwise:{region}:{account}:vehicle/{name}",
			ARNMember: "arn", NameMember: "vehicleName", Unique: true, Limit: fwMaxVehicles, Beside: []string{"associationBehavior", "fleetArns"}, TagOnCreate: "TagResource",
			CheckRef: fwSameRegion, Refs: map[string]string{"modelManifestArn": "modelManifest", "decoderManifestArn": "decoderManifest", "fleetArns[]": "fleet"},
			CheckCreate: fwCreateVehicle, Generate: fwGenerate(map[string]any{"attributes": map[string]any{}})},
		{Kind: "campaign", Shape: "GetCampaignResponse", Summary: "CampaignSummary", ID: "name",
			ARN:       "arn:{partition}:iotfleetwise:{region}:{account}:campaign/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 20, TagOnCreate: "TagResource",
			CheckRef: fwSameRegion, Refs: map[string]string{"signalCatalogArn": "signalCatalog"}, CheckCreate: fwCampaignChecks,
			// Defaults of the CreateCampaign API reference.
			Generate: fwGenerate(map[string]any{"status": "WAITING_FOR_APPROVAL", "startTime": "1970-01-01T00:00:00Z", "expiryTime": "9999-12-31T00:00:00Z",
				"postTriggerCollectionDuration": 0, "diagnosticsMode": "OFF", "spoolingMode": "OFF", "compression": "SNAPPY", "priority": 0, "dataExtraDimensions": []any{}})},
	},
	Ops: []Op{
		{Name: "CreateSignalCatalog", Kind: Create, Resource: "signalCatalog", Handle: fwCreate, Described: true, Check: func(in map[string]any) error { return fwCheckNodes(in, "nodes") }},
		{Name: "GetSignalCatalog", Kind: Read, Resource: "signalCatalog", Lookup: "name", By: "name", Handle: fwRead, Described: true},
		{Name: "ListSignalCatalogs", Kind: List, Resource: "signalCatalog", Handle: fwList, Described: true},
		{Name: "UpdateSignalCatalog", Kind: Update, Resource: "signalCatalog", Lookup: "name", By: "name", Fields: []string{"description"}, Handle: fwUpdateCatalog, Check: fwCheckUpdateCatalog, Described: true},
		{Name: "DeleteSignalCatalog", Kind: Delete, Resource: "signalCatalog", Lookup: "name", By: "name", IdempotentDelete: true, Handle: fwDelete, Described: true},
		{Name: "ListSignalCatalogNodes", Kind: Native, Handle: fwListCatalogNodes},
		{Name: "CreateFleet", Kind: Create, Resource: "fleet", Handle: fwAuthorizeRefs(fwCreate, "signalCatalogArn"), Described: true},
		{Name: "GetFleet", Kind: Read, Resource: "fleet", Lookup: "fleetId", By: "name", Handle: fwRead, Described: true},
		{Name: "ListFleets", Kind: List, Resource: "fleet", Handle: fwList, Described: true, Check: fwRefuseScope},
		{Name: "UpdateFleet", Kind: Update, Resource: "fleet", Lookup: "fleetId", By: "name", Fields: []string{"description"}, Touch: []string{"lastModificationTime"}, Handle: fwUpdate, Described: true},
		{Name: "DeleteFleet", Kind: Delete, Resource: "fleet", Lookup: "fleetId", By: "name", IdempotentDelete: true, CheckDelete: fwCheckTargetDelete, Handle: fwDelete, Described: true},
		{Name: "AssociateVehicleFleet", Kind: Native, Handle: fwMembership},
		{Name: "DisassociateVehicleFleet", Kind: Native, Handle: fwMembership},
		{Name: "ListVehiclesInFleet", Kind: Native, Handle: fwListMembership},
		{Name: "ListFleetsForVehicle", Kind: Native, Handle: fwListMembership},
		{Name: "CreateModelManifest", Kind: Create, Resource: "modelManifest", Handle: fwAuthorizeRefs(fwCreate, "signalCatalogArn"), Described: true, Check: fwCheckModel},
		{Name: "GetModelManifest", Kind: Read, Resource: "modelManifest", Lookup: "name", By: "name", Handle: fwRead, Described: true},
		{Name: "ListModelManifests", Kind: List, Resource: "modelManifest", Filters: map[string]string{"signalCatalogArn": "signalCatalogArn"}, Handle: fwList, Described: true, Check: fwRefuseScope},
		{Name: "UpdateModelManifest", Kind: Native, Handle: fwUpdateModel, Check: fwCheckModel},
		{Name: "DeleteModelManifest", Kind: Delete, Resource: "modelManifest", Lookup: "name", By: "name", IdempotentDelete: true, Handle: fwDelete, Described: true},
		{Name: "ListModelManifestNodes", Kind: Native, Handle: fwListModelNodes},
		{Name: "CreateDecoderManifest", Kind: Create, Resource: "decoderManifest", Handle: fwAuthorizeRefs(fwCreate, "modelManifestArn"), Described: true, Check: fwCheckDecoders},
		{Name: "GetDecoderManifest", Kind: Read, Resource: "decoderManifest", Lookup: "name", By: "name", Handle: fwRead, Described: true},
		{Name: "ListDecoderManifests", Kind: List, Resource: "decoderManifest", Filters: map[string]string{"modelManifestArn": "modelManifestArn"}, Handle: fwList, Described: true, Check: fwRefuseScope},
		{Name: "UpdateDecoderManifest", Kind: Native, Handle: fwUpdateDecoder, Check: fwCheckDecoders},
		{Name: "DeleteDecoderManifest", Kind: Delete, Resource: "decoderManifest", Lookup: "name", By: "name", IdempotentDelete: true, Handle: fwDelete, Described: true},
		{Name: "ListDecoderManifestSignals", Kind: Native, Handle: fwListDecoderParts},
		{Name: "ListDecoderManifestNetworkInterfaces", Kind: Native, Handle: fwListDecoderParts},
		{Name: "CreateVehicle", Kind: Create, Resource: "vehicle", Handle: fwAuthorizeRefs(fwCreate, "modelManifestArn", "decoderManifestArn"), Described: true, Check: fwCheckVehicle},
		{Name: "GetVehicle", Kind: Read, Resource: "vehicle", Lookup: "vehicleName", By: "name", Handle: fwRead, Described: true},
		{Name: "ListVehicles", Kind: List, Resource: "vehicle", Filters: map[string]string{"modelManifestArn": "modelManifestArn"}, Handle: fwList, Described: true, Check: fwRefuseScope},
		{Name: "UpdateVehicle", Kind: Native, Handle: fwAuthorizeRefs(fwUpdateVehicle, "modelManifestArn", "decoderManifestArn"), Check: fwCheckUpdateVehicle},
		{Name: "DeleteVehicle", Kind: Delete, Resource: "vehicle", Lookup: "vehicleName", By: "name", IdempotentDelete: true, CheckDelete: fwCheckTargetDelete, Handle: fwDelete, Described: true},
		{Name: "GetVehicleStatus", Kind: Native, Handle: fwVehicleStatus},
		{Name: "CreateCampaign", Kind: Create, Resource: "campaign", Handle: fwAuthorizeRefs(fwCreateCampaign, "targetArn", "signalCatalogArn"), Described: true, Check: fwCheckCampaign},
		{Name: "GetCampaign", Kind: Read, Resource: "campaign", Lookup: "name", By: "name", Handle: fwRead, Described: true},
		{Name: "ListCampaigns", Kind: List, Resource: "campaign", Filters: map[string]string{"status": "status"}, Handle: fwList, Described: true, Check: fwRefuseScope},
		{Name: "UpdateCampaign", Kind: Native, Handle: fwUpdateCampaign},
		{Name: "DeleteCampaign", Kind: Delete, Resource: "campaign", Lookup: "name", By: "name", Handle: fwDelete, Described: true},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN"},
	},
	Bounds: []string{
		"AWS IoT FleetWise is no longer open to new customers and gives no shutdown date (the availability notice on each API reference page); the simulator answers as for an existing customer, so creation works where a new AWS account would be refused. Signal catalogs, vehicle models (model manifests), decoder manifests, vehicles, fleets and campaigns are stored and checked against each other, but no vehicle connects: telemetry reaches AWS only through the Edge Agent over MQTT, the pinned model has no ingestion operation, no Edge Agent checks in and campaigns are never deployed. The simulator's operator can instead supply decoded samples of a vehicle through a local control. RegisterAccount, encryption and logging settings, state templates, ImportSignalCatalog, ImportDecoderManifest, BatchCreateVehicle and BatchUpdateVehicle return UnknownOperationException with HTTP 501. AccessDeniedException is HTTP 400, as the API reference's Errors sections give it.",
		"Signal catalog nodes are branches, sensors, actuators and attributes; custom structs, custom properties, STRUCT data types and structFullyQualifiedName (vision system data) are refused with ValidationException, and parent branches are not required. A Region holds one signal catalog and a catalog at most 5000 nodes (documented quotas). UpdateSignalCatalog adds, updates and removes nodes in one transaction and refuses with InvalidNodeException a node that is missing, already present, used by a vehicle model, or named (not through a wildcard) as a signal to collect or an extra dimension of a campaign; such a node also cannot change its kind (simulator choices). Deleting a signal catalog, vehicle model or decoder manifest that another resource references answers ConflictException; deleting a fleet that has vehicles answers ValidationException (the operation models no ConflictException). Deleting a missing resource of these kinds succeeds, as their delete operations model no not-found error. A vehicle or fleet that a campaign targets cannot be deleted until the campaign is (ValidationException, a simulator choice); deleting a missing campaign answers ResourceNotFoundException, which DeleteCampaign models.",
		"A vehicle model starts DRAFT; its nodes must be nodes of its signal catalog (else InvalidSignalsException). UpdateModelManifest edits a DRAFT model, ACTIVE models cannot be edited (ValidationException), a model that vehicles use cannot be updated (ConflictException), a node that a decoder manifest of the model decodes cannot be removed (InvalidSignalsException, a simulator choice), and status INVALID and VALIDATING are refused. A Region holds at most 150 vehicle models (documented quota).",
		"Decoder manifests hold CAN and OBD II signal decoders and network interfaces; vehicle middleware, custom decoding and defaultForUnmappedSignals are refused. Each decoder must name a node of the vehicle model and a network interface of the matching type, names are unique, and a model has at most 100 decoder manifests (documented quota); failures answer DecoderManifestValidationException with the modeled reason. A decoder manifest becomes ACTIVE only when every sensor and actuator of its vehicle model has a decoder, ACTIVE decoder manifests cannot be edited, and one that vehicles use cannot be updated.",
		"CreateVehicle needs an ACTIVE vehicle model and an ACTIVE decoder manifest of that model that decodes every sensor and actuator of the model (the model may have gained nodes after the decoder manifest became ACTIVE), and attributes that are attribute nodes of the model. associationBehavior CreateIotThing (the default here) creates the AWS IoT thing of the same name in the iot model, within its thing limit, and answers ConflictException when that thing exists; ValidateIotThingExists requires it. DeleteVehicle leaves the thing. UpdateVehicle replaces or merges attributes as attributeUpdateMode says (required with attributes) and checks the manifests again. State templates and ListVehicles attribute filters are refused.",
		"AssociateVehicleFleet and DisassociateVehicleFleet are authorized on the fleet and vehicle ARNs; a fleet holds at most 2000 vehicles (documented quota), and associating twice or disassociating a vehicle that is not a member succeeds without change (a simulator choice). ListVehiclesInFleet and ListFleetsForVehicle list in creation order.",
		"CreateCampaign targets a vehicle or fleet of the Region and collects signals that are sensors, actuators or attributes of its signal catalog (wildcard names are stored unchecked); at most 500 signals per campaign and 20 campaigns per Region (documented quotas). Destinations are Amazon S3 buckets or Amazon Timestream tables, whose execution role needs iam:PassRole; neither is checked before a delivery. MQTT destinations, data partitions and signal fetching (gated features) are refused. Omitted members take the API reference defaults (compression SNAPPY, diagnosticsMode and spoolingMode OFF, priority 0, postTriggerCollectionDuration 0, startTime 0 and expiryTime 9999-12-31). A campaign is WAITING_FOR_APPROVAL at once (CREATING is never reported); UpdateCampaign APPROVE moves it to RUNNING, SUSPEND from RUNNING to SUSPENDED, RESUME back to RUNNING, and UPDATE changes description and dataExtraDimensions in any status; other moves answer ValidationException (a simulator choice). A campaign keeps its status after expiryTime, but collects no sample from then on. GetVehicleStatus reports CREATED for a campaign awaiting approval, READY for a RUNNING one (no vehicle checks in) and SUSPENDED.",
		"The operator-only control POST /_simulator/v1/iotfleetwise/telemetry takes 1 to 1000 decoded samples of one vehicle (region, vehicleName, and samples with signal, timeMs and value). It is not an AWS API and participants cannot call it; it stands in for the Edge Agent and MQTT. Every signal must be decoded by the vehicle's decoder manifest and every value must be a scalar of the signal's data type (arrays and UNIX_TIMESTAMP are refused), else the whole fixture is refused. Each RUNNING campaign of the vehicle or its fleets then collects its signalsToCollect (an exact name before a wildcard, in which * stands for any characters) from startTime until expiryTime by the simulator's rule: a time-based campaign makes one collection event for each periodMs, counted from startTime, that has a sample; a condition-based one makes an event at each sample time at which its expression holds (only when it did not hold before with RISING_EDGE, and no sooner than minimumTriggerIntervalMs after the last one) and collects until postTriggerCollectionDuration later. A sample belongs to one event, minimumSamplingIntervalMs drops samples that follow too closely, and the newest maxSampleCount samples of a signal remain in an event. The expression subset is numeric and Boolean signals, decimal numbers, true, false, parentheses and + - * / < <= > >= == != && || !; a campaign with another expression collects nothing. The answer names, for each campaign, its events, rows, deliveries and the reason for whatever is missing.",
		"Collected rows go to the campaign's destinations with the columns of the developer guide. An S3 destination needs dataFormat JSON (PARQUET, the default, is not written) and a bucket of the Region, and gets one object of JSON lines per fixture under <prefix>/processed-data/year=YYYY/month=MM/day=DD/hour=HH/part-0000-<id>.json, or .json.gz unless storageCompressionFormat is NONE; time is in milliseconds since the epoch (a simulator choice). The bucket policy that AWS requires is not evaluated, because the local Amazon S3 has none. A Timestream destination needs an existing table of the Region and an execution role that trusts iotfleetwise.amazonaws.com and allows timestream:WriteRecords on it; dataExtraDimensions become dimensions there, and rows outside the table's memory store are rejected. Diagnostic trouble codes, SNAPPY compression and spooling belong to the Edge Agent and are not simulated.",
		"Lists return 100 entries when maxResults is absent (a simulator choice) and signed nextToken values; listResponseScope is refused. Requests whose strings carry control characters are refused with ValidationException. A referenced signal catalog, vehicle model, decoder manifest or fleet must be in the request's Region; another Region's ARN answers ResourceNotFoundException. As the service authorization reference lists, CreateFleet, CreateModelManifest, CreateDecoderManifest, CreateVehicle, CreateCampaign and UpdateVehicle also authorize their action on each resource the request references (signal catalog, model and decoder manifests, campaign target).",
	},
}
