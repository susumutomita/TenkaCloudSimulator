package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// eiFinishedKept is how long a finished action stays: "about 48 hours after the
// scheduled time".
const eiFinishedKept = 48 * time.Hour

func eiActionRequest(in map[string]any) error {
	operations, _ := in["operations"].([]any)
	for _, operation := range operations {
		if eiMember(operation) == "updateClippingDataSourceConfiguration" {
			return invalid("operations: the simulator has no sports data, so no game can be attached.")
		}
	}
	return nil
}

func eiActionNameFree(tx querier, r row) error {
	_, err := findBy(tx, eiModel, r.Region, r.Kind, r.Parent, r.Name, "id")
	if err == nil {
		return invalid("actionName: the feed already has an action %s.", r.Name)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// eiActionTime is when an action runs.
func eiActionTime(action map[string]any) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, dataText(lookupPath(action, "startConfiguration.fixedModeScheduleActionStartSettings.scheduledAt")))
}

// eiPlanAction checks a new action against the clock and the feed as it is now.
func eiPlanAction(q *request, tx *sql.Tx, r *row) error {
	at, err := eiActionTime(r.Document)
	if err != nil || at.Nanosecond() != 0 || at.Before(q.now().Add(time.Hour)) || at.After(q.now().AddDate(3, 0, 0)) {
		return invalid("scheduledAt: expected whole seconds, from 1 hour to 3 years ahead.")
	}
	feed, err := findBy(tx, eiModel, r.Region, "feed", "", r.Parent, "id")
	if err != nil {
		return missingAs(err, &fault{kind: "notfound", message: "The feed " + r.Parent + " does not exist."})
	}
	if feed.Document["status"] == "ARCHIVED" {
		return invalid("The feed %s is ARCHIVED.", feed.ID)
	}
	return eiApply(feed.Document, r.Document)
}

// eiApply changes the outputs of a feed as the operations of an action say.
func eiApply(feed, action map[string]any) error {
	named := map[string]map[string]any{}
	for _, output := range eiOutputList(feed) {
		named[dataText(output["name"])] = output
	}
	operations, _ := action["operations"].([]any)
	for _, item := range operations {
		operation, _ := item.(map[string]any)
		kind := eiMember(operation)
		name := dataText(lookupPath(operation, kind+".outputName"))
		output := named[name]
		if output == nil {
			return invalid("Can't find output %s referenced by the scheduled action operation.", name)
		}
		if kind == "updateOutputStatus" {
			output["status"] = lookupPath(operation, "updateOutputStatus.status")
		} else if eiMember(output["outputConfig"]) != "clipping" {
			// No output here has a game, so removing one changes nothing.
			return invalid("Output %s is not an event clipping output.", name)
		}
	}
	return nil
}

func eiActionPending(_ querier, action row) error {
	if action.Document["status"] != "PENDING" {
		return invalid("The action %s has already run.", action.ID)
	}
	return nil
}

// eiDue applies the actions of a feed that are due before a request about the
// feed, its schedule or its policy reads or changes anything.
func eiDue(q *request) error {
	if id := dataText(q.input["id"]); q.op.Resource == "scheduleAction" || q.op.Resource == "feed" && id != "" {
		actions, err := list(q.readStore(), eiModel, q.region, "scheduleAction", id)
		if err != nil || !slices.ContainsFunc(actions, func(r row) bool { run, expired := eiWaits(r, q.now()); return run || expired }) {
			return err
		}
		return q.commit(func(tx *sql.Tx) error { return eiCatchUp(q, tx, id) })
	}
	return nil
}

// eiWaits reports whether an action must run now and whether its record ends.
func eiWaits(action row, now time.Time) (run, expired bool) {
	at, err := eiActionTime(action.Document)
	return err == nil && action.Document["status"] == "PENDING" && !now.Before(at), err == nil && !now.Before(at.Add(eiFinishedKept))
}

