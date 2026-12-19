package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"time"
)

const (
	healthDefaultPage      = 100 // simulator choice: the API reference states no default
	healthTypesDefaultPage = 30  // DescribeEventTypes: "a maximum of 30 items by default"
	// healthRetention is the documented viewing period: "You can view Health
	// events in the AWS Health Dashboard or the AWS Health API for up to 90 days."
	healthRetention = 90 * 24 * time.Hour
)

var health = &Service{
	Model: "health", Title: "AWS Health", IAMPrefix: "health", Issues: []int{198}, Global: true,
	Ops: []Op{
		{Name: "DescribeEvents", Kind: Native, Handle: healthHandle},
		{Name: "DescribeEventDetails", Kind: Native, Handle: healthHandle},
		{Name: "DescribeAffectedEntities", Kind: Native, Handle: healthHandle},
		{Name: "DescribeEntityAggregates", Kind: Native, Handle: healthHandle},
		{Name: "DescribeEventAggregates", Kind: Native, Handle: healthHandle},
		{Name: "DescribeEventTypes", Kind: Native, Handle: healthHandle},
	},
	Bounds: []string{
		"AWS Health events, event types and affected entities are AWS-owned data that no operation lets a caller author, so the simulator has none of its own: they come only from a JSON file the operator names with --health-events-file, and every event in it is operator-supplied synthetic data, not an AWS event. The file is validated whole at start-up (a bad file stops the start), is read once and cannot be changed while the process runs; nothing is written to the team database. Without the file every list is empty, DescribeEventDetails reports each ARN in failedSet and DescribeEntityAggregates returns no aggregate. No Support plan is modeled, so SubscriptionRequiredException is never returned.",
		"Visibility is evaluated on every read against the simulator account and the engine clock, with no background process: a PUBLIC event is visible to the account, an ACCOUNT_SPECIFIC event only when the account is one of its affectedAccounts, and an affected entity only when its awsAccountId is the simulator account. An event whose Region is not a Region the simulator serves stops the start. statusCode is derived by the simulator from the clock (upcoming before startTime, closed from endTime, otherwise open), lastUpdatedTime is the latest of the file's lastUpdatedTime and the startTime and endTime the clock has reached, and a closed event is no longer reported 90 days after its endTime (the user guide's 90-day viewing period, applied from endTime by the simulator). Entity status, entity lastUpdatedTime and descriptions do not change. Timestamps of the file are truncated to milliseconds, the precision of the wire, so a time read from a response matches itself in a time-range filter. entityArn is derived as arn:aws:health:<event Region>:<account>:entity/<32 hex digits of a digest of event ARN, account and entity value>.",
		"DescribeEvents is sorted by lastUpdatedTime, most recent first, then by ARN. The members of a filter combine with AND and the values of one member with OR; a time range matches inclusively and needs from or to. entityArns and entityValues match only events that have such a visible entity (AWS may also return public events). tags filters are refused with ValidationException because the model documents that tags are not supported, and filters on the category investigation match nothing. maxResults is 10 to 100; DescribeEventTypes defaults to 30 as documented and the other lists to 100 (a simulator choice). A nextToken is bound to its operation, its other input members and the loaded file, and an unknown one answers InvalidPaginationToken; page boundaries follow the order evaluated at each request. locale accepts only en, as documented; any other value answers UnsupportedLocale.",
		"DescribeEventDetails reports an ARN that is not visible to the account in failedSet with errorName ResourceNotFoundException (an errorName the simulator chose; AWS examples are not documented). DescribeAffectedEntities lists the visible entities of the visible named events in the order of the named ARNs and of the file, and filters by entityArns, entityValues, lastUpdatedTimes and statusCodes. DescribeEntityAggregates counts the visible entities of each named visible event, or of every visible event when eventArns is omitted, with the count per entity status; an ARN that is not visible is left out. DescribeEventAggregates counts the matching events per eventTypeCategory and leaves out categories with no event. DescribeEventTypes lists the event types of the file in file order.",
		"The service is global and is served for requests signed for us-east-1, the documented active endpoint; a request signed for us-east-2, the documented passive endpoint, returns the same data only when the simulator serves that Region (the shipped Region list does not include it), and a request signed for any other Region answers HTTP 400 ValidationException, which differs from AWS: an SDK client configured for any Region other than us-east-2 resolves to the global endpoint, signs for us-east-1 and succeeds. IAM actions follow the service authorization reference: health:DescribeEventDetails and health:DescribeAffectedEntities are checked on each named event ARN before any lookup, and a denial of any refuses the whole request; the other operations are checked on *. Condition keys (health:eventTypeCode, health:service, aws:RequestTag, aws:TagKeys) are not evaluated. A denial answers AccessDeniedException with HTTP 403, as the Health Common Errors page lists it. An input error answers ValidationException with HTTP 400, whereas the Common Errors page names the HTTP 400 input error ValidationError; which name AWS Health returns is not verified. The organizational view (EnableHealthServiceAccessForOrganization, DisableHealthServiceAccessForOrganization, DescribeHealthServiceStatusForOrganization and every operation ending in ForOrganization) answers HTTP 501 UnknownOperationException.",
	},
}

