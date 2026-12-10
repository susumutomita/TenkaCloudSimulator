package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// Amazon Application Recovery Controller routing control keeps its own state
// in four SQLite tables. The control plane (route53-recovery-control-config)
// owns clusters (the generic catalog rows), control panels, routing controls
// and safety rules; the data plane (route53-recovery-cluster) reads and
// changes the routing control states under the safety rules.
const (
	arcConfigModel  = "route53-recovery-control-config"
	arcClusterModel = "route53-recovery-cluster"

	// Documented quotas of "Quotas for routing control" in the ARC developer guide.
	arcPanelsPerCluster   = 50
	arcControlsPerPanel   = 100
	arcControlsPerCluster = 300
	arcRulesPerPanel      = 20
	arcStatesPerCall      = 10
	arcClustersPerAccount = 2

	// Simulator bounds the official model leaves open.
	arcMaxWaitMs = 24 * 3600 * 1000
	// The data plane documents a default of 500 for ListRoutingControls MaxResults;
	// the control plane documents none, so the simulator uses 100.
	arcDefaultPage     = 100
	arcDataDefaultPage = 500
	arcMaxPage         = 1000
)

const arcSchema = `
CREATE TABLE IF NOT EXISTS aws_arc_control_panels(
 arn TEXT PRIMARY KEY, id TEXT NOT NULL UNIQUE, cluster_arn TEXT NOT NULL, name TEXT NOT NULL,
 is_default INTEGER NOT NULL CHECK(is_default IN (0,1)), tags TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE);
CREATE UNIQUE INDEX IF NOT EXISTS aws_arc_default_panel ON aws_arc_control_panels(cluster_arn) WHERE is_default=1;
CREATE TABLE IF NOT EXISTS aws_arc_routing_controls(
 arn TEXT PRIMARY KEY, id TEXT NOT NULL UNIQUE,
 panel_arn TEXT NOT NULL REFERENCES aws_arc_control_panels(arn),
 name TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('On','Off')), seq INTEGER NOT NULL UNIQUE);
CREATE INDEX IF NOT EXISTS aws_arc_controls_panel ON aws_arc_routing_controls(panel_arn);
CREATE TABLE IF NOT EXISTS aws_arc_safety_rules(
 arn TEXT PRIMARY KEY, id TEXT NOT NULL UNIQUE,
 panel_arn TEXT NOT NULL REFERENCES aws_arc_control_panels(arn),
 kind TEXT NOT NULL CHECK(kind IN ('ASSERTION','GATING')), name TEXT NOT NULL,
 rule_type TEXT NOT NULL CHECK(rule_type IN ('ATLEAST','AND','OR')),
 threshold INTEGER NOT NULL CHECK(threshold>=0), inverted INTEGER NOT NULL CHECK(inverted IN (0,1)),
 wait_ms INTEGER NOT NULL CHECK(wait_ms>=0), last_change_ms INTEGER,
 tags TEXT NOT NULL, seq INTEGER NOT NULL UNIQUE, UNIQUE(panel_arn, name));
CREATE TABLE IF NOT EXISTS aws_arc_rule_controls(
 rule_arn TEXT NOT NULL REFERENCES aws_arc_safety_rules(arn) ON DELETE CASCADE,
 role TEXT NOT NULL CHECK(role IN ('asserted','gating','target')),
 control_arn TEXT NOT NULL REFERENCES aws_arc_routing_controls(arn),
 ordinal INTEGER NOT NULL, PRIMARY KEY(rule_arn, role, control_arn));
CREATE INDEX IF NOT EXISTS aws_arc_rule_controls_control ON aws_arc_rule_controls(control_arn);`

func (q *request) arcModel() bool {
	return q.b.spec.Model == arcConfigModel || q.b.spec.Model == arcClusterModel
}

// Identifiers are documented only by the ARN pattern ^[A-Za-z0-9:.\\/_-]*$ and by
// example ARNs of other lengths than the ones the simulator generates, so any
// alphanumeric identifier is syntactically valid and is then looked up.
var arcARN = regexp.MustCompile(`^arn:aws:route53-recovery-control::[0-9]{12}:(?:cluster/([A-Za-z0-9-]{1,64})|controlpanel/([A-Za-z0-9]{1,64})(?:/(routingcontrol|safetyrule)/([A-Za-z0-9]{1,64}))?)$`)

