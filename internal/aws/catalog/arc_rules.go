package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
)

func (q *request) arcRuleDocument(r arcRule) map[string]any {
	doc := map[string]any{
		"ControlPanelArn": r.PanelARN, "Name": r.Name, "SafetyRuleArn": r.ARN, "Status": "DEPLOYED",
		"WaitPeriodMs": r.WaitMs, "Owner": q.e.cfg.Account,
		"RuleConfig": map[string]any{"Type": r.Type, "Threshold": r.Threshold, "Inverted": r.Inverted},
	}
	if r.Kind == "ASSERTION" {
		doc["AssertedControls"] = arcList(r.Asserted)
	} else {
		doc["GatingControls"] = arcList(r.Gating)
		doc["TargetControls"] = arcList(r.Targets)
	}
	return doc
}

func arcList(values []string) []any {
	out := make([]any, 0, len(values))
	for _, v := range values {
		out = append(out, v)
	}
	return out
}

// arcRuleOutput is the CreateSafetyRule, DescribeSafetyRule and
// UpdateSafetyRule response: the member named for the rule's type.
func (q *request) arcRuleOutput(r arcRule) map[string]any {
	if r.Kind == "ASSERTION" {
		return map[string]any{"AssertionRule": q.arcRuleDocument(r)}
	}
	return map[string]any{"GatingRule": q.arcRuleDocument(r)}
}

// arcControlList reads a list of routing control ARNs that must be distinct.
func arcControlList(spec map[string]any, member string) ([]string, error) {
	raw, _ := spec[member].([]any)
	if len(raw) == 0 {
		return nil, invalid("%s must name at least one routing control.", member)
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		arn, _ := v.(string)
		if err := arcExpect(member, arn, "routingcontrol"); err != nil {
			return nil, err
		}
		if seen[arn] {
			return nil, invalid("%s names %s more than once.", member, arn)
		}
		seen[arn] = true
		out = append(out, arn)
	}
	return out, nil
}

func arcWait(spec map[string]any) (int64, error) {
	n, _ := Number(spec["WaitPeriodMs"])
	if n < 0 || n > arcMaxWaitMs {
		return 0, invalid("WaitPeriodMs must be between 0 and %d.", arcMaxWaitMs)
	}
	return int64(n), nil
}