// healthEvent is one validated event of the operator file.
type healthEvent struct {
	src             *HealthEvent
	kind            HealthEventType
	region, service string
	code            string
	start           time.Time
	end             *time.Time
	updated         time.Time
	entities        []healthEntity
	order           int
}

type healthEntity struct {
	src     *HealthEntity
	arn     string
	updated time.Time
}

// healthState is the operator catalog prepared for reads.
type healthState struct {
	types  []HealthEventType
	events []*healthEvent
	digest string
}

// healthMustTime parses a validated file timestamp and truncates it to
// milliseconds, the precision of the JSON wire, so a time read from a
// response matches itself in a time-range filter.
func healthMustTime(text string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, text)
	return t.UTC().Truncate(time.Millisecond)
}

// initHealth keeps the validated operator catalog for reads. It writes no row.
func (e *Engine) initHealth() error {
	state := &healthState{}
	if c := e.cfg.HealthEvents; c != nil {
		if err := c.validate(); err != nil {
			return fmt.Errorf("AWS Health events: %w", err)
		}
		if err := c.RequireRegions(e.cfg.Regions); err != nil {
			return err
		}
		raw, _ := json.Marshal(c) // strings, slices and string maps always encode
		sum := sha256.Sum256(raw)
		state.digest = hex.EncodeToString(sum[:8])
		state.types = c.EventTypes
		kinds := map[string]HealthEventType{}
		for _, t := range c.EventTypes {
			kinds[t.Code] = t
		}
		for i := range c.Events {
			src := &c.Events[i]
			match := healthEventARN.FindStringSubmatch(src.ARN)
			ev := &healthEvent{src: src, kind: kinds[match[3]], region: match[1], service: match[2], code: match[3],
				start: healthMustTime(src.StartTime), updated: healthMustTime(src.LastUpdatedTime), order: i}
			if src.EndTime != "" {
				end := healthMustTime(src.EndTime)
				ev.end = &end
			}
			for j := range src.Entities {
				entity := &src.Entities[j]
				sum := sha256.Sum256([]byte(src.ARN + "\x00" + entity.AWSAccountID + "\x00" + entity.EntityValue))
				ev.entities = append(ev.entities, healthEntity{src: entity, updated: healthMustTime(entity.LastUpdatedTime),
					arn: "arn:aws:health:" + ev.region + ":" + entity.AWSAccountID + ":entity/" + hex.EncodeToString(sum[:16])})
			}
			state.events = append(state.events, ev)
		}
	}
	e.health = state
	return nil
}

// ---- evaluation against the clock ----

func (ev *healthEvent) status(now time.Time) string {
	if now.Before(ev.start) {
		return "upcoming"
	}
	if ev.end != nil && !now.Before(*ev.end) {
		return "closed"
	}
	return "open"
}

func (ev *healthEvent) lastUpdated(now time.Time) time.Time {
	latest := ev.updated
	for _, t := range []*time.Time{&ev.start, ev.end} {
		if t != nil && !now.Before(*t) && t.After(latest) {
			latest = *t
		}
	}
	return latest
}

func (ev *healthEvent) visible(now time.Time, account string) bool {
	if ev.src.EventScopeCode == "ACCOUNT_SPECIFIC" && !slices.Contains(ev.src.AffectedAccounts, account) {
		return false
	}
	return ev.end == nil || now.Before(ev.end.Add(healthRetention))
}

func (ev *healthEvent) visibleEntities(account string) []healthEntity {
	var out []healthEntity
	for _, entity := range ev.entities {
		if entity.src.AWSAccountID == account {
			out = append(out, entity)
		}
	}
	return out
}

