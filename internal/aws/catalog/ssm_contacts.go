package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Contacts of AWS Systems Manager Incident Manager: people with contact
// channels, escalation plans over them, and the engagements that work through
// their stages. The pages of an engagement come into being at the documented
// stage times of the engine clock and are kept for the team operator to read.
// No text message, call or email leaves the process, so a page never has a
// SentTime and never a SENT receipt; only AcceptPage records a receipt.

const (
	contactsModel      = "ssm-contacts"
	contactsKind       = "contact"
	contactsChannel    = "contactChannel"
	contactsEngagement = "engagement"
	contactsPage       = "page"

	// Documented quotas (https://docs.aws.amazon.com/general/latest/gr/incident-manager.html).
	contactsMaxContacts = 1000
	contactsMaxStages   = 10
	contactsMaxTargets  = 10 // contact channels per plan stage
	// Limits of the simulator. The pages of an engagement are counted when it
	// starts, those of later stages included, because their creation at the
	// stage time cannot be refused any more.
	contactsMaxChannels    = 20   // of one contact
	contactsMaxSteps       = 100  // pages of one engagement: as many as the quotas give one contact
	contactsMaxEngagements = 200  // per Region
	contactsMaxPages       = 2000 // per Region, made or still to come

	// Private document members, dropped by the projection onto official shapes.
	contactsCode     = "simulatorCode"
	contactsCodeAt   = "simulatorCodeAt"
	contactsProgress = "simulatorProgress"
	contactsDue      = "simulatorDue"
	contactsEnds     = "simulatorEnds" // the end of the state, for contactsMakeRoom
	contactsLeft     = "simulatorLeft" // its pages that are still to come
	contactsAt       = "simulatorAt"
	contactsOn       = "simulatorChannel"
	contactsStage    = "simulatorStage"
	contactsReceipts = "simulatorReceipts"
	contactsReason   = "simulatorStopReason"
)

var incidentContacts = &Service{
	Model: contactsModel, Title: "AWS Systems Manager Incident Manager Contacts", IAMPrefix: contactsModel, Issues: []int{211},
	Preflight: contactsAssociate,
	Resources: []*Resource{
		{Kind: contactsKind, Shape: "GetContactResult", Summary: "Contact", ID: "name", ARN: "arn:{partition}:ssm-contacts:{region}:{account}:contact/{name}",
			ARNMember: "ContactArn", NameMember: "Alias", Unique: true, Limit: contactsMaxContacts, TagOnCreate: "TagResource",
			CheckCreate: contactsCheckCreate, Cascade: true},
		{Kind: contactsChannel, Shape: "GetContactChannelResult", Summary: "ContactChannel", ID: "uuid", Parent: contactsKind, Limit: contactsMaxChannels,
			ARN: "arn:{partition}:ssm-contacts:{region}:{account}:contact-channel/{parent}/{id}", ARNMember: "ContactChannelArn", NameMember: "Name",
			Generate: map[string]any{"ContactArn": "$parentArn", "ActivationStatus": "NOT_ACTIVATED"}},
	},
	Ops: []Op{
		{Name: "CreateContact", Kind: Create, Resource: contactsKind, Check: contactsPlanShape},
		{Name: "GetContact", Kind: Read, Resource: contactsKind, Lookup: "ContactId"},
		{Name: "ListContacts", Kind: List, Resource: contactsKind, ListRequiresWildcard: true, Filters: map[string]string{"Type": "Type"},
			Accept: []string{"AliasPrefix"}, Keep: contactsPrefixed},
		{Name: "UpdateContact", Kind: Update, Resource: contactsKind, Lookup: "ContactId", Fields: []string{"DisplayName", "Plan"},
			Check: contactsPlanShape, CheckUpdate: contactsCheckUpdate},
		{Name: "DeleteContact", Kind: Native, Handle: contactsDelete},
		{Name: "CreateContactChannel", Kind: Create, Resource: contactsChannel, Parent: "ContactId", AuthorizeParent: true,
			Accept: []string{"DeferActivation"}, Check: contactsAddress, Record: contactsFirstCode},
		{Name: "GetContactChannel", Kind: Read, Resource: contactsChannel, Lookup: "ContactChannelId", EveryParent: true},
		{Name: "ListContactChannels", Kind: List, Resource: contactsChannel, Parent: "ContactId", AuthorizeParent: true},
		{Name: "UpdateContactChannel", Kind: Update, Resource: contactsChannel, Lookup: "ContactChannelId", EveryParent: true,
			Fields: []string{"Name", "DeliveryAddress"}, Patch: contactsReaddressed, Record: contactsSettleFirst},
		{Name: "DeleteContactChannel", Kind: Delete, Resource: contactsChannel, Lookup: "ContactChannelId", EveryParent: true, Record: contactsSettleFirst},
		{Name: "SendActivationCode", Kind: Native, Handle: contactsSendCode},
		{Name: "ActivateContactChannel", Kind: Native, Handle: contactsActivate},
		{Name: "DeactivateContactChannel", Kind: Native, Handle: contactsDeactivate},
		{Name: "StartEngagement", Kind: Native, Handle: contactsStart},
		{Name: "StopEngagement", Kind: Native, Handle: contactsStop},
		{Name: "DescribeEngagement", Kind: Native, Handle: contactsDescribeEngagement},
		{Name: "ListEngagements", Kind: Native, Handle: contactsListEngagements},
		{Name: "AcceptPage", Kind: Native, Handle: contactsAccept},
		{Name: "DescribePage", Kind: Native, Handle: contactsDescribePage},
		{Name: "ListPagesByContact", Kind: Native, Handle: contactsListPages},
		{Name: "ListPagesByEngagement", Kind: Native, Handle: contactsListPages},
		{Name: "ListPageReceipts", Kind: Native, Handle: contactsListReceipts},
		{Name: "ListPageResolutions", Kind: Native, Handle: contactsListResolutions},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceARN", Check: contactsTaggable},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceARN", Check: contactsTaggable},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceARN", Check: contactsTaggable},
	},
	Bounds: []string{
		"No text message, voice call or email is sent, and no result says so: a page has no SentTime and no SENT receipt, and RetryIntervalInMinutes is stored without an effect because no send can fail. Activation codes and pages with their accept codes are kept for the team operator at GET /_simulator/v1/incident-manager/sink/<region>/messages, the only place that shows a code. A DELIVERED or READ receipt, with DeliveryTime or ReadTime, exists only after AcceptPage.",
		"Contacts of the types PERSONAL and ESCALATION. The type ONCALL_SCHEDULE, RotationIds and every rotation operation are refused, as are contact policies (PutContactPolicy, GetContactPolicy), which share contacts between accounts. CreateContact needs the replication set of Incident Manager and answers ValidationException without one; DeleteReplicationSet deletes the contacts, channels, engagements and pages of every Region with the other Incident Manager data.",
		"A plan has at most 10 stages with at most 10 contact channels each (AWS quotas). A stage of a PERSONAL contact names existing channels of that contact, a stage of an escalation plan names existing PERSONAL contacts of the Region, and a stage of 0 minutes needs a target; a target that a stage names twice is engaged once. The simulator refuses a plan that engages more than 100 channels in all its stages, those of its contacts included, when it is stored and when it starts. The caller needs ssm-contacts:AssociateContact on every contact that an escalation plan names. The simulator keeps at most 20 channels per contact.",
		"A channel is engaged only while it is ACTIVATED. CreateContactChannel makes a six-digit activation code unless DeferActivation is true, SendActivationCode replaces it, ActivateContactChannel takes it once and does not limit wrong attempts, and a changed DeliveryAddress needs a new activation. A phone number is + and 8 to 15 digits, and an email address has one @.",
		"StartEngagement copies the plans of the contact, or of the escalation plan and its contacts, and pages each channel at the start of its stage on the engine clock: a later change of a plan does not alter a running engagement, while a channel that is deleted or not activated at that time, or a contact deleted before the start, is passed over. StopTime is the end of the last stage, or the time of StopEngagement, or of the acknowledgement that ends the engagement.",
		"AcceptPage with READ ends the stages of that contact; when the escalation plan marks the contact as essential, no later stage of the plan begins, and contacts engaged before go on with their own plans. AcceptCodeValidation defaults to ENFORCE here, since the documentation names no default: a wrong code answers ValidationException. A second AcceptPage of the same type changes nothing.",
		"The simulator keeps 200 engagements and 2,000 pages, made or still to come, per Region: a new engagement replaces the oldest that have ended, together with their pages, and is refused with ValidationException when too few have ended. DeleteContact also deletes the ended engagements of the contact. Pages that are due are created even when the metadata budget is exhausted, so stopping and deleting always work. Lists hold 100 items per page by default, engagements and pages newest first; ListEngagements compares TimeRangeValue with the start time.",
	},
}

