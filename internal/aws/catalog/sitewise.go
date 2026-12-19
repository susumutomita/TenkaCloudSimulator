package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// AWS IoT SiteWise asset models, assets, asset associations and asset property
// values. Asset models and assets are rows of aws_catalog_resources (kinds
// "assetModel" and "asset"), so the shared tag operations, Region isolation
// and restarts need no other table. Associations and property values live in
// their own tables keyed by the asset ARN and are removed with the asset.
// Lifecycle states are evaluated on read against the engine clock.

const siteWiseSchema = `
CREATE TABLE IF NOT EXISTS aws_sitewise_links(child TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, parent TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, hierarchy TEXT NOT NULL, seq INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS aws_sitewise_links_parent ON aws_sitewise_links(parent, hierarchy);
CREATE TABLE IF NOT EXISTS aws_sitewise_values(asset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, property TEXT NOT NULL, sec INTEGER NOT NULL, nanos INTEGER NOT NULL, quality TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(asset, property, sec, nanos, quality));
`

// Simulator choices, reported in Bounds.
const (
	swTransitionMS   = 2000  // CREATING lasts this long before ACTIVE
	swMaxPointsStore = 10000 // stored data points per asset property
	swHistoryPage    = 100   // default GetAssetPropertyValueHistory page
)

// Documented values: the model's member documentation and "AWS IoT SiteWise
// endpoints and quotas".
const (
	swMaxModels      = 10000 // Number of asset models per Region per AWS account
	swMaxAssets      = 10000 // Number of assets per asset model
	swMaxChildren    = 2000  // Number of child assets per parent asset
	swMaxHierarchies = 30    // Number of hierarchy definitions per asset model
	swMaxProperties  = 500   // Number of properties at root of each asset model of type ASSET_MODEL
	swMaxPerSecond   = 10    // Number of data points per second per data quality per asset property
	swMaxEntries     = 10    // entries per BatchPutAssetPropertyValue request
	swMaxTQVs        = 10    // propertyValues per entry
	swListDefault    = 50    // list operations: Default 50
	swListMax        = 250
	swHistoryMax     = 20000
	swPastWindow     = 7 * 24 * time.Hour
	swFutureWindow   = 10 * time.Minute
	swMaxString      = 1024
	swMaxDouble      = 1e10
)

// swUUID is the ID pattern of the model without its lookahead, which RE2
// cannot express; swCheckID refuses the all-zero UUID separately.
var swUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const swZeroUUID = "00000000-0000-0000-0000-000000000000"

func swInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidRequestException", message: fmt.Sprintf(format, args...)}
}

func swNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

func swConflict(id, arn, format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictingOperationException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"resourceId": id, "resourceArn": arn}}
}

func swExists(id, arn, format string, args ...any) error {
	return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: fmt.Sprintf(format, args...),
		fields: map[string]any{"resourceId": id, "resourceArn": arn}}
}

func swLimit(format string, args ...any) error {
	return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf(format, args...)}
}

// swCheckID validates an identifier member. A CustomID may also be
// "externalId:" plus an external ID; external IDs are not supported.
func swCheckID(member, id string) error {
	if strings.HasPrefix(id, "externalId:") {
		return &fault{kind: "unsupported", code: "InvalidRequestException", message: member + ": external IDs are not supported by the simulator."}
	}
	if !swUUID.MatchString(id) || id == swZeroUUID {
		return swInvalid("%s must be a UUID.", member)
	}
	return nil
}

func swRefuse(input map[string]any, members ...string) error {
	for _, m := range members {
		if _, ok := input[m]; ok {
			return &fault{kind: "unsupported", code: "InvalidRequestException", message: m + " is not supported by the simulator."}
		}
	}
	return nil
}

func (q *request) swARN(kind, id string) string {
	return "arn:aws:iotsitewise:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + id
}