func (ev *healthEvent) view(now time.Time) map[string]any {
	out := map[string]any{
		"arn": ev.src.ARN, "service": ev.service, "eventTypeCode": ev.code, "eventTypeCategory": ev.kind.Category,
		"region": ev.region, "startTime": ev.start, "lastUpdatedTime": ev.lastUpdated(now), "statusCode": ev.status(now),
		"eventScopeCode": ev.src.EventScopeCode,
	}
	if ev.src.AvailabilityZone != "" {
		out["availabilityZone"] = ev.src.AvailabilityZone
	}
	if ev.end != nil {
		out["endTime"] = *ev.end
	}
	if ev.kind.Actionability != "" {
		out["actionability"] = ev.kind.Actionability
	}
	if len(ev.kind.Personas) > 0 {
		out["personas"] = healthStrings(ev.kind.Personas)
	}
	return out
}

func (entity healthEntity) view(eventARN string) map[string]any {
	out := map[string]any{"entityArn": entity.arn, "eventArn": eventARN, "entityValue": entity.src.EntityValue,
		"awsAccountId": entity.src.AWSAccountID, "lastUpdatedTime": entity.updated, "statusCode": entity.src.StatusCode}
	if entity.src.EntityURL != "" {
		out["entityUrl"] = entity.src.EntityURL
	}
	if len(entity.src.Metadata) > 0 {
		out["entityMetadata"] = healthMap(entity.src.Metadata)
	}
	return out
}

