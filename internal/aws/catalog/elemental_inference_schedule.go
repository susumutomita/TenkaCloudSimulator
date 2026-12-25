package catalog

import (
	"database/sql"
	"errors"
	"slices"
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
// feed or its schedule reads or changes anything.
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