var (
	contactsPhone = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	contactsMail  = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
)

func contactsMissing(what, arn string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist.", what, arn)}
}

// ---- contacts and their plans ----

func contactsStages(document map[string]any) []map[string]any {
	plan, _ := document["Plan"].(map[string]any)
	stages, _ := plan["Stages"].([]any)
	out := make([]map[string]any, 0, len(stages))
	for _, stage := range stages {
		out = append(out, stage.(map[string]any))
	}
	return out
}

// contactsTargets lists what one stage engages: the channel or contact ARN of
// each target, and whether its acknowledgement ends the escalation.
type contactsTarget struct {
	arn       string
	contact   bool
	essential bool
}

func contactsTargets(stage map[string]any) []contactsTarget {
	list, _ := stage["Targets"].([]any)
	out := make([]contactsTarget, 0, len(list))
	seen := map[string]int{}
	for _, item := range list {
		var next contactsTarget
		target, _ := item.(map[string]any)
		if info, ok := target["ContactTargetInfo"].(map[string]any); ok {
			essential, _ := info["IsEssential"].(bool)
			next = contactsTarget{dataText(info["ContactId"]), true, essential}
		} else if info, ok := target["ChannelTargetInfo"].(map[string]any); ok {
			next = contactsTarget{arn: dataText(info["ContactChannelId"])}
		} else {
			continue
		}
		// A stage engages a target once, however often it names it.
		if at, again := seen[next.arn]; again {
			out[at].essential = out[at].essential || next.essential
			continue
		}
		seen[next.arn] = len(out)
		out = append(out, next)
	}
	return out
}