func (q *request) arcCreateRule() (map[string]any, error) {
	assertion, hasAssertion := q.input["AssertionRule"].(map[string]any)
	gating, hasGating := q.input["GatingRule"].(map[string]any)
	if hasAssertion == hasGating {
		return nil, invalid("Exactly one of AssertionRule and GatingRule is required.")
	}
	rule := arcRule{Kind: "ASSERTION"}
	spec := assertion
	if hasGating {
		rule.Kind, spec = "GATING", gating
	}
	panelARN, _ := spec["ControlPanelArn"].(string)
	rule.PanelARN = panelARN
	rule.Name, _ = spec["Name"].(string)
	if err := arcExpect("ControlPanelArn", panelARN, "controlpanel"); err != nil {
		return nil, err
	}
	config, _ := spec["RuleConfig"].(map[string]any)
	rule.Type, _ = config["Type"].(string)
	threshold, _ := Number(config["Threshold"])
	rule.Threshold = int64(threshold)
	rule.Inverted, _ = config["Inverted"].(bool)
	if threshold < 0 || threshold != float64(rule.Threshold) {
		return nil, invalid("RuleConfig.Threshold must be a non-negative integer.")
	}
	var err error
	if rule.WaitMs, err = arcWait(spec); err != nil {
		return nil, err
	}
	var evaluated []string
	if rule.Kind == "ASSERTION" {
		if rule.Asserted, err = arcControlList(spec, "AssertedControls"); err != nil {
			return nil, err
		}
		evaluated = rule.Asserted
	} else {
		if rule.Gating, err = arcControlList(spec, "GatingControls"); err != nil {
			return nil, err
		}
		if rule.Targets, err = arcControlList(spec, "TargetControls"); err != nil {
			return nil, err
		}
		evaluated = rule.Gating
	}
	if rule.Type == "ATLEAST" && (rule.Threshold < 1 || rule.Threshold > int64(len(evaluated))) {
		return nil, invalid("An ATLEAST rule needs a Threshold from 1 to the number of evaluated routing controls (%d).", len(evaluated))
	}
	if rule.Tags, err = q.arcTagMap("Tags"); err != nil {
		return nil, err
	}
	// CreateSafetyRule is authorized on the cluster that hosts the control
	// panel. An unknown panel names no cluster, so only "*" can be allowed.
	panel, err := arcPanelByARN(q.e.store.db, panelARN)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		return nil, arcNotFound("control panel", panelARN)
	case err != nil:
		return nil, err
	}
	if err := q.authorize(panel.ClusterARN); err != nil {
		return nil, err
	}
	id, err := newID("hex:32", "")
	if err != nil {
		return nil, err
	}
	rule.ARN = q.arcARNOf("safetyrule", panel.ID, id)
	if len(rule.Tags) > 0 {
		if err := q.authorizeAction(arcConfigModel+":TagResource", rule.ARN); err != nil {
			return nil, err
		}
	}
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		if previous, replay, err := q.arcReplay(tx); err != nil || replay {
			if err != nil {
				return err
			}
			existing, err := arcRuleByARN(tx, previous)
			if errors.Is(err, sql.ErrNoRows) {
				return &fault{kind: "conflict", message: "The resource created with this client token no longer exists."}
			}
			result = q.arcRuleOutput(existing)
			return err
		}
		if _, err := arcPanelByARN(tx, panelARN); errors.Is(err, sql.ErrNoRows) {
			return arcNotFound("control panel", panelARN)
		} else if err != nil {
			return err
		}
		var count int
		var taken bool
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(name=?),0)>0 FROM aws_arc_safety_rules WHERE panel_arn=?", rule.Name, panelARN).Scan(&count, &taken); err != nil {
			return err
		}
		if taken {
			return arcConflict("safety rule", panelARN, "A safety rule named %s already exists in the control panel.", rule.Name)
		}
		if count >= arcRulesPerPanel {
			return &fault{kind: "limit", message: fmt.Sprintf("A control panel holds at most %d safety rules.", arcRulesPerPanel)}
		}
		// Every named control must be a routing control of this panel.
		for _, arn := range slices.Concat(rule.Asserted, rule.Gating, rule.Targets) {
			c, err := arcControlByARN(tx, arn)
			if errors.Is(err, sql.ErrNoRows) {
				return arcNotFound("routing control", arn)
			}
			if err != nil {
				return err
			}
			if c.PanelARN != panelARN {
				return invalid("The routing control %s is not in the control panel of the rule.", arn)
			}
		}
		if rule.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		encoded, err := jsonMarshalTags(rule.Tags)
		if err != nil {
			return err
		}
		inverted := 0
		if rule.Inverted {
			inverted = 1
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_arc_safety_rules(arn,id,panel_arn,kind,name,rule_type,threshold,inverted,wait_ms,last_change_ms,tags,seq) VALUES(?,?,?,?,?,?,?,?,?,NULL,?,?)",
			rule.ARN, id, panelARN, rule.Kind, rule.Name, rule.Type, rule.Threshold, inverted, rule.WaitMs, encoded, rule.Seq)); err != nil {
			return err
		}
		for role, list := range map[string][]string{"asserted": rule.Asserted, "gating": rule.Gating, "target": rule.Targets} {
			for i, arn := range list {
				if _, err := tx.Exec("INSERT INTO aws_arc_rule_controls(rule_arn,role,control_arn,ordinal) VALUES(?,?,?,?)", rule.ARN, role, arn, i); err != nil {
					return err
				}
			}
		}
		if err := q.arcRemember(tx, rule.ARN); err != nil {
			return err
		}
		result = q.arcRuleOutput(rule)
		return nil
	})
	return result, err
}