func (q *request) swProject(value map[string]any) (map[string]any, error) {
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	_ = dec.Decode(&normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	// Every value built here has the official output shape.
	out, _ := enc.project(q.official.Output, normalized, 0)
	projected, _ := out.(map[string]any)
	return projected, nil
}

// swPhase is the clock-evaluated lifecycle of an asset model or asset.
type swPhase struct {
	Phase     string `json:"Phase"`
	Since     int64  `json:"Since"`
	CreatedMS int64  `json:"CreatedMS"`
	UpdatedMS int64  `json:"UpdatedMS"`
}

func (p swPhase) state(now time.Time) string {
	if p.Phase == "CREATING" && now.UnixMilli()-p.Since < swTransitionMS {
		return "CREATING"
	}
	return "ACTIVE"
}

func swTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

type swProperty struct {
	ID         string  `json:"ID"`
	Name       string  `json:"Name"`
	DataType   string  `json:"DataType"`
	Unit       string  `json:"Unit,omitempty"`
	Kind       string  `json:"Kind"` // attribute or measurement
	Default    *string `json:"Default,omitempty"`
	Forwarding string  `json:"Forwarding,omitempty"`
}

type swHierarchy struct {
	ID    string `json:"ID"`
	Name  string `json:"Name"`
	Child string `json:"Child"`
}

// swModel is the stored document of an asset model row.
type swModel struct {
	Description string        `json:"Description,omitempty"`
	Properties  []swProperty  `json:"Properties"`
	Hierarchies []swHierarchy `json:"Hierarchies"`
	swPhase
}

// swAsset is the stored document of an asset row.
type swAsset struct {
	Model       string `json:"Model"`
	Description string `json:"Description,omitempty"`
	swPhase
}

func swModelOf(r row) (swModel, error) {
	var m swModel
	if err := decodeDoc(r.Document, &m); err != nil || m.Phase == "" || m.Properties == nil || m.Hierarchies == nil {
		return m, errors.New("stored AWS IoT SiteWise asset model is invalid")
	}
	return m, nil
}

func swAssetOf(r row) (swAsset, error) {
	var a swAsset
	if err := decodeDoc(r.Document, &a); err != nil || a.Phase == "" || a.Model == "" {
		return a, errors.New("stored AWS IoT SiteWise asset is invalid")
	}
	return a, nil
}

func (q *request) swRow(db querier, kind, id string) (row, bool, error) {
	r, err := findBy(db, "iotsitewise", q.region, kind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	return r, err == nil, err
}

func (m swModel) property(id string) (swProperty, bool) {
	for _, p := range m.Properties {
		if p.ID == id {
			return p, true
		}
	}
	return swProperty{}, false
}

func (m swModel) hierarchy(id string) (swHierarchy, bool) {
	for _, h := range m.Hierarchies {
		if h.ID == id {
			return h, true
		}
	}
	return swHierarchy{}, false
}

func swPropertyView(p swProperty) map[string]any {
	view := map[string]any{"id": p.ID, "name": p.Name, "dataType": p.DataType}
	if p.Unit != "" {
		view["unit"] = p.Unit
	}
	return view
}

func swModelPropertyView(p swProperty) map[string]any {
	view := swPropertyView(p)
	switch p.Kind {
	case "attribute":
		attr := map[string]any{}
		if p.Default != nil {
			attr["defaultValue"] = *p.Default
		}
		view["type"] = map[string]any{"attribute": attr}
	default:
		m := map[string]any{}
		if p.Forwarding != "" {
			m["processingConfig"] = map[string]any{"forwardingConfig": map[string]any{"state": p.Forwarding}}
		}
		view["type"] = map[string]any{"measurement": m}
	}
	return view
}

func (q *request) swModelView(r row, m swModel, exclude bool) map[string]any {
	props := []any{}
	if !exclude {
		for _, p := range m.Properties {
			props = append(props, swModelPropertyView(p))
		}
	}
	hier := []any{}
	for _, h := range m.Hierarchies {
		hier = append(hier, map[string]any{"id": h.ID, "name": h.Name, "childAssetModelId": h.Child})
	}
	out := map[string]any{"assetModelId": r.ID, "assetModelArn": r.ARN, "assetModelName": r.Name, "assetModelType": "ASSET_MODEL",
		"assetModelProperties": props, "assetModelHierarchies": hier, "assetModelCompositeModels": []any{},
		"assetModelCreationDate": swTime(m.CreatedMS), "assetModelLastUpdateDate": swTime(m.UpdatedMS),
		"assetModelStatus": map[string]any{"state": m.state(q.now())}}
	if m.Description != "" {
		out["assetModelDescription"] = m.Description
	}
	return out
}

func (q *request) swModelSummary(r row, m swModel) map[string]any {
	out := map[string]any{"id": r.ID, "arn": r.ARN, "name": r.Name, "assetModelType": "ASSET_MODEL",
		"creationDate": swTime(m.CreatedMS), "lastUpdateDate": swTime(m.UpdatedMS), "status": map[string]any{"state": m.state(q.now())}}
	if m.Description != "" {
		out["description"] = m.Description
	}
	return out
}

func (q *request) swAssetSummary(r row, a swAsset, m swModel) map[string]any {
	hier := []any{}
	for _, h := range m.Hierarchies {
		hier = append(hier, map[string]any{"id": h.ID, "name": h.Name})
	}
	out := map[string]any{"id": r.ID, "arn": r.ARN, "name": r.Name, "assetModelId": a.Model, "hierarchies": hier,
		"creationDate": swTime(a.CreatedMS), "lastUpdateDate": swTime(a.UpdatedMS), "status": map[string]any{"state": a.state(q.now())}}
	if a.Description != "" {
		out["description"] = a.Description
	}
	return out
}

// swTags reads the TagMap member; the model bounds it to 1 to 50 tags.
func swTags(q *request) map[string]string {
	tags := map[string]string{}
	if raw, ok := q.input["tags"].(map[string]any); ok {
		for k, v := range raw {
			tags[k], _ = v.(string)
		}
	}
	return tags
}

// swTagOnCreate authorizes iotsitewise:TagResource on a new resource that is
// created with tags, as the service authorization reference lists it.
func (q *request) swTagOnCreate(arn string, tags map[string]string) error {
	if len(tags) == 0 {
		return nil
	}
	return q.authorizeAction("iotsitewise:TagResource", arn)
}

// swReplay returns the resource a client token already created in this
// Region for the same operation, or refuses a token reused with different
// parameters. Tokens are kept for the catalog's idempotency lifetime.
func (q *request) swReplay(tx *sql.Tx) (string, bool, error) {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return "", false, nil
	}
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service='iotsitewise' AND region=? AND operation=? AND token=? AND created>?",
		q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if previous != fingerprint(q.input, "clientToken") {
		return "", false, swInvalid("The client token was already used with different parameters.")
	}
	return arn, true, nil
}

func (q *request) swRemember(tx *sql.Tx, arn string) error {
	token, _ := q.input["clientToken"].(string)
	if token == "" {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE service='iotsitewise' AND created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return swLimit("The simulator client-token budget is exhausted.")
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		"iotsitewise", q.region, q.op.Name, token, fingerprint(q.input, "clientToken"), arn, q.now().Unix()))
}