func contactsPlanShape(input map[string]any) error {
	if input["Type"] == "ONCALL_SCHEDULE" {
		return Failure("ValidationException", "The simulator has no rotations; create a contact of type PERSONAL or ESCALATION.")
	}
	plan, _ := input["Plan"].(map[string]any)
	if ids, _ := plan["RotationIds"].([]any); len(ids) > 0 {
		return Failure("ValidationException", "The simulator has no rotations; omit RotationIds.")
	}
	stages := contactsStages(input)
	if len(stages) > contactsMaxStages {
		return &fault{kind: "limit", message: fmt.Sprintf("A plan has at most %d stages.", contactsMaxStages)}
	}
	for _, stage := range stages {
		list, _ := stage["Targets"].([]any)
		for _, item := range list {
			if target, _ := item.(map[string]any); len(target) != 1 {
				return Failure("ValidationException", "A target has either ChannelTargetInfo or ContactTargetInfo.")
			}
		}
		if minutes, _ := Number(stage["DurationInMinutes"]); minutes == 0 && len(list) == 0 {
			return Failure("ValidationException", "DurationInMinutes can only be 0 if the stage has a target.")
		}
	}
	return nil
}

// contactsAssociate asks for AssociateContact on the contacts of an escalation
// plan, which the service authorization reference lists for both operations.
func contactsAssociate(q *request) error {
	if q.op.Name != "CreateContact" && q.op.Name != "UpdateContact" {
		return nil
	}
	seen := map[string]bool{}
	for _, stage := range contactsStages(q.input) {
		for _, target := range contactsTargets(stage) {
			if target.contact && !seen[target.arn] {
				seen[target.arn] = true
				if err := q.authorizeAction("ssm-contacts:AssociateContact", target.arn); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func contactsCheckCreate(db querier, r row) error {
	sets, err := list(db, incidentsService, globalScope, incidentsSetKind, "")
	if err != nil {
		return err
	}
	if len(sets) == 0 {
		return Failure("ValidationException", "Incident Manager is not set up; create its replication set with ssm-incidents CreateReplicationSet first.")
	}
	return contactsCheckPlan(db, r)
}

func contactsCheckUpdate(db querier, _, next row) error { return contactsCheckPlan(db, next) }

// contactsCheckPlan requires that every target exists and suits the type.
func contactsCheckPlan(db querier, r row) error {
	escalation := r.Document["Type"] == "ESCALATION"
	for _, stage := range contactsStages(r.Document) {
		targets := contactsTargets(stage)
		if !escalation && len(targets) > contactsMaxTargets {
			return &fault{kind: "limit", message: fmt.Sprintf("A stage has at most %d contact channels.", contactsMaxTargets)}
		}
		for _, target := range targets {
			if target.contact != escalation {
				return Failure("ValidationException", "A PERSONAL contact engages its contact channels, and an ESCALATION plan engages contacts.")
			}
			found, err := findARN(db, contactsModel, target.arn)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			known := err == nil && found.Region == r.Region
			if escalation && !(known && found.Kind == contactsKind && found.Document["Type"] == "PERSONAL") {
				return Failure("ValidationException", "The plan names "+target.arn+", which is no PERSONAL contact of this Region.")
			}
			if !escalation && !(known && found.Kind == contactsChannel && found.Parent == r.ID) {
				return Failure("ValidationException", "The plan names "+target.arn+", which is no contact channel of this contact.")
			}
		}
	}
	_, err := contactsPlanned(db, r, 0)
	return err
}

func contactsPrefixed(input, document map[string]any) bool {
	return strings.HasPrefix(dataText(document["Alias"]), dataText(input["AliasPrefix"]))
}

func contactsTaggable(input map[string]any) error {
	if !strings.Contains(dataText(input["ResourceARN"]), ":contact/") {
		return &fault{kind: "notfound", message: "Only contacts and escalation plans carry tags here."}
	}
	return nil
}

// contactsDelete also deletes the ended engagements of the contact: no other
// operation gives their room back.
func contactsDelete(q *request) (map[string]any, error) {
	return q.contactsChange(contactsKind, "ContactId", func(tx *sql.Tx, r row) error {
		held, err := list(tx, contactsModel, q.region, contactsEngagement, "")
		if err != nil {
			return err
		}
		for _, engagement := range held {
			if engagement.Document["ContactArn"] != r.ARN {
				continue
			}
			state, err := contactsLoad(engagement)
			if err != nil {
				return err
			}
			if state.over(engagement, q.now()) {
				if err := contactsDrop(tx, engagement); err != nil {
					return err
				}
			}
		}
		if err := deleteChildren(tx, contactsModel, q.region, r.ID, []string{contactsChannel}); err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
}

// contactsChange authorizes an operation on the resource that a member names
// by ARN and changes it, after the pages that are due until now.
func (q *request) contactsChange(kind, member string, change func(*sql.Tx, row) error) (map[string]any, error) {
	arn := dataText(q.input[member])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		if err := q.e.contactsSettle(tx, q.region, q.now()); err != nil {
			return err
		}
		r, err := q.contactsRow(tx, kind, arn)
		if err != nil {
			return err
		}
		return change(tx, r)
	})
}

// contactsRow reads a resource of this Region by its ARN.
func (q *request) contactsRow(db querier, kind, arn string) (row, error) {
	r, err := findARN(db, contactsModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != q.region) {
		return row{}, contactsMissing(map[string]string{contactsKind: "contact", contactsChannel: "contact channel", contactsEngagement: "engagement", contactsPage: "page"}[kind], arn)
	}
	return r, err
}

// ---- contact channels ----

func contactsAddress(input map[string]any) error {
	address, _ := input["DeliveryAddress"].(map[string]any)
	return contactsCheckAddress(input["Type"], address)
}

func contactsCheckAddress(channel any, address map[string]any) error {
	format := contactsPhone
	if channel == "EMAIL" {
		format = contactsMail
	}
	if !format.MatchString(dataText(address["SimpleAddress"])) {
		return Failure("ValidationException", fmt.Sprintf("SimpleAddress is no valid address of a channel of type %v.", channel))
	}
	return nil
}

func contactsNewCode(q *request, document map[string]any) {
	document[contactsCode], document[contactsCodeAt] = newID("digits:6", ""), q.now().Format(time.RFC3339Nano)
}

func contactsFirstCode(q *request, _ *sql.Tx, r *row) error {
	if deferred, _ := q.input["DeferActivation"].(bool); !deferred {
		contactsNewCode(q, r.Document)
	}
	return nil
}

// contactsReaddressed asks for a new activation when the address changed: the
// code proved that the contact holds the previous one.
func contactsReaddressed(previous, document map[string]any) error {
	address, _ := document["DeliveryAddress"].(map[string]any)
	before, _ := previous["DeliveryAddress"].(map[string]any)
	if address["SimpleAddress"] != before["SimpleAddress"] {
		document["ActivationStatus"] = "NOT_ACTIVATED"
		delete(document, contactsCode)
	}
	return contactsCheckAddress(document["Type"], address)
}

// contactsSettleFirst creates the pages that were due before a channel changes.
func contactsSettleFirst(q *request, tx *sql.Tx, _ *row) error {
	return q.e.contactsSettle(tx, q.region, q.now())
}

func contactsSendCode(q *request) (map[string]any, error) {
	return q.contactsChange(contactsChannel, "ContactChannelId", func(tx *sql.Tx, r row) error {
		if r.Document["ActivationStatus"] == "ACTIVATED" {
			return Failure("ValidationException", "The contact channel is already activated.")
		}
		contactsNewCode(q, r.Document)
		return updateRow(tx, r)
	})
}

func contactsActivate(q *request) (map[string]any, error) {
	return q.contactsChange(contactsChannel, "ContactChannelId", func(tx *sql.Tx, r row) error {
		if code := dataText(r.Document[contactsCode]); code == "" || code != q.input["ActivationCode"] {
			return Failure("ValidationException", "The activation code is not valid for this contact channel.")
		}
		delete(r.Document, contactsCode)
		r.Document["ActivationStatus"] = "ACTIVATED"
		return updateRow(tx, r)
	})
}

func contactsDeactivate(q *request) (map[string]any, error) {
	return q.contactsChange(contactsChannel, "ContactChannelId", func(tx *sql.Tx, r row) error {
		r.Document["ActivationStatus"] = "NOT_ACTIVATED"
		delete(r.Document, contactsCode)
		return updateRow(tx, r)
	})
}

// ---- engagements ----

// contactsTrack is the engagement plan of one contact as an engagement works
// through it. Times are in milliseconds; Stage is the stage of the escalation
// plan that engaged the contact, or -1 when the contact was engaged itself.
type contactsTrack struct {
	Contact   string         `json:"contact"`
	Stage     int            `json:"stage"`
	Essential bool           `json:"essential,omitempty"`
	Start     int64          `json:"start"`
	End       int64          `json:"end"`
	Steps     []contactsStep `json:"steps,omitempty"`
}

type contactsStep struct {
	At      int64  `json:"at"`
	Channel string `json:"channel"`
}

// contactsState is what an engagement still has to do. End is the end of the
// stages of the escalation plan.
type contactsState struct {
	End    int64           `json:"end"`
	Tracks []contactsTrack `json:"tracks"`
}

func (s contactsState) end() int64 {
	end := s.End
	for _, track := range s.Tracks {
		end = max(end, track.End)
	}
	return end
}

// pages counts what an engagement may still have to page.
func (s contactsState) pages() int {
	n := 0
	for _, track := range s.Tracks {
		n += len(track.Steps)
	}
	return n
}

func (s contactsState) over(r row, now time.Time) bool {
	return r.Document["StopTime"] != nil || s.end() <= now.UnixMilli()
}

func contactsLoad(r row) (contactsState, error) {
	var state contactsState
	if err := json.Unmarshal([]byte(dataText(r.Document[contactsProgress])), &state); err != nil {
		return state, errors.New("stored engagement is corrupt; preserved for explicit repair")
	}
	return state, nil
}

// contactsSave stores the state, when its next step is due and, once nothing
// is left at now, when the engagement ended.
func contactsSave(r *row, state contactsState, now int64) error {
	text, err := json.Marshal(state)
	if err != nil {
		return err
	}
	r.Document[contactsProgress], r.Document[contactsEnds], r.Document[contactsLeft] = string(text), state.end(), state.pages()
	delete(r.Document, contactsDue)
	due := int64(math.MaxInt64)
	for _, track := range state.Tracks {
		for _, step := range track.Steps {
			due = min(due, step.At)
		}
	}
	if due < math.MaxInt64 {
		r.Document[contactsDue] = due
	}
	if r.Document["StopTime"] == nil && state.end() <= now {
		r.Document["StopTime"] = contactsTime(state.end())
	}
	return nil
}

func contactsTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func contactsMinutes(stage map[string]any) int64 {
	minutes, _ := Number(stage["DurationInMinutes"])
	return int64(minutes) * time.Minute.Milliseconds()
}

func contactsPlanTrack(contact row, stage int, essential bool, start int64) contactsTrack {
	track := contactsTrack{Contact: contact.ARN, Stage: stage, Essential: essential, Start: start, End: start}
	for _, s := range contactsStages(contact.Document) {
		for _, target := range contactsTargets(s) {
			track.Steps = append(track.Steps, contactsStep{At: track.End, Channel: target.arn})
		}
		track.End += contactsMinutes(s)
	}
	return track
}

// contactsPlanned lays out all stages of an engagement that starts now. It
// refuses a plan with more pages than one engagement may have, when the plan is
// stored and again at the start: the plans of its contacts may have grown.
func contactsPlanned(db querier, contact row, now int64) (contactsState, error) {
	if contact.Document["Type"] != "ESCALATION" {
		return contactsState{End: now, Tracks: []contactsTrack{contactsPlanTrack(contact, -1, false, now)}}, nil
	}
	state, size := contactsState{End: now}, 0
	for i, stage := range contactsStages(contact.Document) {
		for _, target := range contactsTargets(stage) {
			person, err := findARN(db, contactsModel, target.arn)
			if errors.Is(err, sql.ErrNoRows) {
				continue // DeleteContact leaves the contact in the plans that name it.
			}
			if err != nil {
				return state, err
			}
			track := contactsPlanTrack(person, i, target.essential, state.End)
			if size += max(1, len(track.Steps)); size > contactsMaxSteps {
				return state, Failure("ValidationException", fmt.Sprintf("The simulator engages at most %d contact channels in all stages of one plan, those of its contacts included.", contactsMaxSteps))
			}
			state.Tracks = append(state.Tracks, track)
		}
		state.End += contactsMinutes(stage)
	}
	return state, nil
}

// contactsEngage starts an engagement of a contact in the caller's transaction.
// document holds the members of StartEngagement that describe the message.
func (e *Engine) contactsEngage(tx *sql.Tx, contact row, document map[string]any, now time.Time) (string, error) {
	state, err := contactsPlanned(tx, contact, now.UnixMilli())
	if err != nil {
		return "", err
	}
	if err := contactsMakeRoom(tx, contact.Region, state.pages(), now); err != nil {
		return "", err
	}
	id := newID("uuid", "")
	r := row{Service: contactsModel, Region: contact.Region, Kind: contactsEngagement, ID: id, Name: id, Tags: map[string]string{}, Document: document,
		ARN: "arn:aws:ssm-contacts:" + contact.Region + ":" + e.cfg.Account + ":engagement/" + contact.Name + "/" + id}
	document["EngagementArn"], document["ContactArn"], document["StartTime"] = r.ARN, contact.ARN, now.Format(time.RFC3339Nano)
	if r.Seq, err = nextSeq(tx); err != nil {
		return "", err
	}
	if err := e.contactsRun(tx, &r, state, now); err != nil {
		return "", err
	}
	return r.ARN, insertUnchecked(tx, r)
}

func contactsDrop(tx *sql.Tx, engagement row) error {
	if err := deleteChildren(tx, contactsModel, engagement.Region, engagement.ID, []string{contactsPage}); err != nil {
		return err
	}
	return deleteRow(tx, engagement)
}

// contactsMakeRoom deletes the oldest ended engagements until the Region has
// room for a new one with its pages. One request may start 250 engagements, so
// SQLite reads the 200 that the Region may have without decoding them here.
func contactsMakeRoom(tx *sql.Tx, region string, pages int, now time.Time) error {
	type engagement struct {
		id    string
		over  bool
		pages int
	}
	rows, err := tx.Query(`SELECT id, json_extract(document,'$.StopTime') IS NOT NULL OR json_extract(document,'$.`+contactsEnds+`')<=?,
 json_extract(document,'$.`+contactsLeft+`') + (SELECT count(*) FROM aws_catalog_resources p WHERE p.service=e.service AND p.region=e.region AND p.kind=? AND p.parent=e.id)
 FROM aws_catalog_resources e WHERE service=? AND region=? AND kind=? ORDER BY seq`, now.UnixMilli(), contactsPage, contactsModel, region, contactsEngagement)
	if err != nil {
		return err
	}
	var held []engagement
	for rows.Next() {
		var one engagement
		if err := rows.Scan(&one.id, &one.over, &one.pages); err != nil {
			return errors.Join(err, rows.Close())
		}
		held, pages = append(held, one), pages+one.pages
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	count := len(held)
	full := func() bool { return count >= contactsMaxEngagements || pages > contactsMaxPages }
	for _, one := range held {
		if !full() {
			return nil
		}
		if !one.over {
			continue
		}
		oldest, err := findBy(tx, contactsModel, region, contactsEngagement, "", one.id, "id")
		if err != nil {
			return err
		}
		if err := contactsDrop(tx, oldest); err != nil {
			return err
		}
		count, pages = count-1, pages-one.pages
	}
	if full() {
		return Failure("ValidationException", fmt.Sprintf("The simulator keeps %d engagements with %d pages per Region, and too few of them have ended; stop one first.", contactsMaxEngagements, contactsMaxPages))
	}
	return nil
}

// contactsSettle creates every page of a Region that is due until now. An
// operation that reads pages or changes what decides them runs it first, so the
// result is the same as if the pages had been created at their time. It leaves
// the budget alone: contactsMakeRoom has limited these pages, and a refusal here
// would also stop the operations that give room back.
func (e *Engine) contactsSettle(tx *sql.Tx, region string, now time.Time) error {
	rows, err := listWhere(tx, contactsIsDue, contactsModel, region, contactsEngagement, now.UnixMilli())
	if err != nil {
		return err
	}
	for _, r := range rows {
		state, err := contactsLoad(r)
		if err != nil {
			return err
		}
		if err := e.contactsRun(tx, &r, state, now); err != nil {
			return err
		}
		if err := updateUnchecked(tx, r); err != nil {
			return err
		}
	}
	return nil
}

const contactsIsDue = "service=? AND region=? AND kind=? AND json_extract(document,'$." + contactsDue + "')<=?"

// contactsRun creates the pages of one engagement that are due and keeps the
// rest. The caller answers for the budget.
func (e *Engine) contactsRun(tx *sql.Tx, engagement *row, state contactsState, now time.Time) error {
	type page struct {
		contactsStep
		track contactsTrack
	}
	var due []page
	for i, track := range state.Tracks {
		later := []contactsStep{}
		for _, step := range track.Steps {
			if step.At <= now.UnixMilli() {
				due = append(due, page{step, track})
			} else {
				later = append(later, step)
			}
		}
		state.Tracks[i].Steps = later
	}
	slices.SortStableFunc(due, func(a, b page) int { return cmp.Compare(a.At, b.At) })
	for _, p := range due {
		channel, err := findARN(tx, contactsModel, p.Channel)
		if errors.Is(err, sql.ErrNoRows) || err == nil && channel.Document["ActivationStatus"] != "ACTIVATED" {
			continue
		}
		if err != nil {
			return err
		}
		id := newID("uuid", "")
		r := row{Service: contactsModel, Region: engagement.Region, Kind: contactsPage, Parent: engagement.ID, ID: id, Name: id, Tags: map[string]string{},
			ARN: "arn:aws:ssm-contacts:" + engagement.Region + ":" + e.cfg.Account + ":page/" + channel.Parent + "/" + id}
		r.Document = map[string]any{"PageArn": r.ARN, "EngagementArn": engagement.ARN, "ContactArn": p.track.Contact,
			contactsAt: contactsTime(p.At), contactsOn: channel.ARN, contactsStage: p.track.Stage, contactsCode: newID("digits:6", ""),
			"simulatorType": channel.Document["Type"], "simulatorAddress": channel.Document["DeliveryAddress"]}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertUnchecked(tx, r); err != nil {
			return err
		}
	}
	return contactsSave(engagement, state, now.UnixMilli())
}

func contactsStart(q *request) (map[string]any, error) {
	arn := dataText(q.input["ContactId"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var started string
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.e.contactsSettle(tx, q.region, q.now()); err != nil {
			return err
		}
		held, err := list(tx, contactsModel, q.region, contactsEngagement, "")
		if err != nil {
			return err
		}
		replay, err := q.incidentsReplay(held, "IdempotencyToken")
		if err != nil {
			return err
		}
		if replay != nil {
			started = replay.ARN
			return nil
		}
		contact, err := q.contactsRow(tx, contactsKind, arn)
		if err != nil {
			return err
		}
		document := map[string]any{}
		for _, member := range []string{"Sender", "Subject", "Content", "PublicSubject", "PublicContent", "IncidentId"} {
			if value, ok := q.input[member]; ok {
				document[member] = value
			}
		}
		q.incidentsSeal(document, "IdempotencyToken")
		started, err = q.e.contactsEngage(tx, contact, document, q.now())
		return cmp.Or(err, withinBudget(tx)) // Once for the engagement and all its pages.
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"EngagementArn": started}, nil
}

func contactsStop(q *request) (map[string]any, error) {
	return q.contactsChange(contactsEngagement, "EngagementId", func(tx *sql.Tx, r row) error {
		state, err := contactsLoad(r)
		if err != nil || r.Document["StopTime"] != nil || state.end() <= q.now().UnixMilli() {
			return err // An engagement that has ended stays as it is.
		}
		if reason, ok := q.input["Reason"]; ok {
			r.Document[contactsReason] = reason
		}
		if err := contactsSave(&r, contactsState{End: q.now().UnixMilli()}, q.now().UnixMilli()); err != nil {
			return err
		}
		return updateUnchecked(tx, r) // It drops the remaining stages, so it must work without room.
	})
}

// contactsAcknowledged ends the stages of a contact that read a page, and the
// later stages of the escalation plan that marked the contact as essential.
func contactsAcknowledged(state contactsState, contact string, now int64) contactsState {
	stops := false
	for i := range state.Tracks {
		if track := &state.Tracks[i]; track.Contact == contact {
			stops = stops || track.Essential && track.Start <= now
			track.Steps, track.End = nil, min(track.End, now)
		}
	}
	if stops {
		state.End = min(state.End, now)
		state.Tracks = slices.DeleteFunc(state.Tracks, func(track contactsTrack) bool { return track.Start > now })
	}
	return state
}

func contactsAccept(q *request) (map[string]any, error) {
	return q.contactsChange(contactsPage, "PageId", func(tx *sql.Tx, r row) error {
		if channel, sent := q.input["ContactChannelId"]; sent && channel != r.Document[contactsOn] {
			return Failure("ValidationException", "The page did not go to this contact channel.")
		}
		if q.input["AcceptCodeValidation"] != "IGNORE" && q.input["AcceptCode"] != r.Document[contactsCode] {
			return Failure("ValidationException", "The accept code does not match the code of the page.")
		}
		accept := dataText(q.input["AcceptType"])
		member := map[string]string{"DELIVERED": "DeliveryTime", "READ": "ReadTime"}[accept]
		if r.Document[member] != nil {
			return nil
		}
		now := q.now().Format(time.RFC3339Nano)
		receipt := map[string]any{"ContactChannelArn": r.Document[contactsOn], "ReceiptType": accept, "ReceiptTime": now}
		if note, ok := q.input["Note"]; ok {
			receipt["ReceiptInfo"] = note
		}
		receipts, _ := r.Document[contactsReceipts].([]any)
		r.Document[member], r.Document[contactsReceipts] = now, append(receipts, receipt)
		if err := updateRow(tx, r); err != nil || accept != "READ" {
			return err
		}
		engagement, err := findBy(tx, contactsModel, q.region, contactsEngagement, "", r.Parent, "id")
		if err != nil {
			return err
		}
		state, err := contactsLoad(engagement)
		if err != nil {
			return err
		}
		state = contactsAcknowledged(state, dataText(r.Document["ContactArn"]), q.now().UnixMilli())
		if err := contactsSave(&engagement, state, q.now().UnixMilli()); err != nil {
			return err
		}
		return updateRow(tx, engagement)
	})
}

// ---- reads ----

// contactsRead authorizes a read and creates the pages that are due.
func (q *request) contactsRead(resource string) error {
	if err := q.authorize(resource); err != nil {
		return err
	}
	due, err := listWhere(q.e.store.db, contactsIsDue, contactsModel, q.region, contactsEngagement, q.now().UnixMilli())
	if err != nil || len(due) == 0 {
		return err
	}
	return q.commit(func(tx *sql.Tx) error { return q.e.contactsSettle(tx, q.region, q.now()) })
}

// contactsEnded shows an engagement as it is now: its last stage may have ended
// since the last change.
func (q *request) contactsEnded(r row) (row, error) {
	if r.Document["StopTime"] == nil {
		state, err := contactsLoad(r)
		if err != nil {
			return r, err
		}
		if state.end() <= q.now().UnixMilli() {
			r.Document["StopTime"] = contactsTime(state.end())
		}
	}
	return r, nil
}

func contactsDescribeEngagement(q *request) (map[string]any, error) {
	arn := dataText(q.input["EngagementId"])
	if err := q.contactsRead(arn); err != nil {
		return nil, err
	}
	r, err := q.contactsRow(q.e.store.db, contactsEngagement, arn)
	if err != nil {
		return nil, err
	}
	if r, err = q.contactsEnded(r); err != nil {
		return nil, err
	}
	return q.incidentsEncode(q.official.Output, r.Document).(map[string]any), nil
}

func contactsListEngagements(q *request) (map[string]any, error) {
	if err := q.contactsRead("*"); err != nil {
		return nil, err
	}
	rows, err := list(q.e.store.db, contactsModel, q.region, contactsEngagement, "")
	if err != nil {
		return nil, err
	}
	window, _ := q.input["TimeRangeValue"].(map[string]any)
	from, hasFrom := window["StartTime"].(time.Time)
	to, hasTo := window["EndTime"].(time.Time)
	incident, filtered := q.input["IncidentId"]
	matched := []row{}
	for _, r := range rows {
		started, err := time.Parse(time.RFC3339Nano, dataText(r.Document["StartTime"]))
		if err != nil {
			return nil, err
		}
		if !(filtered && incident != r.Document["IncidentId"] || hasFrom && started.Before(from) || hasTo && started.After(to)) {
			matched = append(matched, r)
		}
	}
	return q.contactsNewest(matched, "Engagements", func(r row) (any, error) {
		r, err := q.contactsEnded(r)
		return q.incidentsEncode("Engagement", r.Document), err
	})
}

// contactsNewest answers one page of rows that are in the order of their
// creation, newest first. The token names the last row shown, so an engagement
// that begins between two requests moves nothing.
func (q *request) contactsNewest(rows []row, member string, view func(row) (any, error)) (map[string]any, error) {
	inputToken, outputToken, limitKey := q.pagination()
	scope := fingerprint(q.input, inputToken, limitKey)
	before := int64(math.MaxInt64)
	if text := dataText(q.input[inputToken]); text != "" {
		last, ok := pageAfter(text, q.op.Name, q.region, scope)
		if !ok {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
		before = last
	}
	limit := 100
	if n, ok := q.input[limitKey].(int64); ok && n > 0 {
		limit = int(n)
	}
	out, items, last := map[string]any{}, []any{}, int64(0)
	for _, r := range slices.Backward(rows) {
		if r.Seq >= before {
			continue
		}
		if len(items) == limit {
			out[outputToken] = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		item, err := view(r)
		if err != nil {
			return nil, err
		}
		items, last = append(items, item), r.Seq
	}
	out[member] = items
	return out, nil
}

// contactsPageView adds what a page shares with its engagement.
func (q *request) contactsPageView(shape string, page, engagement row) any {
	for _, member := range []string{"Sender", "Subject", "Content", "PublicSubject", "PublicContent", "IncidentId"} {
		if value, ok := engagement.Document[member]; ok {
			page.Document[member] = value
		}
	}
	return q.incidentsEncode(shape, page.Document)
}

func (q *request) contactsEngagementOf(page row) (row, error) {
	return findBy(q.e.store.db, contactsModel, q.region, contactsEngagement, "", page.Parent, "id")
}

func contactsDescribePage(q *request) (map[string]any, error) {
	r, err := q.contactsPageRow()
	if err != nil {
		return nil, err
	}
	engagement, err := q.contactsEngagementOf(r)
	if err != nil {
		return nil, err
	}
	return q.contactsPageView(q.official.Output, r, engagement).(map[string]any), nil
}

func (q *request) contactsPageRow() (row, error) {
	arn := dataText(q.input["PageId"])
	if err := q.contactsRead(arn); err != nil {
		return row{}, err
	}
	return q.contactsRow(q.e.store.db, contactsPage, arn)
}

func contactsListPages(q *request) (map[string]any, error) {
	kind, member := contactsKind, "ContactId"
	if q.op.Name == "ListPagesByEngagement" {
		kind, member = contactsEngagement, "EngagementId"
	}
	arn := dataText(q.input[member])
	if err := q.contactsRead(arn); err != nil {
		return nil, err
	}
	if _, err := q.contactsRow(q.e.store.db, kind, arn); err != nil {
		return nil, err
	}
	rows, err := listRegion(q.e.store.db, contactsModel, q.region, contactsPage)
	if err != nil {
		return nil, err
	}
	rows = slices.DeleteFunc(rows, func(r row) bool { return r.Document["ContactArn"] != arn && r.Document["EngagementArn"] != arn })
	engagements := map[string]row{}
	return q.contactsNewest(rows, "Pages", func(r row) (any, error) {
		engagement, read := engagements[r.Parent]
		if !read {
			if engagement, err = q.contactsEngagementOf(r); err != nil {
				return nil, err
			}
			engagements[r.Parent] = engagement
		}
		return q.contactsPageView("Page", r, engagement), nil
	})
}

func contactsListReceipts(q *request) (map[string]any, error) {
	r, err := q.contactsPageRow()
	if err != nil {
		return nil, err
	}
	receipts, _ := r.Document[contactsReceipts].([]any)
	items := []any{}
	for _, receipt := range receipts {
		items = append(items, q.incidentsEncode("Receipt", receipt))
	}
	return q.incidentsPaged(items, "Receipts")
}

// contactsListResolutions names the escalation plan and the contact that one of
// its stages led to, or the contact alone when it was engaged itself.
func contactsListResolutions(q *request) (map[string]any, error) {
	r, err := q.contactsPageRow()
	if err != nil {
		return nil, err
	}
	person := map[string]any{"ContactArn": r.Document["ContactArn"], "Type": "PERSONAL"}
	items := []any{person}
	if stage, _ := Number(r.Document[contactsStage]); stage >= 0 {
		engagement, err := q.contactsEngagementOf(r)
		if err != nil {
			return nil, err
		}
		person["StageIndex"] = int64(stage)
		items = []any{map[string]any{"ContactArn": engagement.Document["ContactArn"], "Type": "ESCALATION"}, person}
	}
	return q.incidentsPaged(items, "PageResolutions")
}

// ---- the messages nobody sends ----

// ContactMessage is an activation code or a page that Incident Manager would
// send to a contact channel. The simulator keeps it instead.
type ContactMessage struct {
	Kind       string `json:"kind"` // ACTIVATION_CODE or PAGE
	ARN        string `json:"arn"`  // of the channel to activate, or of the page
	ContactARN string `json:"contactArn"`
	ChannelARN string `json:"contactChannelArn"`
	Channel    string `json:"channelType"`
	Address    string `json:"address"`
	Subject    string `json:"subject,omitempty"`
	Content    string `json:"content,omitempty"`
	Code       string `json:"code"`
	At         string `json:"at"`
	Sent       bool   `json:"sent"` // always false
}

// ContactMessages lists the open activation codes and the pages of a Region,
// newest first.
func (e *Engine) ContactMessages(ctx context.Context, region string) ([]ContactMessage, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := e.contactsSettle(tx, region, e.cfg.Now().UTC().Truncate(time.Millisecond)); err != nil {
		return nil, err
	}
	messages := []ContactMessage{}
	channels, err := listRegion(tx, contactsModel, region, contactsChannel)
	if err != nil {
		return nil, err
	}
	for _, r := range channels {
		if code := dataText(r.Document[contactsCode]); code != "" {
			address, _ := r.Document["DeliveryAddress"].(map[string]any)
			messages = append(messages, ContactMessage{Kind: "ACTIVATION_CODE", ARN: r.ARN, ContactARN: dataText(r.Document["ContactArn"]), ChannelARN: r.ARN,
				Channel: dataText(r.Document["Type"]), Address: dataText(address["SimpleAddress"]), Code: code, At: dataText(r.Document[contactsCodeAt])})
		}
	}
	engagements := map[string]map[string]any{}
	held, err := list(tx, contactsModel, region, contactsEngagement, "")
	if err != nil {
		return nil, err
	}
	for _, r := range held {
		engagements[r.ID] = r.Document
	}
	pages, err := listRegion(tx, contactsModel, region, contactsPage)
	if err != nil {
		return nil, err
	}
	for _, r := range pages {
		// The documentation keeps the secure text off SMS.
		subject, content := "Subject", "Content"
		if r.Document["simulatorType"] == "SMS" {
			subject, content = "PublicSubject", "PublicContent"
		}
		address, _ := r.Document["simulatorAddress"].(map[string]any)
		messages = append(messages, ContactMessage{Kind: "PAGE", ARN: r.ARN, ContactARN: dataText(r.Document["ContactArn"]), ChannelARN: dataText(r.Document[contactsOn]),
			Channel: dataText(r.Document["simulatorType"]), Address: dataText(address["SimpleAddress"]), Subject: dataText(engagements[r.Parent][subject]),
			Content: dataText(engagements[r.Parent][content]), Code: dataText(r.Document[contactsCode]), At: dataText(r.Document[contactsAt])})
	}
	slices.SortStableFunc(messages, func(a, b ContactMessage) int {
		at, _ := time.Parse(time.RFC3339Nano, a.At)
		bt, _ := time.Parse(time.RFC3339Nano, b.At)
		return bt.Compare(at)
	})
	return messages, tx.Commit()
}