func healthStrings(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func healthMap(values map[string]string) map[string]any {
	out := make(map[string]any, len(values))
	for k, v := range values {
		out[k] = v
	}
	return out
}

// ---- input ----

func healthList(value any) []string {
	items, _ := value.([]any)
	out := make([]string, 0, len(items))
	for _, item := range items {
		if text, ok := item.(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// healthAny reports whether a filter member is absent or holds value.
func healthAny(filter map[string]any, member string, values ...string) bool {
	raw, present := filter[member]
	if !present {
		return true
	}
	for _, wanted := range healthList(raw) {
		if slices.Contains(values, wanted) {
			return true
		}
	}
	return false
}

type healthRange struct{ from, to *time.Time }

func healthRanges(filter map[string]any, member string) ([]healthRange, error) {
	items, present := filter[member].([]any)
	if !present {
		return nil, nil
	}
	out := []healthRange{}
	for _, item := range items {
		object, _ := item.(map[string]any)
		var r healthRange
		if from, ok := object["from"].(time.Time); ok {
			r.from = &from
		}
		if to, ok := object["to"].(time.Time); ok {
			r.to = &to
		}
		if r.from == nil && r.to == nil {
			return nil, invalid("Each time range of %s needs from or to.", member)
		}
		out = append(out, r)
	}
	return out, nil
}

// healthInRanges reports whether t falls in any range; nil ranges match all.
func healthInRanges(ranges []healthRange, t *time.Time) bool {
	if ranges == nil {
		return true
	}
	if t == nil {
		return false
	}
	for _, r := range ranges {
		if (r.from == nil || !t.Before(*r.from)) && (r.to == nil || !t.After(*r.to)) {
			return true
		}
	}
	return false
}

func healthNoTags(filter map[string]any) error {
	if tags, ok := filter["tags"].([]any); ok && len(tags) > 0 {
		return invalid("The tags filter is not supported.")
	}
	return nil
}

func (q *request) healthLocale() error {
	if locale, ok := q.input["locale"].(string); ok && locale != "en" {
		return &fault{kind: "validation", code: "UnsupportedLocale", message: "The specified locale is not supported; only en is supported."}
	}
	return nil
}

// healthEventMatcher compiles an EventFilter.
func (q *request) healthEventMatcher(filter map[string]any) (func(*healthEvent, time.Time) bool, error) {
	if err := healthNoTags(filter); err != nil {
		return nil, err
	}
	starts, err := healthRanges(filter, "startTimes")
	if err != nil {
		return nil, err
	}
	ends, err := healthRanges(filter, "endTimes")
	if err != nil {
		return nil, err
	}
	updates, err := healthRanges(filter, "lastUpdatedTimes")
	if err != nil {
		return nil, err
	}
	account := q.e.cfg.Account
	return func(ev *healthEvent, now time.Time) bool {
		updated := ev.lastUpdated(now)
		if !healthAny(filter, "eventArns", ev.src.ARN) || !healthAny(filter, "eventTypeCodes", ev.code) ||
			!healthAny(filter, "services", ev.service) || !healthAny(filter, "regions", ev.region) ||
			!healthAny(filter, "availabilityZones", ev.src.AvailabilityZone) ||
			!healthAny(filter, "eventTypeCategories", ev.kind.Category) || !healthAny(filter, "eventStatusCodes", ev.status(now)) ||
			!healthAny(filter, "actionabilities", ev.kind.Actionability) || !healthAny(filter, "personas", ev.kind.Personas...) ||
			!healthInRanges(starts, &ev.start) || !healthInRanges(ends, ev.end) || !healthInRanges(updates, &updated) {
			return false
		}
		_, byARN := filter["entityArns"]
		_, byValue := filter["entityValues"]
		if !byARN && !byValue {
			return true
		}
		for _, entity := range ev.visibleEntities(account) {
			if healthAny(filter, "entityArns", entity.arn) && healthAny(filter, "entityValues", entity.src.EntityValue) {
				return true
			}
		}
		return false
	}, nil
}

// ---- paging ----

// healthPage returns one page of items. A token is bound to the operation,
// the other input members and the loaded file.
func (q *request) healthPage(items []any, defaultSize int64, member string, out map[string]any) error {
	limit := int64(defaultSize)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	scope := fingerprint(q.input, "nextToken", "maxResults") + q.e.health.digest
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, "", scope); !valid || after > int64(len(items)) {
			return &fault{kind: "token", code: "InvalidPaginationToken", message: "The specified pagination token (nextToken) is not valid."}
		}
	}
	end := min(after+limit, int64(len(items)))
	out[member] = items[after:end]
	if end < int64(len(items)) {
		out["nextToken"] = pageToken(q.op.Name, "", scope, end)
	}
	return nil
}

// ---- operations ----

func healthHandle(q *request) (map[string]any, error) {
	if err := q.healthLocale(); err != nil {
		return nil, err
	}
	var out map[string]any
	var err error
	switch q.op.Name {
	case "DescribeEvents":
		out, err = q.healthEvents()
	case "DescribeEventDetails":
		out, err = q.healthDetails()
	case "DescribeAffectedEntities":
		out, err = q.healthEntities()
	case "DescribeEntityAggregates":
		out, err = q.healthEntityAggregates()
	case "DescribeEventAggregates":
		out, err = q.healthEventAggregates()
	default:
		out, err = q.healthEventTypes()
	}
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	return projected.(map[string]any), nil
}

// healthVisible lists the events visible to the account at now, in file order.
func (q *request) healthVisible(now time.Time) []*healthEvent {
	var out []*healthEvent
	for _, ev := range q.e.health.events {
		if ev.visible(now, q.e.cfg.Account) {
			out = append(out, ev)
		}
	}
	return out
}

func (q *request) healthFind(now time.Time, arn string) *healthEvent {
	for _, ev := range q.healthVisible(now) {
		if ev.src.ARN == arn {
			return ev
		}
	}
	return nil
}

// healthAuthorizeEvents checks the action on every named event ARN before
// anything is looked up.
func (q *request) healthAuthorizeEvents(arns []string) error {
	for _, arn := range arns {
		if err := q.authorize(arn); err != nil {
			return err
		}
	}
	return nil
}

func (q *request) healthEvents() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filter, _ := q.input["filter"].(map[string]any)
	match, err := q.healthEventMatcher(filter)
	if err != nil {
		return nil, err
	}
	now := q.now()
	var events []*healthEvent
	for _, ev := range q.healthVisible(now) {
		if match(ev, now) {
			events = append(events, ev)
		}
	}
	sort.SliceStable(events, func(i, j int) bool {
		a, b := events[i].lastUpdated(now), events[j].lastUpdated(now)
		if !a.Equal(b) {
			return a.After(b)
		}
		return events[i].src.ARN < events[j].src.ARN
	})
	items := make([]any, len(events))
	for i, ev := range events {
		items[i] = ev.view(now)
	}
	out := map[string]any{}
	return out, q.healthPage(items, healthDefaultPage, "events", out)
}

func (q *request) healthDetails() (map[string]any, error) {
	arns := healthList(q.input["eventArns"])
	if err := q.healthAuthorizeEvents(arns); err != nil {
		return nil, err
	}
	now := q.now()
	succeeded, failed := []any{}, []any{}
	for _, arn := range arns {
		ev := q.healthFind(now, arn)
		if ev == nil {
			failed = append(failed, map[string]any{"eventArn": arn, "errorName": "ResourceNotFoundException",
				"errorMessage": "The event does not exist or is not visible to this account."})
			continue
		}
		detail := map[string]any{"event": ev.view(now), "eventDescription": map[string]any{"latestDescription": ev.src.Description}}
		if len(ev.src.Metadata) > 0 {
			detail["eventMetadata"] = healthMap(ev.src.Metadata)
		}
		succeeded = append(succeeded, detail)
	}
	return map[string]any{"successfulSet": succeeded, "failedSet": failed}, nil
}

func (q *request) healthEntities() (map[string]any, error) {
	filter, _ := q.input["filter"].(map[string]any)
	arns := healthList(filter["eventArns"])
	if err := q.healthAuthorizeEvents(arns); err != nil {
		return nil, err
	}
	if err := healthNoTags(filter); err != nil {
		return nil, err
	}
	updates, err := healthRanges(filter, "lastUpdatedTimes")
	if err != nil {
		return nil, err
	}
	now := q.now()
	items := []any{}
	seen := map[string]bool{}
	for _, arn := range arns {
		ev := q.healthFind(now, arn)
		if ev == nil || seen[arn] {
			continue
		}
		seen[arn] = true
		for _, entity := range ev.visibleEntities(q.e.cfg.Account) {
			if healthAny(filter, "entityArns", entity.arn) && healthAny(filter, "entityValues", entity.src.EntityValue) &&
				healthAny(filter, "statusCodes", entity.src.StatusCode) && healthInRanges(updates, &entity.updated) {
				items = append(items, entity.view(arn))
			}
		}
	}
	out := map[string]any{}
	return out, q.healthPage(items, healthDefaultPage, "entities", out)
}

func (q *request) healthEntityAggregates() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now()
	var events []*healthEvent
	if raw, named := q.input["eventArns"]; named {
		seen := map[string]bool{}
		for _, arn := range healthList(raw) {
			if ev := q.healthFind(now, arn); ev != nil && !seen[arn] {
				seen[arn] = true
				events = append(events, ev)
			}
		}
	} else {
		events = q.healthVisible(now)
	}
	aggregates := []any{}
	for _, ev := range events {
		entities := ev.visibleEntities(q.e.cfg.Account)
		statuses := map[string]any{}
		for _, entity := range entities {
			n, _ := statuses[entity.src.StatusCode].(int64)
			statuses[entity.src.StatusCode] = n + 1
		}
		aggregates = append(aggregates, map[string]any{"eventArn": ev.src.ARN, "count": int64(len(entities)), "statuses": statuses})
	}
	return map[string]any{"entityAggregates": aggregates}, nil
}

