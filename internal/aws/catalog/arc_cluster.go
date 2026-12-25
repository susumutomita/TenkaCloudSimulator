package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// arcRuleHolds evaluates a rule configuration over the number of controls
// that are On: ATLEAST needs Threshold of them, AND needs all and OR needs
// one; Inverted negates the result. Threshold is only used by ATLEAST.
func arcRuleHolds(ruleType string, threshold int64, inverted bool, on, total int) bool {
	var holds bool
	switch ruleType {
	case "ATLEAST":
		holds = int64(on) >= threshold
	case "AND":
		holds = on == total
	case "OR":
		holds = on >= 1
	}
	return holds != inverted
}

// arcDataPlane serves the route53-recovery-cluster operations. The simulator
// has one team-wide state, so every request reads the same routing controls
// that the control plane created.
func (q *request) arcDataPlane() (map[string]any, error) {
	switch q.op.Name {
	case "GetRoutingControlState":
		arn, _ := q.input["RoutingControlArn"].(string)
		if err := arcExpect("RoutingControlArn", arn, "routingcontrol"); err != nil {
			return nil, err
		}
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		c, err := arcControlByARN(q.e.store.db, arn)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, arcNotFound("RoutingControl", arn)
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"RoutingControlArn": c.ARN, "RoutingControlState": c.State, "RoutingControlName": c.Name}, nil
	case "ListRoutingControls":
		return q.arcListStates()
	}
	return q.arcUpdateStates()
}