func (q *request) arcLookupRule(member string) (arcRule, error) {
	arn, _ := q.input[member].(string)
	if err := arcExpect(member, arn, "safetyrule"); err != nil {
		return arcRule{}, err
	}
	if err := q.authorize(arn); err != nil {
		return arcRule{}, err
	}
	r, err := arcRuleByARN(q.e.store.db, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return r, arcNotFound("safety rule", arn)
	}
	return r, err
}

func (q *request) arcDescribeRule() (map[string]any, error) {
	r, err := q.arcLookupRule("SafetyRuleArn")
	if err != nil {
		return nil, err
	}
	return q.arcRuleOutput(r), nil
}

func (q *request) arcListRules() (map[string]any, error) {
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
	rows, err := q.e.store.db.Query("SELECT "+arcRuleColumns+" FROM aws_arc_safety_rules WHERE panel_arn=? AND seq>? ORDER BY seq LIMIT ?", panelARN, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []arcRule
	for rows.Next() {
		// Scan the row before issuing the nested control query on another statement.
		var r arcRule
		var tags string
		var inverted int
		if err := rows.Scan(&r.ARN, &r.PanelARN, &r.Kind, &r.Name, &r.Type, &r.Threshold, &inverted, &r.WaitMs, &r.LastChange, &tags, &r.Seq); err != nil {
			return nil, err
		}
		r.Inverted = inverted == 1
		found = append(found, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(found) > limit {
		found = found[:limit]
		out["NextToken"] = q.arcNextToken(panelARN, found[limit-1].Seq)
	}
	docs := []any{}
	for _, partial := range found {
		r, err := arcRuleByARN(q.e.store.db, partial.ARN)
		if err != nil {
			return nil, err
		}
		key := "ASSERTION"
		if r.Kind == "GATING" {
			key = "GATING"
		}
		docs = append(docs, map[string]any{key: q.arcRuleDocument(r)})
	}
	out["SafetyRules"] = docs
	return out, nil
}

func (q *request) arcUpdateRule() (map[string]any, error) {
	assertion, hasAssertion := q.input["AssertionRuleUpdate"].(map[string]any)
	gating, hasGating := q.input["GatingRuleUpdate"].(map[string]any)
	if hasAssertion == hasGating {
		return nil, invalid("Exactly one of AssertionRuleUpdate and GatingRuleUpdate is required.")
	}
	spec, kind := assertion, "ASSERTION"
	if hasGating {
		spec, kind = gating, "GATING"
	}
	wait, err := arcWait(spec)
	if err != nil {
		return nil, err
	}
	name, _ := spec["Name"].(string)
	arn, _ := spec["SafetyRuleArn"].(string)
	if err := arcExpect("SafetyRuleArn", arn, "safetyrule"); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var result map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		r, err := arcRuleByARN(tx, arn)
		if errors.Is(err, sql.ErrNoRows) {
			return arcNotFound("safety rule", arn)
		}
		if err != nil {
			return err
		}
		if r.Kind != kind {
			return invalid("The safety rule is a %s rule; use %sRuleUpdate.", r.Kind, map[string]string{"ASSERTION": "Assertion", "GATING": "Gating"}[r.Kind])
		}
		var clash int
		if err := tx.QueryRow("SELECT count(*) FROM aws_arc_safety_rules WHERE panel_arn=? AND name=? AND arn<>?", r.PanelARN, name, arn).Scan(&clash); err != nil {
			return err
		}
		if clash > 0 {
			return arcConflict("safety rule", arn, "A safety rule named %s already exists in the control panel.", name)
		}
		if err := exactlyOne(tx.Exec("UPDATE aws_arc_safety_rules SET name=?, wait_ms=? WHERE arn=?", name, wait, arn)); err != nil {
			return err
		}
		r.Name, r.WaitMs = name, wait
		result = q.arcRuleOutput(r)
		return nil
	})
	return result, err
}

func (q *request) arcDeleteRule() (map[string]any, error) {
	r, err := q.arcLookupRule("SafetyRuleArn")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := arcRuleByARN(tx, r.ARN); errors.Is(err, sql.ErrNoRows) {
			return arcNotFound("safety rule", r.ARN)
		} else if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_arc_safety_rules WHERE arn=?", r.ARN))
	})
	return map[string]any{}, err
}