func (q *request) healthEventAggregates() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filter, _ := q.input["filter"].(map[string]any)
	match, err := q.healthEventMatcher(filter)
	if err != nil {
		return nil, err
	}
	now := q.now()
	counts := map[string]int64{}
	for _, ev := range q.healthVisible(now) {
		if match(ev, now) {
			counts[ev.kind.Category]++
		}
	}
	items := []any{}
	for _, category := range healthCategories {
		if counts[category] > 0 {
			items = append(items, map[string]any{"aggregateValue": category, "count": counts[category]})
		}
	}
	out := map[string]any{}
	return out, q.healthPage(items, healthDefaultPage, "eventAggregates", out)
}

func (q *request) healthEventTypes() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filter, _ := q.input["filter"].(map[string]any)
	items := []any{}
	for _, t := range q.e.health.types {
		if !healthAny(filter, "eventTypeCodes", t.Code) || !healthAny(filter, "services", t.Service) ||
			!healthAny(filter, "eventTypeCategories", t.Category) || !healthAny(filter, "actionabilities", t.Actionability) ||
			!healthAny(filter, "personas", t.Personas...) {
			continue
		}
		view := map[string]any{"service": t.Service, "code": t.Code, "category": t.Category}
		if t.Actionability != "" {
			view["actionability"] = t.Actionability
		}
		if len(t.Personas) > 0 {
			view["personas"] = healthStrings(t.Personas)
		}
		items = append(items, view)
	}
	out := map[string]any{}
	return out, q.healthPage(items, healthTypesDefaultPage, "eventTypes", out)
}
