package catalog

import (
	"database/sql"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Amazon Detective investigations. AWS publishes the indicator types, not how
// Detective derives or rates them, so an investigation reads the recorded
// CloudTrail events of its behavior graph, applies the rules below, which are
// the simulator's own, and has no severity.

const (
	// The documented bounds of the scope time of an investigation:
	// https://docs.aws.amazon.com/detective/latest/userguide/run-investigations.html
	detectiveScopeMin = 3 * time.Hour
	detectiveScopeMax = 30 * 24 * time.Hour

	detectiveTactic    = "TTP_OBSERVED"
	detectiveUserAgent = "NEW_USER_AGENT"
	detectiveFinding   = "RELATED_FINDING"
)

// detectiveEntity matches the IAM users and roles that Detective investigates.
var detectiveEntity = regexp.MustCompile(`^arn:aws:iam::(\d{12}):(user|role)/(?:[!-~]+/)?([^/]+)$`)

// detectiveRules name the recorded calls that are themselves the technique
// "Disable or Modify Cloud Log", whose description names disabling a trail:
// https://attack.mitre.org/techniques/T1685/002/
var detectiveRules = map[string]string{
	"cloudtrail.amazonaws.com/StopLogging": "trail-logging-stopped",
	"cloudtrail.amazonaws.com/DeleteTrail": "trail-deleted",
}

type detectiveEvent struct {
	id, source, name, identity, agent, address string
	second                                     int64
	failed                                     bool
}

// detectiveEvents reads the events of a behavior graph up to a time, oldest
// first. Detective ingests from the moment it is enabled, so an event belongs
// to the graph when it was recorded after the graph was created. Events carry
// whole seconds: in the second of the creation, the last CreateGraph event decides.
func (q *request) detectiveEvents(tx querier, graph row, until time.Time) ([]detectiveEvent, error) {
	if !q.e.cloudTrailEvents {
		return nil, nil
	}
	created, err := time.Parse(time.RFC3339Nano, dataText(graph.Document["CreatedTime"]))
	if err != nil {
		return nil, fmt.Errorf("the creation time of behavior graph %s cannot be read: %w", graph.ID, err)
	}
	rows, err := tx.Query(`SELECT event_id, source, name, username, event_s, COALESCE(json_extract(record,'$.userAgent'),''),
		COALESCE(json_extract(record,'$.sourceIPAddress'),''), json_extract(record,'$.errorCode') IS NOT NULL
		FROM aws_cloudtrail_events WHERE region=?1 AND synthetic=0 AND event_s BETWEEN max(?2,?3) AND ?4 AND (event_s>?2 OR seq>
			(SELECT MAX(seq) FROM aws_cloudtrail_events WHERE region=?1 AND synthetic=0 AND event_s=?2 AND source=?5 AND name='CreateGraph'))
		ORDER BY seq`, q.region, created.Unix(), q.now().Add(-cloudTrailRetention).Unix(), until.Unix(), q.b.model.Metadata.EndpointPrefix+".amazonaws.com")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []detectiveEvent
	for rows.Next() {
		var e detectiveEvent
		if err := rows.Scan(&e.id, &e.source, &e.name, &e.identity, &e.second, &e.agent, &e.address, &e.failed); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// detectiveFindings returns the GuardDuty findings of the Region by the event
// each was made from. A sample has no event, and a suppressed finding is not
// sent to Detective, so neither relates to an entity.
func (q *request) detectiveFindings(tx *sql.Tx) (map[string]map[string]any, error) {
	if err := q.guardDutyEvaluate(tx); err != nil {
		return nil, err
	}
	detectors, err := list(tx, "guardduty", q.region, "detector", "")
	if err != nil || len(detectors) == 0 {
		return nil, err
	}
	findings, err := q.guardDutyFindings(tx, detectors[0].ARN)
	if err != nil {
		return nil, err
	}
	related := map[string]map[string]any{}
	for _, f := range findings {
		if f.eventID != "" && !f.archived {
			related[f.eventID] = map[string]any{"Arn": detectors[0].ARN + "/finding/" + f.id, "Type": f.kind}
		}
	}
	return related, nil
}

// detectiveOnGraph authorizes an operation on the behavior graph as the request
// names it, the only resource type of the service authorization reference.
func detectiveOnGraph(q *request, _ string) string { return dataText(q.input["GraphArn"]) }

func detectiveCheckInvestigation(input map[string]any) error {
	if !detectiveEntity.MatchString(dataText(input["EntityArn"])) {
		return Failure("ValidationException", "EntityArn must be the ARN of an IAM user or an IAM role.")
	}
	start, _ := input["ScopeStartTime"].(time.Time)
	end, _ := input["ScopeEndTime"].(time.Time)
	if scope := end.Sub(start); scope < detectiveScopeMin || scope > detectiveScopeMax {
		return Failure("ValidationException", "The scope time of an investigation is at least 3 hours and at most 30 days.")
	}
	return nil
}

// detectiveInvestigate completes a new investigation with the indicators that
// the recorded events of the entity prove at this moment.
func detectiveInvestigate(q *request, tx *sql.Tx, r *row) error {
	graph, err := detectiveGraph(tx, q.region, dataText(r.Document["GraphArn"]))
	if err != nil {
		return err
	}
	start, _ := q.input["ScopeStartTime"].(time.Time)
	end, _ := q.input["ScopeEndTime"].(time.Time)
	if end.Truncate(time.Millisecond).After(q.now()) {
		return Failure("ValidationException", "ScopeEndTime is in the future, for which no event is recorded yet.")
	}
	events, err := q.detectiveEvents(tx, graph, end)
	if err != nil {
		return err
	}
	arn := dataText(q.input["EntityArn"])
	entity := detectiveEntity.FindStringSubmatch(arn)
	var scope []detectiveEvent
	earlier, everyone := map[string]bool{}, map[string]bool{} // user agents before the scope
	for _, e := range events {
		// A local identity is a name: the event does not tell a user from a role.
		own := entity[1] == q.e.cfg.Account && entity[3] == e.identity
		switch {
		case e.second >= start.Unix() && own:
			scope = append(scope, e)
		case e.second < start.Unix():
			everyone[e.agent] = true
			if own {
				earlier[e.agent] = true
			}
		}
	}
	if len(scope)+len(earlier) == 0 {
		return &fault{kind: "notfound", message: "The behavior graph holds no recorded activity of " + arn + " up to the end of the scope time."}
	}
	findings, err := q.detectiveFindings(tx)
	if err != nil {
		return err
	}
	indicators := []any{}
	add := func(kind, member string, detail map[string]any) {
		indicators = append(indicators, map[string]any{"IndicatorType": kind, "IndicatorDetail": map[string]any{member: detail}})
	}
	observed := map[string]map[string]any{}
	compared := len(earlier) > 0
	for _, e := range scope {
		if rule := detectiveRules[e.source+"/"+e.name]; rule != "" {
			detail := observed[rule+" "+e.address]
			if detail == nil {
				detail = map[string]any{"Tactic": "Defense Impairment", "Technique": "Disable or Modify Cloud Log (T1685.002)",
					"Procedure": "Simulator rule " + rule + ", first seen in CloudTrail event " + e.id,
					"IpAddress": e.address, "APIName": e.name, "APISuccessCount": int64(0), "APIFailureCount": int64(0)}
				observed[rule+" "+e.address] = detail
				add(detectiveTactic, "TTPsObservedDetail", detail)
			}
			counter := "APISuccessCount"
			if e.failed {
				counter = "APIFailureCount"
			}
			detail[counter] = detail[counter].(int64) + 1
		}
		if compared && e.agent != "" && !earlier[e.agent] {
			earlier[e.agent] = true // reported once
			add(detectiveUserAgent, "NewUserAgentDetail", map[string]any{"UserAgent": e.agent, "IsNewForEntireAccount": !everyone[e.agent]})
		}
		if finding := findings[e.id]; finding != nil {
			finding["IpAddress"] = e.address
			add(detectiveFinding, "RelatedFindingDetail", finding)
		}
	}
	r.Document["EntityType"] = "IAM_" + strings.ToUpper(entity[2])
	r.Document["Indicators"] = indicators
	return nil
}

func detectiveCheckInvestigationList(input map[string]any) error {
	if lookupPath(input, "FilterCriteria.Severity") != nil || lookupPath(input, "SortCriteria.Field") == "SEVERITY" {
		return Failure("ValidationException", "An investigation of the simulator has no Severity: AWS does not publish how Amazon Detective rates one.")
	}
	return nil
}

// detectiveListed applies FilterCriteria. ListInvestigations lists the active
// investigations, so an archived one appears only for a State that asks for it.
func detectiveListed(filter, investigation map[string]any) bool {
	state := lookupPath(filter, "State.Value")
	if state == nil {
		state = "ACTIVE"
	}
	if investigation["State"] != state {
		return false
	}
	for _, member := range []string{"Status", "EntityArn"} {
		if want := lookupPath(filter, member+".Value"); want != nil && investigation[member] != want {
			return false
		}
	}
	from, bounded := lookupPath(filter, "CreatedTime.StartInclusive").(time.Time)
	to, _ := lookupPath(filter, "CreatedTime.EndInclusive").(time.Time)
	created, err := time.Parse(time.RFC3339Nano, dataText(investigation["CreatedTime"]))
	return !bounded || err == nil && !created.Before(from) && !created.After(to)
}

// detectiveListInvestigations lists in order of creation, newest first unless
// SortOrder is ASC. Every investigation is SUCCESSFUL, so an order by STATUS
// is the same order.
func detectiveListInvestigations(q *request) (map[string]any, error) {
	graph, err := q.parentRow(q.resource())
	if err != nil {
		return nil, err
	}
	if err := q.authorize(graph.ARN); err != nil {
		return nil, err
	}
	rows, err := list(q.readStore(), graph.Service, graph.Region, q.op.Resource, graph.ID)
	if err != nil {
		return nil, err
	}
	filter, _ := q.input["FilterCriteria"].(map[string]any)
	items := []ctItem{}
	for _, r := range rows {
		if detectiveListed(filter, r.Document) {
			items = append(items, ctItem{r.Seq, r.Document})
		}
	}
	newest := lookupPath(q.input, "SortCriteria.SortOrder") != "ASC"
	if newest {
		slices.Reverse(items)
	}
	return q.detectivePage(items, "InvestigationDetails", newest, map[string]any{})
}

func detectiveCheckIndicators(input map[string]any) error {
	switch kind := input["IndicatorType"]; kind {
	case nil, detectiveTactic, detectiveUserAgent, detectiveFinding:
		return nil
	default:
		return Failure("ValidationException", fmt.Sprintf("The simulator does not evaluate indicators of type %v.", kind))
	}
}

// detectiveListIndicators lists what the investigation stored when it ran.
func detectiveListIndicators(q *request) (map[string]any, error) {
	r, _, err := q.lookup()
	if err != nil {
		return nil, err
	}
	stored, _ := r.Document["Indicators"].([]any)
	items := []ctItem{}
	for i, value := range stored {
		indicator, _ := value.(map[string]any)
		if kind := q.input["IndicatorType"]; kind == nil || indicator["IndicatorType"] == kind {
			items = append(items, ctItem{int64(i + 1), indicator})
		}
	}
	return q.detectivePage(items, "Indicators", false, map[string]any{"GraphArn": r.Document["GraphArn"], "InvestigationId": r.ID})
}

// detectivePage answers with at most MaxResults items, 100 without it, and a
// token bound to everything else the request selects by.
func (q *request) detectivePage(items []ctItem, member string, newest bool, out map[string]any) (map[string]any, error) {
	if err := q.ctPage(items, fingerprint(q.input, "NextToken", "MaxResults"), member, "NextToken", "MaxResults", 100, newest, out); err != nil {
		return nil, err
	}
	return q.detectiveProject(out)
}