// arcRef is the syntactic form of one routing control ARN.
type arcRef struct {
	kind    string // cluster, controlpanel, routingcontrol or safetyrule
	panelID string
}

func arcParse(arn string) (arcRef, bool) {
	m := arcARN.FindStringSubmatch(arn)
	switch {
	case m == nil:
		return arcRef{}, false
	case m[1] != "":
		return arcRef{kind: "cluster"}, true
	case m[3] != "":
		return arcRef{kind: m[3], panelID: m[2]}, true
	}
	return arcRef{kind: "controlpanel", panelID: m[2]}, true
}

// arcExpect parses an ARN member and refuses one of another resource type.
func arcExpect(member, arn, kind string) error {
	if ref, ok := arcParse(arn); !ok || ref.kind != kind {
		return invalid("%s must be a %s ARN of the form arn:aws:route53-recovery-control::<account>:...", member, kind)
	}
	return nil
}

type arcPanel struct {
	ARN, ID, ClusterARN, Name string
	Default                   bool
	Tags                      map[string]string
	Seq                       int64
}

type arcControl struct {
	ARN, PanelARN, Name, State string
	Seq                        int64
}

type arcRule struct {
	ARN, PanelARN, Kind, Name, Type string
	Threshold, WaitMs               int64
	Inverted                        bool
	LastChange                      sql.NullInt64
	Tags                            map[string]string
	Seq                             int64
	Asserted, Gating, Targets       []string
}

const arcPanelColumns = "arn,id,cluster_arn,name,is_default,tags,seq"

func arcScanPanel(s scanner) (arcPanel, error) {
	var p arcPanel
	var tags string
	var def int
	if err := s.Scan(&p.ARN, &p.ID, &p.ClusterARN, &p.Name, &def, &tags, &p.Seq); err != nil {
		return p, err
	}
	p.Default = def == 1
	return p, arcDecodeTags(tags, &p.Tags)
}

const arcRuleColumns = "arn,panel_arn,kind,name,rule_type,threshold,inverted,wait_ms,last_change_ms,tags,seq"

func arcScanRule(db querier, s scanner) (arcRule, error) {
	var r arcRule
	var tags string
	var inverted int
	if err := s.Scan(&r.ARN, &r.PanelARN, &r.Kind, &r.Name, &r.Type, &r.Threshold, &inverted, &r.WaitMs, &r.LastChange, &tags, &r.Seq); err != nil {
		return r, err
	}
	r.Inverted = inverted == 1
	if err := arcDecodeTags(tags, &r.Tags); err != nil {
		return r, err
	}
	rows, err := db.Query("SELECT role,control_arn FROM aws_arc_rule_controls WHERE rule_arn=? ORDER BY ordinal", r.ARN)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	for rows.Next() {
		var role, arn string
		if err := rows.Scan(&role, &arn); err != nil {
			return r, err
		}
		switch role {
		case "asserted":
			r.Asserted = append(r.Asserted, arn)
		case "gating":
			r.Gating = append(r.Gating, arn)
		default:
			r.Targets = append(r.Targets, arn)
		}
	}
	return r, rows.Err()
}

func arcDecodeTags(text string, into *map[string]string) error {
	if err := jsonUnmarshalStrict(text, into); err != nil || *into == nil {
		return errors.New("route 53 ARC tags are corrupt; preserved for explicit repair")
	}
	return nil
}

func arcPanelByARN(db querier, arn string) (arcPanel, error) {
	return arcScanPanel(db.QueryRow("SELECT "+arcPanelColumns+" FROM aws_arc_control_panels WHERE arn=?", arn))
}

func arcRuleByARN(db querier, arn string) (arcRule, error) {
	return arcScanRule(db, db.QueryRow("SELECT "+arcRuleColumns+" FROM aws_arc_safety_rules WHERE arn=?", arn))
}

func arcControlByARN(db querier, arn string) (arcControl, error) {
	var c arcControl
	err := db.QueryRow("SELECT arn,panel_arn,name,state,seq FROM aws_arc_routing_controls WHERE arn=?", arn).Scan(&c.ARN, &c.PanelARN, &c.Name, &c.State, &c.Seq)
	return c, err
}

func (q *request) arcARNOf(kind string, panelID, id string) string {
	base := "arn:aws:route53-recovery-control::" + q.e.cfg.Account + ":"
	switch kind {
	case "controlpanel":
		return base + "controlpanel/" + id
	}
	return base + "controlpanel/" + panelID + "/" + kind + "/" + id
}