func eiCatchUp(q *request, tx *sql.Tx, id string) error {
	feed, err := findBy(tx, eiModel, q.region, "feed", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	actions, err := list(tx, eiModel, q.region, "scheduleAction", id)
	if err != nil {
		return err
	}
	// Actions of the same time run in the order of their creation.
	slices.SortStableFunc(actions, func(a, b row) int {
		first, _ := eiActionTime(a.Document)
		second, _ := eiActionTime(b.Document)
		return first.Compare(second)
	})
	changed := false
	for _, action := range actions {
		run, expired := eiWaits(action, q.now())
		if run {
			next := feed
			next.Document = ibClone(feed.Document)
			next.Document["outputs"] = stored(feed.Document["outputs"])
			err := eiApply(next.Document, action.Document)
			if err == nil {
				_, err = eiCheckOutputs(tx, next)
			}
			if err == nil {
				_, _, err = encodeRow(next) // refuses a feed that no longer fits its row
			}
			var refusal *fault
			switch {
			case err == nil:
				feed, changed = next, true
				action.Document["status"] = "COMPLETED"
			case errors.As(err, &refusal):
				action.Document["status"] = "FAILED"
				action.Document["error"] = map[string]any{"errorCode": "INVALID_ACTION_TARGET", "errorMessage": refusal.message}
			default:
				return err
			}
		}
		if expired {
			err = deleteRow(tx, action)
		} else if run {
			err = updateUnchecked(tx, action)
		}
		if err != nil {
			return err
		}
	}
	if !changed {
		return nil
	}
	// A status is a few bytes. A full store must not stop the requests that
	// only read this feed.
	return updateUnchecked(tx, feed)
}

// eiPolicyRequest applies "Policy requirements" of the user guide.
func eiPolicyRequest(in map[string]any) error {
	var policy map[string]any
	err := json.Unmarshal([]byte(dataText(in["policy"])), &policy)
	statements, many := policy["Statement"].([]any)
	if !many {
		statements = []any{policy["Statement"]}
	}
	if err != nil || dataText(policy["Version"]) == "" || len(statements) == 0 {
		return invalid("policy: expected a JSON policy with a Version and a Statement.")
	}
	ids := map[string]bool{}
	for _, item := range statements {
		statement, _ := item.(map[string]any)
		for _, member := range []string{"Sid", "Effect", "Principal", "Action", "Resource"} {
			if statement[member] == nil {
				return invalid("policy: a statement has no %s.", member)
			}
		}
		for _, member := range []string{"NotAction", "NotPrincipal", "NotResource"} {
			if _, sent := statement[member]; sent {
				return invalid("policy: %s is not supported.", member)
			}
		}
		id := dataText(statement["Sid"])
		if id == "" || ids[id] {
			return invalid("policy: every statement needs a Sid of its own.")
		}
		ids[id] = true
		if effect := statement["Effect"]; effect != "Allow" && effect != "Deny" {
			return invalid("policy: Effect must be Allow or Deny.")
		}
		actions, many := statement["Action"].([]any)
		if !many {
			actions = []any{statement["Action"]}
		}
		if len(actions) == 0 || slices.ContainsFunc(actions, func(action any) bool { return action != "elemental-inference:GetMetadata" }) {
			return invalid("policy: the only supported action is elemental-inference:GetMetadata.")
		}
		principals, _ := json.Marshal(statement["Principal"])
		if strings.Contains(string(principals), ":group/") {
			return invalid("policy: a group cannot be a principal.")
		}
	}
	return nil
}

func eiPutPolicy(q *request) (map[string]any, error) {
	_, err := eiChangeFeed(q, func(_ *sql.Tx, feed *row) error {
		// GetFeedResponse has no such member, so no other operation shows it.
		feed.Document["policy"] = q.input["policy"]
		return nil
	})
	return map[string]any{}, err
}

func eiGetPolicy(q *request) (map[string]any, error) {
	feed, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	if feed.Document["policy"] == nil {
		return nil, eiNoPolicy(feed)
	}
	return map[string]any{"policy": feed.Document["policy"]}, nil
}

func eiDeletePolicy(q *request) (map[string]any, error) {
	_, err := eiChangeFeed(q, func(_ *sql.Tx, feed *row) error {
		if feed.Document["policy"] == nil {
			return eiNoPolicy(*feed)
		}
		delete(feed.Document, "policy")
		return nil
	})
	return map[string]any{}, err
}

func eiNoPolicy(feed row) error {
	return &fault{kind: "notfound", message: "The feed " + feed.ID + " has no policy."}
}