// swListPage reads maxResults (1 to 250, default 50, as the model documents)
// and nextToken of a list request.
func (q *request) swListPage(scope string) (int, int64, error) {
	limit := swListDefault
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n) // the model bounds it to 1..250
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, swInvalid("The nextToken does not belong to this request.")
		}
	}
	return limit, after, nil
}

// swCheckDefault checks an attribute default against the property's data
// type: the ranges of "Define static data (attributes)".
func swCheckDefault(dataType, value string) error {
	switch dataType {
	case "INTEGER":
		if _, err := strconv.ParseInt(value, 10, 32); err != nil {
			return swInvalid("defaultValue %q is not a 32-bit integer.", value)
		}
	case "DOUBLE":
		f, err := strconv.ParseFloat(value, 64)
		if err != nil || f < -1e100 || f > 1e100 {
			return swInvalid("defaultValue %q is not a double in [-10^100, 10^100].", value)
		}
	case "BOOLEAN":
		if value != "true" && value != "false" {
			return swInvalid("defaultValue %q is not true or false.", value)
		}
	default:
		if len(value) > swMaxString {
			return swInvalid("defaultValue is longer than 1024 bytes.")
		}
	}
	return nil
}

func swCheckText(member, value string) error {
	if !utf8.ValidString(value) || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return swInvalid("%s must not contain control characters.", member)
	}
	return nil
}

func swProperties(list []any, ids map[string]bool) ([]swProperty, error) {
	if len(list) > swMaxProperties {
		return nil, swLimit("An asset model has at most %d properties.", swMaxProperties)
	}
	out := []swProperty{}
	for _, item := range list {
		in := item.(map[string]any)
		if _, ok := in["externalId"]; ok {
			return nil, &fault{kind: "unsupported", code: "InvalidRequestException", message: "Property external IDs are not supported by the simulator."}
		}
		if _, ok := in["dataTypeSpec"]; ok {
			return nil, &fault{kind: "unsupported", code: "InvalidRequestException", message: "dataTypeSpec is not supported: STRUCT properties are not supported by the simulator."}
		}
		p := swProperty{}
		p.Name, _ = in["name"].(string)
		p.DataType, _ = in["dataType"].(string)
		p.Unit, _ = in["unit"].(string)
		if p.DataType == "STRUCT" {
			return nil, &fault{kind: "unsupported", code: "InvalidRequestException", message: "STRUCT properties are not supported by the simulator."}
		}
		kind, _ := in["type"].(map[string]any)
		if len(kind) != 1 {
			return nil, swInvalid("Property %s must specify exactly one type.", p.Name)
		}
		switch {
		case kind["attribute"] != nil:
			p.Kind = "attribute"
			if v, ok := kind["attribute"].(map[string]any)["defaultValue"].(string); ok {
				if err := swCheckDefault(p.DataType, v); err != nil {
					return nil, err
				}
				p.Default = &v
			}
		case kind["measurement"] != nil:
			p.Kind = "measurement"
			if cfg, ok := kind["measurement"].(map[string]any)["processingConfig"].(map[string]any); ok {
				p.Forwarding, _ = cfg["forwardingConfig"].(map[string]any)["state"].(string)
			}
		default:
			return nil, &fault{kind: "unsupported", code: "InvalidRequestException", message: "Transform and metric properties are not supported: the simulator evaluates no formula expressions."}
		}
		id, err := swNewID(in["id"], "property id", ids)
		if err != nil {
			return nil, err
		}
		p.ID = id
		out = append(out, p)
	}
	return out, nil
}