// arcNotFound is a modeled missing-resource error. The data plane also names
// the missing resource in the members its exception requires.
func arcNotFound(kind, arn string) error {
	return &arcResourceError{cause: &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist.", kind, arn)},
		extra: map[string]string{"resourceId": arn, "resourceType": kind}}
}

func arcConflict(kind, arn, format string, args ...any) error {
	return &arcResourceError{cause: &fault{kind: "conflict", message: fmt.Sprintf(format, args...)},
		extra: map[string]string{"resourceId": arn, "resourceType": kind}}
}

// arcResourceError carries the identifiers the data plane exceptions require.
type arcResourceError struct {
	cause *fault
	extra map[string]string
}

func (e *arcResourceError) Error() string { return e.cause.message }
func (e *arcResourceError) Unwrap() error { return e.cause }

// arcCluster reads a live cluster of the control plane by ARN.
func (q *request) arcClusterRow(db querier, arn string) (row, error) {
	r, err := findARN(db, arcConfigModel, arn)
	if err == nil && (r.Kind != "cluster" || r.Region != q.region) {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, arcNotFound("cluster", arn)
	}
	return r, err
}

// arcClusterCreated gives a new cluster its default control panel in the
// cluster's own transaction.
func (q *request) arcClusterCreated(tx *sql.Tx, cluster row) error {
	id, err := newID("hex:32", "")
	if err != nil {
		return err
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_arc_control_panels("+arcPanelColumns+") VALUES(?,?,?,?,1,'{}',?)",
		q.arcARNOf("controlpanel", "", id), id, cluster.ARN, "DefaultControlPanel", seq))
}

// arcClusterDeleting refuses to delete a cluster that still hosts routing
// controls, safety rules or a control panel the caller made, then removes the
// default control panel with the cluster.
func (q *request) arcClusterDeleting(tx *sql.Tx, cluster row) error {
	var others, controls, rules int
	if err := tx.QueryRow(`SELECT
		(SELECT count(*) FROM aws_arc_control_panels WHERE cluster_arn=? AND is_default=0),
		(SELECT count(*) FROM aws_arc_routing_controls WHERE panel_arn IN (SELECT arn FROM aws_arc_control_panels WHERE cluster_arn=?)),
		(SELECT count(*) FROM aws_arc_safety_rules WHERE panel_arn IN (SELECT arn FROM aws_arc_control_panels WHERE cluster_arn=?))`,
		cluster.ARN, cluster.ARN, cluster.ARN).Scan(&others, &controls, &rules); err != nil {
		return err
	}
	if others+controls+rules > 0 {
		return &fault{kind: "dependents", message: "The cluster still hosts control panels, routing controls or safety rules; delete them first."}
	}
	_, err := tx.Exec("DELETE FROM aws_arc_control_panels WHERE cluster_arn=? AND is_default=1", cluster.ARN)
	return err
}

// arcPaging validates MaxResults and NextToken for one list. The token binds
// the operation and the filter scope and continues after the last sequence.
func (q *request) arcPaging(scope string) (int, int64, error) {
	limit := arcDefaultPage
	if q.b.spec.Model == arcClusterModel {
		limit = arcDataDefaultPage
	}
	if v, ok := q.input["MaxResults"]; ok {
		n, _ := Number(v)
		if n < 1 || n > arcMaxPage {
			return 0, 0, invalid("MaxResults must be between 1 and %d.", arcMaxPage)
		}
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return 0, 0, &fault{kind: "token", message: "The NextToken is not valid for this request."}
		}
	}
	return limit, after, nil
}

func (q *request) arcNextToken(scope string, last int64) string {
	return pageToken(q.op.Name, q.region, scope, last)
}

// arcControlPlane serves the control panel, routing control, safety rule and
// tag operations of route53-recovery-control-config.
func (q *request) arcControlPlane() (map[string]any, error) {
	switch q.op.Name {
	case "CreateControlPanel":
		return q.arcCreatePanel()
	case "DescribeControlPanel":
		return q.arcDescribePanel()
	case "ListControlPanels":
		return q.arcListPanels()
	case "UpdateControlPanel":
		return q.arcUpdatePanel()
	case "DeleteControlPanel":
		return q.arcDeletePanel()
	case "CreateRoutingControl":
		return q.arcCreateControl()
	case "DescribeRoutingControl":
		return q.arcDescribeControl()
	case "ListRoutingControls":
		return q.arcListControls()
	case "UpdateRoutingControl":
		return q.arcUpdateControl()
	case "DeleteRoutingControl":
		return q.arcDeleteControl()
	case "CreateSafetyRule":
		return q.arcCreateRule()
	case "DescribeSafetyRule":
		return q.arcDescribeRule()
	case "ListSafetyRules":
		return q.arcListRules()
	case "UpdateSafetyRule":
		return q.arcUpdateRule()
	case "DeleteSafetyRule":
		return q.arcDeleteRule()
	default: // TagResource, UntagResource and ListTagsForResource
		return q.arcTags()
	}
}