func (q *request) arcListStates() (map[string]any, error) {
	panelARN, filtered := q.input["ControlPanelArn"].(string)
	if filtered {
		if err := arcExpect("ControlPanelArn", panelARN, "controlpanel"); err != nil {
			return nil, err
		}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, after, err := q.arcPaging(panelARN)
	if err != nil {
		return nil, err
	}
	if filtered {
		if _, err := arcPanelByARN(q.e.store.db, panelARN); errors.Is(err, sql.ErrNoRows) {
			return nil, arcNotFound("ControlPanel", panelARN)
		} else if err != nil {
			return nil, err
		}
	}
	rows, err := q.e.store.db.Query(`SELECT c.arn,c.name,c.state,c.seq,p.arn,p.name FROM aws_arc_routing_controls c
		JOIN aws_arc_control_panels p ON p.arn=c.panel_arn
		WHERE c.seq>? AND (?='' OR p.arn=?) ORDER BY c.seq LIMIT ?`, after, panelARN, panelARN, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type listed struct {
		doc map[string]any
		seq int64
	}
	var found []listed
	for rows.Next() {
		var arn, name, state, panel, panelName string
		var seq int64
		if err := rows.Scan(&arn, &name, &state, &seq, &panel, &panelName); err != nil {
			return nil, err
		}
		found = append(found, listed{map[string]any{"ControlPanelArn": panel, "ControlPanelName": panelName, "RoutingControlArn": arn,
			"RoutingControlName": name, "RoutingControlState": state, "Owner": q.e.cfg.Account}, seq})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if len(found) > limit {
		found = found[:limit]
		out["NextToken"] = q.arcNextToken(panelARN, found[limit-1].seq)
	}
	docs := []any{}
	for _, f := range found {
		docs = append(docs, f.doc)
	}
	out["RoutingControls"] = docs
	return out, nil
}

type arcStateChange struct{ arn, state string }

// arcUpdateStates changes the states of routing controls of one control panel
// in one transaction, after every safety rule the change touches holds or is
// overridden. A refused request changes nothing.
func (q *request) arcUpdateStates() (map[string]any, error) {
	var changes []arcStateChange
	if q.op.Name == "UpdateRoutingControlState" {
		arn, _ := q.input["RoutingControlArn"].(string)
		state, _ := q.input["RoutingControlState"].(string)
		changes = append(changes, arcStateChange{arn, state})
	} else {
		entries, _ := q.input["UpdateRoutingControlStateEntries"].([]any)
		for _, e := range entries {
			entry, _ := e.(map[string]any)
			arn, _ := entry["RoutingControlArn"].(string)
			state, _ := entry["RoutingControlState"].(string)
			changes = append(changes, arcStateChange{arn, state})
		}
	}
	if len(changes) == 0 {
		return nil, invalid("UpdateRoutingControlStateEntries must name at least one routing control.")
	}
	if len(changes) > arcStatesPerCall {
		return nil, &arcResourceError{cause: &fault{kind: "limit", code: "ServiceLimitExceededException",
			message: fmt.Sprintf("One request can update at most %d routing control states.", arcStatesPerCall)},
			extra: map[string]string{"limitCode": "RoutingControlsPerUpdate", "serviceCode": arcClusterModel}}
	}
	seen := map[string]bool{}
	for _, c := range changes {
		if err := arcExpect("RoutingControlArn", c.arn, "routingcontrol"); err != nil {
			return nil, err
		}
		if seen[c.arn] {
			return nil, invalid("The routing control %s is named more than once.", c.arn)
		}
		seen[c.arn] = true
	}
	overrides := map[string]bool{}
	var overrideList []string
	raw, _ := q.input["SafetyRulesToOverride"].([]any)
	for _, v := range raw {
		arn, _ := v.(string)
		if err := arcExpect("SafetyRulesToOverride", arn, "safetyrule"); err != nil {
			return nil, err
		}
		if !overrides[arn] {
			overrides[arn] = true
			overrideList = append(overrideList, arn)
		}
	}
	// Authorize every routing control before any of them is looked up.
	for _, c := range changes {
		if err := q.authorize(c.arn); err != nil {
			return nil, err
		}
	}
	err := q.commit(func(tx *sql.Tx) error {
		panel := ""
		for _, c := range changes {
			found, err := arcControlByARN(tx, c.arn)
			if errors.Is(err, sql.ErrNoRows) {
				return arcNotFound("RoutingControl", c.arn)
			}
			if err != nil {
				return err
			}
			if panel != "" && found.PanelARN != panel {
				return invalid("The routing controls of one request must belong to the same control panel.")
			}
			panel = found.PanelARN
		}
		for _, arn := range overrideList {
			rule, err := arcRuleByARN(tx, arn)
			if errors.Is(err, sql.ErrNoRows) {
				return arcNotFound("SafetyRule", arn)
			}
			if err != nil {
				return err
			}
			if rule.PanelARN != panel {
				return invalid("The safety rule %s does not belong to the control panel of the routing controls.", arn)
			}
		}
		current := map[string]string{}
		rows, err := tx.Query("SELECT arn,state FROM aws_arc_routing_controls WHERE panel_arn=?", panel)
		if err != nil {
			return err
		}
		for rows.Next() {
			var arn, state string
			if err := rows.Scan(&arn, &state); err != nil {
				rows.Close()
				return err
			}
			current[arn] = state
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		merged := map[string]string{}
		for arn, state := range current {
			merged[arn] = state
		}
		for _, c := range changes {
			merged[c.arn] = c.state
		}
		ruleRows, err := tx.Query("SELECT arn FROM aws_arc_safety_rules WHERE panel_arn=? ORDER BY seq", panel)
		if err != nil {
			return err
		}
		var ruleARNs []string
		for ruleRows.Next() {
			var arn string
			if err := ruleRows.Scan(&arn); err != nil {
				ruleRows.Close()
				return err
			}
			ruleARNs = append(ruleARNs, arn)
		}
		if err := errors.Join(ruleRows.Err(), ruleRows.Close()); err != nil {
			return err
		}
		now := q.now().UnixMilli()
		var blocked, reasons, stamped []string
		for _, arn := range ruleARNs {
			rule, err := arcRuleByARN(tx, arn)
			if err != nil {
				return err
			}
			governed := rule.Asserted
			evaluated, states := rule.Asserted, merged
			if rule.Kind == "GATING" {
				// A gate is read before the request: it decides whether the
				// targets may change, so it cannot be opened by the same call.
				governed, evaluated, states = rule.Targets, rule.Gating, current
			}
			touched, changed := false, false
			for _, c := range changes {
				for _, g := range governed {
					if g == c.arn {
						touched = true
						changed = changed || current[c.arn] != c.state
					}
				}
			}
			if !touched {
				continue
			}
			if !overrides[arn] {
				if rule.WaitMs > 0 && rule.LastChange.Valid && now < rule.LastChange.Int64+rule.WaitMs {
					blocked = append(blocked, arn)
					reasons = append(reasons, fmt.Sprintf("safety rule %s is in its %d ms wait period", arn, rule.WaitMs))
					continue
				}
				on := 0
				for _, c := range evaluated {
					if states[c] == "On" {
						on++
					}
				}
				if !arcRuleHolds(rule.Type, rule.Threshold, rule.Inverted, on, len(evaluated)) {
					blocked = append(blocked, arn)
					reasons = append(reasons, fmt.Sprintf("safety rule %s would not hold", arn))
					continue
				}
			}
			if changed {
				stamped = append(stamped, arn)
			}
		}
		if len(blocked) > 0 {
			return arcConflict("SafetyRule", blocked[0], "The update is blocked: %s. Name the rule in SafetyRulesToOverride to bypass it.", strings.Join(reasons, "; "))
		}
		for _, c := range changes {
			if err := exactlyOne(tx.Exec("UPDATE aws_arc_routing_controls SET state=? WHERE arn=?", c.state, c.arn)); err != nil {
				return err
			}
		}
		for _, arn := range stamped {
			if err := exactlyOne(tx.Exec("UPDATE aws_arc_safety_rules SET last_change_ms=? WHERE arn=?", now, arn)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// writeARCError writes a data plane error with the members its modeled
// exception requires beside the message.
func writeARCError(w http.ResponseWriter, model *Model, code string, status int, message string, extra map[string]string) {
	body := map[string]any{"message": message, "__type": code}
	if shape := model.Shapes[code]; shape != nil {
		for member, value := range extra {
			if _, declared := shape.Members[member]; declared {
				body[member] = value
			}
		}
	}
	w.Header().Set("X-Amzn-ErrorType", code)
	w.Header().Set("Content-Type", contentType(model))
	raw, _ := json.Marshal(body)
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