// swNewID returns the client-supplied ID or a new UUID, unique within ids.
func swNewID(value any, member string, ids map[string]bool) (string, error) {
	id, given := value.(string)
	if given {
		if err := swCheckID(member, id); err != nil {
			return "", err
		}
	} else {
		var err error
		if id, err = newID("uuid", ""); err != nil {
			return "", err
		}
	}
	if ids[id] {
		return "", swInvalid("The %s %s is used twice.", member, id)
	}
	ids[id] = true
	return id, nil
}

func swCreateAssetModel(q *request) (map[string]any, error) {
	if err := swRefuse(q.input, "assetModelExternalId"); err != nil {
		return nil, err
	}
	if t, ok := q.input["assetModelType"].(string); ok && t != "ASSET_MODEL" {
		return nil, &fault{kind: "unsupported", code: "InvalidRequestException", message: "Only the ASSET_MODEL type is supported by the simulator."}
	}
	if list, _ := q.input["assetModelCompositeModels"].([]any); len(list) > 0 {
		return nil, &fault{kind: "unsupported", code: "InvalidRequestException", message: "Composite models are not supported by the simulator."}
	}
	name, _ := q.input["assetModelName"].(string)
	m := swModel{Hierarchies: []swHierarchy{}}
	m.Description, _ = q.input["assetModelDescription"].(string)
	for member, value := range map[string]string{"assetModelName": name, "assetModelDescription": m.Description} {
		if err := swCheckText(member, value); err != nil {
			return nil, err
		}
	}
	ids := map[string]bool{}
	id, err := swNewID(q.input["assetModelId"], "assetModelId", ids)
	if err != nil {
		return nil, err
	}
	props, _ := q.input["assetModelProperties"].([]any)
	if m.Properties, err = swProperties(props, ids); err != nil {
		return nil, err
	}
	hier, _ := q.input["assetModelHierarchies"].([]any)
	if len(hier) > swMaxHierarchies {
		return nil, swLimit("An asset model has at most %d hierarchy definitions.", swMaxHierarchies)
	}
	for _, item := range hier {
		in := item.(map[string]any)
		if err := swRefuse(in, "externalId"); err != nil {
			return nil, err
		}
		h := swHierarchy{}
		h.Name, _ = in["name"].(string)
		h.Child, _ = in["childAssetModelId"].(string)
		if err := swCheckID("childAssetModelId", h.Child); err != nil {
			return nil, err
		}
		if h.ID, err = swNewID(in["id"], "hierarchy id", ids); err != nil {
			return nil, err
		}
		m.Hierarchies = append(m.Hierarchies, h)
	}
	tags := swTags(q)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	arn := q.swARN("asset-model", id)
	if err := q.swTagOnCreate(arn, tags); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	m.swPhase = swPhase{Phase: "CREATING", Since: now, CreatedMS: now, UpdatedMS: now}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.swReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			r, found, err := findARNRow(tx, previous)
			if err != nil {
				return err
			}
			if !found {
				return swInvalid("The client token names an asset model that no longer exists.")
			}
			prev, err := swModelOf(r)
			if err != nil {
				return err
			}
			out = map[string]any{"assetModelId": r.ID, "assetModelArn": r.ARN, "assetModelStatus": map[string]any{"state": prev.state(q.now())}}
			return nil
		}
		existing, err := list(tx, "iotsitewise", q.region, "assetModel", "")
		if err != nil {
			return err
		}
		if len(existing) >= swMaxModels {
			return swLimit("A Region has at most %d asset models.", swMaxModels)
		}
		for _, r := range existing {
			if r.Name == name {
				return swExists(r.ID, r.ARN, "An asset model named %s already exists.", name)
			}
			if r.ID == id {
				return swExists(r.ID, r.ARN, "An asset model with ID %s already exists.", id)
			}
		}
		for _, h := range m.Hierarchies {
			if h.Child == id {
				continue
			}
			if _, found, err := q.swRow(tx, "assetModel", h.Child); err != nil || !found {
				if err == nil {
					err = swNotFound("Asset model %s was not found.", h.Child)
				}
				return err
			}
		}
		doc, _ := encodeDoc(m)
		r := row{Service: "iotsitewise", Region: q.region, Kind: "assetModel", ID: id, Name: name, ARN: arn, Document: doc, Tags: tags}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		out = map[string]any{"assetModelId": id, "assetModelArn": arn, "assetModelStatus": map[string]any{"state": "CREATING"}}
		return q.swRemember(tx, arn)
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(out)
}