// arcReplay returns the resource a client token already created, or refuses
// reuse of the token for a different request.
func (q *request) arcReplay(tx *sql.Tx) (string, bool, error) {
	token, _ := q.input["ClientToken"].(string)
	if token == "" {
		return "", false, nil
	}
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		arcConfigModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if previous != fingerprint(q.input, "ClientToken") {
		return "", false, &fault{kind: "mismatch", message: "The client token was already used with different parameters."}
	}
	return arn, true, nil
}

func (q *request) arcRemember(tx *sql.Tx, arn string) error {
	token, _ := q.input["ClientToken"].(string)
	if token == "" {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var rows int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
		return err
	}
	if rows >= maxIdempotencyRows {
		return &fault{kind: "limit", message: "The simulator client-token budget is exhausted."}
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
		arcConfigModel, q.region, q.op.Name, token, fingerprint(q.input, "ClientToken"), arn, q.now().Unix()))
}

func (q *request) arcTagMap(member string) (map[string]string, error) {
	tags := map[string]string{}
	if raw, ok := q.input[member].(map[string]any); ok {
		for k, v := range raw {
			tags[k], _ = v.(string)
		}
	}
	if len(tags) > maxTagsPerResource {
		return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	return tags, nil
}

func arcASCII(name string) bool {
	for _, r := range name {
		if r > 126 {
			return false
		}
	}
	return true
}

// ----- control panels -----

func (q *request) arcPanelDocument(db querier, p arcPanel) (map[string]any, error) {
	var count int
	if err := db.QueryRow("SELECT count(*) FROM aws_arc_routing_controls WHERE panel_arn=?", p.ARN).Scan(&count); err != nil {
		return nil, err
	}
	return map[string]any{"ClusterArn": p.ClusterARN, "ControlPanelArn": p.ARN, "DefaultControlPanel": p.Default,
		"Name": p.Name, "RoutingControlCount": count, "Status": "DEPLOYED", "Owner": q.e.cfg.Account}, nil
}

func (q *request) arcCreatePanel() (map[string]any, error) {
	clusterARN, _ := q.input["ClusterArn"].(string)
	name, _ := q.input["ControlPanelName"].(string)
	if err := arcExpect("ClusterArn", clusterARN, "cluster"); err != nil {
		return nil, err
	}
	if !arcASCII(name) {
		return nil, invalid("Only ASCII characters are supported for control panel names.")
	}
	tags, err := q.arcTagMap("Tags")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(clusterARN); err != nil {
		return nil, err
	}
	id, err := newID("hex:32", "")
	if err != nil {
		return nil, err
	}
	arn := q.arcARNOf("controlpanel", "", id)
	if len(tags) > 0 {
		if err := q.authorizeAction(arcConfigModel+":TagResource", arn); err != nil {
			return nil, err
		}
	}
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.arcReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			p, err := arcPanelByARN(tx, previous)
			if errors.Is(err, sql.ErrNoRows) {
				return &fault{kind: "conflict", message: "The resource created with this client token no longer exists."}
			}
			if err != nil {
				return err
			}
			doc, err := q.arcPanelDocument(tx, p)
			result = map[string]any{"ControlPanel": doc}
			return err
		}
		if _, err := q.arcClusterRow(tx, clusterARN); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_arc_control_panels WHERE cluster_arn=?", clusterARN).Scan(&count); err != nil {
			return err
		}
		if count >= arcPanelsPerCluster {
			return &fault{kind: "limit", message: fmt.Sprintf("A cluster holds at most %d control panels.", arcPanelsPerCluster)}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_arc_control_panels("+arcPanelColumns+") VALUES(?,?,?,?,0,?,?)", arn, id, clusterARN, name, jsonMarshalTags(tags), seq)); err != nil {
			return err
		}
		if err := q.arcRemember(tx, arn); err != nil {
			return err
		}
		doc, err := q.arcPanelDocument(tx, arcPanel{ARN: arn, ClusterARN: clusterARN, Name: name})
		result = map[string]any{"ControlPanel": doc}
		return err
	})
	return result, err
}