func findARNRow(db querier, arn string) (row, bool, error) {
	r, err := findARN(db, "iotsitewise", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	return r, err == nil, err
}

// swTarget resolves an asset model or asset by its UUID member after
// authorizing its ARN, so a denied caller learns nothing about existence.
func (q *request) swTarget(db querier, kind, member string) (row, error) {
	id, _ := q.input[member].(string)
	if err := swCheckID(member, id); err != nil {
		return row{}, err
	}
	arnKind := map[string]string{"assetModel": "asset-model", "asset": "asset"}[kind]
	if err := q.authorize(q.swARN(arnKind, id)); err != nil {
		return row{}, err
	}
	r, found, err := q.swRow(db, kind, id)
	if err != nil {
		return row{}, err
	}
	if !found {
		return row{}, swNotFound("The %s %s was not found.", arnKind, id)
	}
	return r, nil
}

func swDescribeAssetModel(q *request) (map[string]any, error) {
	r, err := q.swTarget(q.readStore(), "assetModel", "assetModelId")
	if err != nil {
		return nil, err
	}
	m, err := swModelOf(r)
	if err != nil {
		return nil, err
	}
	exclude, _ := q.input["excludeProperties"].(bool)
	return q.swProject(q.swModelView(r, m, exclude))
}

func swListAssetModels(q *request) (map[string]any, error) {
	limit, after, err := q.swListPage("assetModel")
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if types, ok := q.input["assetModelTypes"].([]any); ok && !slices.Contains(types, any("ASSET_MODEL")) {
		// Only ASSET_MODEL models exist in the simulator.
		return q.swProject(map[string]any{"assetModelSummaries": []any{}})
	}
	rows, err := list(q.readStore(), "iotsitewise", q.region, "assetModel", "")
	if err != nil {
		return nil, err
	}
	items, out, last := []any{}, map[string]any{}, after
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(items) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, "assetModel", last)
			break
		}
		m, err := swModelOf(r)
		if err != nil {
			return nil, err
		}
		items = append(items, q.swModelSummary(r, m))
		last = r.Seq
	}
	out["assetModelSummaries"] = items
	return q.swProject(out)
}

// swDeleteAssetModel refuses a model with assets ("You must delete all assets
// created from an asset model before you can delete the model") and a model
// that another model's hierarchy names, then removes it at once.
func swDeleteAssetModel(q *request) (map[string]any, error) {
	if err := swRefuse(q.input, "ifMatch", "ifNoneMatch", "matchForVersionType"); err != nil {
		return nil, err
	}
	id, _ := q.input["assetModelId"].(string)
	if err := swCheckID("assetModelId", id); err != nil {
		return nil, err
	}
	if err := q.authorize(q.swARN("asset-model", id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := q.swRow(tx, "assetModel", id)
		if err != nil {
			return err
		}
		if !found {
			return swNotFound("The asset-model %s was not found.", id)
		}
		var assets int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='iotsitewise' AND region=? AND kind='asset' AND json_extract(document,'$.Model')=?", q.region, id).Scan(&assets); err != nil {
			return err
		}
		if assets > 0 {
			return swConflict(r.ID, r.ARN, "Delete the %d assets of asset model %s first.", assets, id)
		}
		models, err := list(tx, "iotsitewise", q.region, "assetModel", "")
		if err != nil {
			return err
		}
		for _, other := range models {
			if other.ID == id {
				continue
			}
			om, err := swModelOf(other)
			if err != nil {
				return err
			}
			for _, h := range om.Hierarchies {
				if h.Child == id {
					return swConflict(r.ID, r.ARN, "Asset model %s names this model in hierarchy %s.", other.ID, h.Name)
				}
			}
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(map[string]any{"assetModelStatus": map[string]any{"state": "DELETING"}})
}

func swCreateAsset(q *request) (map[string]any, error) {
	if err := swRefuse(q.input, "assetExternalId"); err != nil {
		return nil, err
	}
	name, _ := q.input["assetName"].(string)
	a := swAsset{}
	a.Description, _ = q.input["assetDescription"].(string)
	for member, value := range map[string]string{"assetName": name, "assetDescription": a.Description} {
		if err := swCheckText(member, value); err != nil {
			return nil, err
		}
	}
	a.Model, _ = q.input["assetModelId"].(string)
	if err := swCheckID("assetModelId", a.Model); err != nil {
		return nil, err
	}
	id, err := swNewID(q.input["assetId"], "assetId", map[string]bool{})
	if err != nil {
		return nil, err
	}
	tags := swTags(q)
	// CreateAsset lists the asset-model resource type.
	if err := q.authorize(q.swARN("asset-model", a.Model)); err != nil {
		return nil, err
	}
	arn := q.swARN("asset", id)
	if err := q.swTagOnCreate(arn, tags); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	a.swPhase = swPhase{Phase: "CREATING", Since: now, CreatedMS: now, UpdatedMS: now}
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.swReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			r, found, err := findARNRow(tx, previous)
			if err != nil {
				return err
			}
			if !found {
				return swInvalid("The client token names an asset that no longer exists.")
			}
			prev, err := swAssetOf(r)
			if err != nil {
				return err
			}
			out = map[string]any{"assetId": r.ID, "assetArn": r.ARN, "assetStatus": map[string]any{"state": prev.state(q.now())}}
			return nil
		}
		mr, found, err := q.swRow(tx, "assetModel", a.Model)
		if err != nil {
			return err
		}
		if !found {
			return swNotFound("The asset-model %s was not found.", a.Model)
		}
		m, err := swModelOf(mr)
		if err != nil {
			return err
		}
		if m.state(q.now()) != "ACTIVE" {
			return swConflict(mr.ID, mr.ARN, "Asset model %s is %s; it must be ACTIVE.", a.Model, m.state(q.now()))
		}
		if r, found, err := q.swRow(tx, "asset", id); err != nil || found {
			if err == nil {
				err = swExists(r.ID, r.ARN, "An asset with ID %s already exists.", id)
			}
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='iotsitewise' AND region=? AND kind='asset' AND json_extract(document,'$.Model')=?", q.region, a.Model).Scan(&count); err != nil {
			return err
		}
		if count >= swMaxAssets {
			return swLimit("An asset model has at most %d assets.", swMaxAssets)
		}
		doc, _ := encodeDoc(a)
		r := row{Service: "iotsitewise", Region: q.region, Kind: "asset", ID: id, Name: name, ARN: arn, Document: doc, Tags: tags}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		out = map[string]any{"assetId": id, "assetArn": arn, "assetStatus": map[string]any{"state": "CREATING"}}
		return q.swRemember(tx, arn)
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(out)
}

// swAssetWithModel reads an asset and its model in one transaction, so a
// concurrent deletion answers not found instead of failing.
func (q *request) swAssetWithModel(db querier, r row) (swAsset, swModel, error) {
	a, err := swAssetOf(r)
	if err != nil {
		return a, swModel{}, err
	}
	mr, found, err := q.swRow(db, "assetModel", a.Model)
	if err != nil {
		return a, swModel{}, err
	}
	if !found {
		return a, swModel{}, errors.New("stored AWS IoT SiteWise asset names a missing asset model")
	}
	m, err := swModelOf(mr)
	return a, m, err
}

func (q *request) swRead(work func(tx *sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return work(tx)
}

func swDescribeAsset(q *request) (map[string]any, error) {
	id, _ := q.input["assetId"].(string)
	if err := swCheckID("assetId", id); err != nil {
		return nil, err
	}
	if err := q.authorize(q.swARN("asset", id)); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.swRead(func(tx *sql.Tx) error {
		r, found, err := q.swRow(tx, "asset", id)
		if err != nil {
			return err
		}
		if !found {
			return swNotFound("The asset %s was not found.", id)
		}
		a, m, err := q.swAssetWithModel(tx, r)
		if err != nil {
			return err
		}
		props := []any{}
		if exclude, _ := q.input["excludeProperties"].(bool); !exclude {
			for _, p := range m.Properties {
				props = append(props, swPropertyView(p))
			}
		}
		hier := []any{}
		for _, h := range m.Hierarchies {
			hier = append(hier, map[string]any{"id": h.ID, "name": h.Name})
		}
		out = map[string]any{"assetId": r.ID, "assetArn": r.ARN, "assetName": r.Name, "assetModelId": a.Model,
			"assetProperties": props, "assetHierarchies": hier, "assetCompositeModels": []any{},
			"assetCreationDate": swTime(a.CreatedMS), "assetLastUpdateDate": swTime(a.UpdatedMS), "assetStatus": map[string]any{"state": a.state(q.now())}}
		if a.Description != "" {
			out["assetDescription"] = a.Description
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(out)
}

// swListAssets lists the assets of a model (filter ALL, the default, which
// requires assetModelId) or the top-level assets (filter TOP_LEVEL).
func swListAssets(q *request) (map[string]any, error) {
	filter, _ := q.input["filter"].(string)
	model, byModel := q.input["assetModelId"].(string)
	if filter == "" {
		filter = "ALL"
	}
	if byModel {
		if err := swCheckID("assetModelId", model); err != nil {
			return nil, err
		}
	} else if filter == "ALL" {
		return nil, swInvalid("assetModelId is required when filter is ALL.")
	}
	limit, after, err := q.swListPage("asset")
	if err != nil {
		return nil, err
	}
	target := "*"
	if byModel {
		target = q.swARN("asset-model", model)
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.swRead(func(tx *sql.Tx) error {
		if byModel {
			if _, found, err := q.swRow(tx, "assetModel", model); err != nil || !found {
				if err == nil {
					err = swNotFound("The asset-model %s was not found.", model)
				}
				return err
			}
		}
		rows, err := list(tx, "iotsitewise", q.region, "asset", "")
		if err != nil {
			return err
		}
		items, last := []any{}, after
		for _, r := range rows {
			if r.Seq <= after {
				continue
			}
			a, m, err := q.swAssetWithModel(tx, r)
			if err != nil {
				return err
			}
			if byModel && a.Model != model {
				continue
			}
			if filter == "TOP_LEVEL" {
				var parents int
				if err := tx.QueryRow("SELECT count(*) FROM aws_sitewise_links WHERE child=?", r.ARN).Scan(&parents); err != nil {
					return err
				}
				if parents > 0 {
					continue
				}
			}
			if len(items) == limit {
				out["nextToken"] = pageToken(q.op.Name, q.region, "asset", last)
				break
			}
			items = append(items, q.swAssetSummary(r, a, m))
			last = r.Seq
		}
		out["assetSummaries"] = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(out)
}

// swDeleteAsset refuses an asset that has a parent or children ("you must
// first disassociate its child assets and disassociate it from its parent
// asset"), then removes it and all its property data at once.
func swDeleteAsset(q *request) (map[string]any, error) {
	id, _ := q.input["assetId"].(string)
	if err := swCheckID("assetId", id); err != nil {
		return nil, err
	}
	if err := q.authorize(q.swARN("asset", id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, found, err := q.swRow(tx, "asset", id)
		if err != nil {
			return err
		}
		if !found {
			return swNotFound("The asset %s was not found.", id)
		}
		var links int
		if err := tx.QueryRow("SELECT count(*) FROM aws_sitewise_links WHERE child=? OR parent=?", r.ARN, r.ARN).Scan(&links); err != nil {
			return err
		}
		if links > 0 {
			return swConflict(r.ID, r.ARN, "Disassociate asset %s from its parent and children first.", id)
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(map[string]any{"assetStatus": map[string]any{"state": "DELETING"}})
}

// swLinkInput reads the parent asset, hierarchy and child asset of an
// association request and authorizes the parent asset.
func (q *request) swLinkInput() (string, string, string, error) {
	parent, _ := q.input["assetId"].(string)
	hierarchy, _ := q.input["hierarchyId"].(string)
	child, _ := q.input["childAssetId"].(string)
	for member, id := range map[string]string{"assetId": parent, "hierarchyId": hierarchy, "childAssetId": child} {
		if err := swCheckID(member, id); err != nil {
			return "", "", "", err
		}
	}
	return parent, hierarchy, child, q.authorize(q.swARN("asset", parent))
}

func swAssociateAssets(q *request) (map[string]any, error) {
	parentID, hierarchyID, childID, err := q.swLinkInput()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		parent, found, err := q.swRow(tx, "asset", parentID)
		if err != nil || !found {
			if err == nil {
				err = swNotFound("The asset %s was not found.", parentID)
			}
			return err
		}
		child, found, err := q.swRow(tx, "asset", childID)
		if err != nil || !found {
			if err == nil {
				err = swNotFound("The asset %s was not found.", childID)
			}
			return err
		}
		pa, pm, err := q.swAssetWithModel(tx, parent)
		if err != nil {
			return err
		}
		ca, err := swAssetOf(child)
		if err != nil {
			return err
		}
		for _, x := range []struct {
			r row
			a swAsset
		}{{parent, pa}, {child, ca}} {
			if s := x.a.state(q.now()); s != "ACTIVE" {
				return swConflict(x.r.ID, x.r.ARN, "Asset %s is %s; it must be ACTIVE.", x.r.ID, s)
			}
		}
		h, ok := pm.hierarchy(hierarchyID)
		if !ok {
			return swInvalid("Hierarchy %s is not defined by the parent asset's model.", hierarchyID)
		}
		if ca.Model != h.Child {
			return swInvalid("Hierarchy %s accepts assets of asset model %s.", hierarchyID, h.Child)
		}
		var current, currentHierarchy string
		err = tx.QueryRow("SELECT parent, hierarchy FROM aws_sitewise_links WHERE child=?", child.ARN).Scan(&current, &currentHierarchy)
		switch {
		case err == nil && current == parent.ARN && currentHierarchy == hierarchyID:
			return swExists(child.ID, child.ARN, "Asset %s is already associated through hierarchy %s.", childID, hierarchyID)
		case err == nil:
			return swInvalid("Asset %s already has a parent asset.", childID)
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		// The child must not be the parent or one of its ancestors.
		for at := parent.ARN; ; {
			if at == child.ARN {
				return swInvalid("Associating asset %s under %s would create a cycle.", childID, parentID)
			}
			err := tx.QueryRow("SELECT parent FROM aws_sitewise_links WHERE child=?", at).Scan(&at)
			if errors.Is(err, sql.ErrNoRows) {
				break
			}
			if err != nil {
				return err
			}
		}
		var children int
		if err := tx.QueryRow("SELECT count(*) FROM aws_sitewise_links WHERE parent=?", parent.ARN).Scan(&children); err != nil {
			return err
		}
		if children >= swMaxChildren {
			return swLimit("A parent asset has at most %d child assets.", swMaxChildren)
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_sitewise_links(child,parent,hierarchy,seq) VALUES(?,?,?,?)", child.ARN, parent.ARN, hierarchyID, seq))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func swDisassociateAssets(q *request) (map[string]any, error) {
	parentID, hierarchyID, childID, err := q.swLinkInput()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		parentARN, childARN := q.swARN("asset", parentID), q.swARN("asset", childID)
		for id, arn := range map[string]string{parentID: parentARN, childID: childARN} {
			if _, found, err := findARNRow(tx, arn); err != nil || !found {
				if err == nil {
					err = swNotFound("The asset %s was not found.", id)
				}
				return err
			}
		}
		result, err := tx.Exec("DELETE FROM aws_sitewise_links WHERE child=? AND parent=? AND hierarchy=?", childARN, parentARN, hierarchyID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			if err == nil {
				err = swNotFound("Asset %s is not associated to %s through hierarchy %s.", childID, parentID, hierarchyID)
			}
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// swListAssociatedAssets lists the children of an asset (CHILD, the default)
// or its parent (PARENT), optionally through one hierarchy.
func swListAssociatedAssets(q *request) (map[string]any, error) {
	direction, _ := q.input["traversalDirection"].(string)
	if direction == "" {
		direction = "CHILD"
	}
	hierarchy, byHierarchy := q.input["hierarchyId"].(string)
	if byHierarchy {
		if err := swCheckID("hierarchyId", hierarchy); err != nil {
			return nil, err
		}
	}
	limit, after, err := q.swListPage("associated")
	if err != nil {
		return nil, err
	}
	id, _ := q.input["assetId"].(string)
	if err := swCheckID("assetId", id); err != nil {
		return nil, err
	}
	if err := q.authorize(q.swARN("asset", id)); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err = q.swRead(func(tx *sql.Tx) error {
		r, found, err := q.swRow(tx, "asset", id)
		if err != nil || !found {
			if err == nil {
				err = swNotFound("The asset %s was not found.", id)
			}
			return err
		}
		_, m, err := q.swAssetWithModel(tx, r)
		if err != nil {
			return err
		}
		if _, ok := m.hierarchy(hierarchy); byHierarchy && direction == "CHILD" && !ok {
			return swInvalid("Hierarchy %s is not defined by the asset's model.", hierarchy)
		}
		query := "SELECT child, seq FROM aws_sitewise_links WHERE parent=? AND (?='' OR hierarchy=?) AND seq>? ORDER BY seq"
		if direction == "PARENT" {
			query = "SELECT parent, seq FROM aws_sitewise_links WHERE child=? AND (?='' OR hierarchy=?) AND seq>? ORDER BY seq"
		}
		rows, err := tx.Query(query, r.ARN, hierarchy, hierarchy, after)
		if err != nil {
			return err
		}
		type link struct {
			arn string
			seq int64
		}
		var links []link
		for rows.Next() {
			var l link
			if err := rows.Scan(&l.arn, &l.seq); err != nil {
				rows.Close()
				return err
			}
			links = append(links, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		items := []any{}
		for i, l := range links {
			if len(items) == limit {
				out["nextToken"] = pageToken(q.op.Name, q.region, "associated", links[i-1].seq)
				break
			}
			other, found, err := findARNRow(tx, l.arn)
			if err != nil {
				return err
			}
			if !found {
				return errors.New("stored AWS IoT SiteWise association names a missing asset")
			}
			oa, om, err := q.swAssetWithModel(tx, other)
			if err != nil {
				return err
			}
			items = append(items, q.swAssetSummary(other, oa, om))
		}
		out["assetSummaries"] = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(out)
}