// arcLookupPanel authorizes the ARN as supplied, then reads the panel.
func (q *request) arcLookupPanel(member string) (arcPanel, error) {
	arn, _ := q.input[member].(string)
	if err := arcExpect(member, arn, "controlpanel"); err != nil {
		return arcPanel{}, err
	}
	if err := q.authorize(arn); err != nil {
		return arcPanel{}, err
	}
	p, err := arcPanelByARN(q.e.store.db, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return p, arcNotFound("control panel", arn)
	}
	return p, err
}

func (q *request) arcDescribePanel() (map[string]any, error) {
	p, err := q.arcLookupPanel("ControlPanelArn")
	if err != nil {
		return nil, err
	}
	doc, err := q.arcPanelDocument(q.e.store.db, p)
	return map[string]any{"ControlPanel": doc}, err
}

func (q *request) arcListPanels() (map[string]any, error) {
	cluster, filtered := q.input["ClusterArn"].(string)
	if filtered {
		if err := arcExpect("ClusterArn", cluster, "cluster"); err != nil {
			return nil, err
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, after, err := q.arcPaging(cluster)
	if err != nil {
		return nil, err
	}
	if filtered {
		if _, err := q.arcClusterRow(q.e.store.db, cluster); err != nil {
			return nil, err
		}
	}
	rows, err := q.e.store.db.Query("SELECT "+arcPanelColumns+" FROM aws_arc_control_panels WHERE seq>? AND (?='' OR cluster_arn=?) ORDER BY seq LIMIT ?",
		after, cluster, cluster, limit+1)
	if err != nil {
		return nil, err
	}
	var panels []arcPanel
	for rows.Next() {
		p, err := arcScanPanel(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		panels = append(panels, p)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(panels) > limit {
		panels = panels[:limit]
		out["NextToken"] = q.arcNextToken(cluster, panels[limit-1].Seq)
	}
	docs := []any{}
	for _, p := range panels {
		doc, err := q.arcPanelDocument(q.e.store.db, p)
		if err != nil {
			return nil, err
		}
		docs = append(docs, doc)
	}
	out["ControlPanels"] = docs
	return out, nil
}

func (q *request) arcUpdatePanel() (map[string]any, error) {
	name, _ := q.input["ControlPanelName"].(string)
	if !arcASCII(name) {
		return nil, invalid("Only ASCII characters are supported for control panel names.")
	}
	p, err := q.arcLookupPanel("ControlPanelArn")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if err := exactlyOne(tx.Exec("UPDATE aws_arc_control_panels SET name=? WHERE arn=?", name, p.ARN)); err != nil {
			return err
		}
		p.Name = name
		doc, err := q.arcPanelDocument(tx, p)
		result = map[string]any{"ControlPanel": doc}
		return err
	})
	return result, err
}

func (q *request) arcDeletePanel() (map[string]any, error) {
	p, err := q.arcLookupPanel("ControlPanelArn")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := arcPanelByARN(tx, p.ARN)
		if errors.Is(err, sql.ErrNoRows) {
			return arcNotFound("control panel", p.ARN)
		}
		if err != nil {
			return err
		}
		if current.Default {
			return arcConflict("control panel", p.ARN, "The default control panel is deleted with its cluster.")
		}
		var controls, rules int
		if err := tx.QueryRow("SELECT (SELECT count(*) FROM aws_arc_routing_controls WHERE panel_arn=?),(SELECT count(*) FROM aws_arc_safety_rules WHERE panel_arn=?)", p.ARN, p.ARN).Scan(&controls, &rules); err != nil {
			return err
		}
		if controls+rules > 0 {
			return &fault{kind: "dependents", message: "The control panel still holds routing controls or safety rules; delete them first."}
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_arc_control_panels WHERE arn=?", p.ARN))
	})
	return map[string]any{}, err
}

// ----- routing controls -----

func (q *request) arcControlDocument(c arcControl) map[string]any {
	return map[string]any{"ControlPanelArn": c.PanelARN, "Name": c.Name, "RoutingControlArn": c.ARN, "Status": "DEPLOYED", "Owner": q.e.cfg.Account}
}

func (q *request) arcCreateControl() (map[string]any, error) {
	clusterARN, _ := q.input["ClusterArn"].(string)
	panelARN, panelGiven := q.input["ControlPanelArn"].(string)
	name, _ := q.input["RoutingControlName"].(string)
	if err := arcExpect("ClusterArn", clusterARN, "cluster"); err != nil {
		return nil, err
	}
	if panelGiven {
		if err := arcExpect("ControlPanelArn", panelARN, "controlpanel"); err != nil {
			return nil, err
		}
	}
	if err := q.authorize(clusterARN); err != nil {
		return nil, err
	}
	id, err := newID("hex:32", "")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.arcReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			c, err := arcControlByARN(tx, previous)
			if errors.Is(err, sql.ErrNoRows) {
				return &fault{kind: "conflict", message: "The resource created with this client token no longer exists."}
			}
			result = map[string]any{"RoutingControl": q.arcControlDocument(c)}
			return err
		}
		if _, err := q.arcClusterRow(tx, clusterARN); err != nil {
			return err
		}
		var panel arcPanel
		var err error
		if panelGiven {
			panel, err = arcPanelByARN(tx, panelARN)
			if errors.Is(err, sql.ErrNoRows) {
				return arcNotFound("control panel", panelARN)
			}
			if err == nil && panel.ClusterARN != clusterARN {
				return invalid("The control panel is not in the cluster.")
			}
		} else {
			panel, err = arcScanPanel(tx.QueryRow("SELECT "+arcPanelColumns+" FROM aws_arc_control_panels WHERE cluster_arn=? AND is_default=1", clusterARN))
			if errors.Is(err, sql.ErrNoRows) {
				return invalid("The cluster has no default control panel (it was created before control panels existed); name ControlPanelArn.")
			}
		}
		if err != nil {
			return err
		}
		var inPanel, inCluster int
		if err := tx.QueryRow(`SELECT (SELECT count(*) FROM aws_arc_routing_controls WHERE panel_arn=?),
			(SELECT count(*) FROM aws_arc_routing_controls WHERE panel_arn IN (SELECT arn FROM aws_arc_control_panels WHERE cluster_arn=?))`,
			panel.ARN, clusterARN).Scan(&inPanel, &inCluster); err != nil {
			return err
		}
		if inPanel >= arcControlsPerPanel || inCluster >= arcControlsPerCluster {
			return &fault{kind: "limit", message: fmt.Sprintf("A control panel holds at most %d and a cluster at most %d routing controls.", arcControlsPerPanel, arcControlsPerCluster)}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		c := arcControl{ARN: q.arcARNOf("routingcontrol", panel.ID, id), PanelARN: panel.ARN, Name: name, State: "Off", Seq: seq}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_arc_routing_controls(arn,id,panel_arn,name,state,seq) VALUES(?,?,?,?,?,?)", c.ARN, id, c.PanelARN, c.Name, c.State, c.Seq)); err != nil {
			return err
		}
		if err := q.arcRemember(tx, c.ARN); err != nil {
			return err
		}
		result = map[string]any{"RoutingControl": q.arcControlDocument(c)}
		return nil
	})
	return result, err
}

func (q *request) arcLookupControl(member string) (arcControl, error) {
	arn, _ := q.input[member].(string)
	if err := arcExpect(member, arn, "routingcontrol"); err != nil {
		return arcControl{}, err
	}
	if err := q.authorize(arn); err != nil {
		return arcControl{}, err
	}
	c, err := arcControlByARN(q.e.store.db, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return c, arcNotFound("routing control", arn)
	}
	return c, err
}

func (q *request) arcDescribeControl() (map[string]any, error) {
	c, err := q.arcLookupControl("RoutingControlArn")
	if err != nil {
		return nil, err
	}
	return map[string]any{"RoutingControl": q.arcControlDocument(c)}, nil
}

func (q *request) arcListControls() (map[string]any, error) {
	panelARN, _ := q.input["ControlPanelArn"].(string)
	if err := arcExpect("ControlPanelArn", panelARN, "controlpanel"); err != nil {
		return nil, err
	}
	if err := q.authorize(panelARN); err != nil {
		return nil, err
	}
	limit, after, err := q.arcPaging(panelARN)
	if err != nil {
		return nil, err
	}
	if _, err := arcPanelByARN(q.e.store.db, panelARN); errors.Is(err, sql.ErrNoRows) {
		return nil, arcNotFound("control panel", panelARN)
	} else if err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.Query("SELECT arn,panel_arn,name,state,seq FROM aws_arc_routing_controls WHERE panel_arn=? AND seq>? ORDER BY seq LIMIT ?", panelARN, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var controls []arcControl
	for rows.Next() {
		var c arcControl
		if err := rows.Scan(&c.ARN, &c.PanelARN, &c.Name, &c.State, &c.Seq); err != nil {
			return nil, err
		}
		controls = append(controls, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(controls) > limit {
		controls = controls[:limit]
		out["NextToken"] = q.arcNextToken(panelARN, controls[limit-1].Seq)
	}
	docs := []any{}
	for _, c := range controls {
		docs = append(docs, q.arcControlDocument(c))
	}
	out["RoutingControls"] = docs
	return out, nil
}

func (q *request) arcUpdateControl() (map[string]any, error) {
	c, err := q.arcLookupControl("RoutingControlArn")
	if err != nil {
		return nil, err
	}
	name, _ := q.input["RoutingControlName"].(string)
	err = q.commit(func(tx *sql.Tx) error {
		return exactlyOne(tx.Exec("UPDATE aws_arc_routing_controls SET name=? WHERE arn=?", name, c.ARN))
	})
	c.Name = name
	return map[string]any{"RoutingControl": q.arcControlDocument(c)}, err
}

func (q *request) arcDeleteControl() (map[string]any, error) {
	c, err := q.arcLookupControl("RoutingControlArn")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		var rule sql.NullString
		err := tx.QueryRow("SELECT rule_arn FROM aws_arc_rule_controls WHERE control_arn=? LIMIT 1", c.ARN).Scan(&rule)
		if err == nil {
			return arcConflict("routing control", c.ARN, "The routing control is used by safety rule %s; delete the rule first.", rule.String)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_arc_routing_controls WHERE arn=?", c.ARN))
	})
	return map[string]any{}, err
}

// ----- tags (control panels and safety rules; clusters stay generic) -----

func (q *request) arcTags() (map[string]any, error) {
	arn, _ := q.input["ResourceArn"].(string)
	ref, ok := arcParse(arn)
	if !ok {
		return nil, invalid("ResourceArn must be a cluster, control panel or safety rule ARN.")
	}
	if ref.kind == "cluster" {
		switch q.op.Kind {
		case Tag, Untag:
			return q.tag()
		}
		return q.listTags()
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if ref.kind == "routingcontrol" {
		return nil, invalid("Routing controls cannot be tagged.")
	}
	table, label := "aws_arc_control_panels", "control panel"
	if ref.kind == "safetyrule" {
		table, label = "aws_arc_safety_rules", "safety rule"
	}
	read := func(db querier) (map[string]string, error) {
		var raw string
		if err := db.QueryRow("SELECT tags FROM "+table+" WHERE arn=?", arn).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
			return nil, arcNotFound(label, arn)
		} else if err != nil {
			return nil, err
		}
		var tags map[string]string
		return tags, arcDecodeTags(raw, &tags)
	}
	if q.op.Kind == ListTags {
		tags, err := read(q.e.store.db)
		return map[string]any{"Tags": tags}, err
	}
	var add map[string]string
	if q.op.Kind == Tag {
		var err error
		if add, err = q.arcTagMap("Tags"); err != nil {
			return nil, err
		}
	}
	// The stored map is read and rewritten in one transaction so concurrent
	// tag changes cannot overwrite each other.
	err := q.commit(func(tx *sql.Tx) error {
		tags, err := read(tx)
		if err != nil {
			return err
		}
		if q.op.Kind == Tag {
			for k, v := range add {
				tags[k] = v
			}
		} else {
			keys, _ := q.input["TagKeys"].([]any)
			for _, k := range keys {
				delete(tags, k.(string))
			}
		}
		if len(tags) > maxTagsPerResource {
			return &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
		}
		return exactlyOne(tx.Exec("UPDATE "+table+" SET tags=? WHERE arn=?", jsonMarshalTags(tags), arn))
	})
	return map[string]any{}, err
}

func jsonUnmarshalStrict(text string, into any) error { return json.Unmarshal([]byte(text), into) }

// jsonMarshalTags encodes a string map, which cannot fail to marshal.
func jsonMarshalTags(tags map[string]string) string {
	raw, _ := json.Marshal(tags)
	return string(raw)
}
