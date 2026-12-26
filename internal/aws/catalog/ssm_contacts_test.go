package catalog

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func (h *harness) contacts(op string, input map[string]any) reply {
	h.t.Helper()
	return h.json1("ssm-contacts", op, input)
}

// contactOK runs an operation of Incident Manager Contacts that must succeed.
func (h *harness) contactOK(op string, input map[string]any) map[string]any {
	h.t.Helper()
	got := h.contacts(op, input)
	expect(h.t, got, 200, "")
	return got.body
}

func (h *harness) messages() []ContactMessage {
	h.t.Helper()
	got, err := h.engine.ContactMessages(h.t.Context(), "us-east-1")
	if err != nil {
		h.t.Fatal(err)
	}
	return got
}

func contactStage(minutes int, targets ...map[string]any) map[string]any {
	list := []any{}
	for _, target := range targets {
		list = append(list, target)
	}
	return map[string]any{"DurationInMinutes": minutes, "Targets": list}
}

func toChannel(arn string) map[string]any {
	return map[string]any{"ChannelTargetInfo": map[string]any{"ContactChannelId": arn}}
}

func toContact(arn string, essential bool) map[string]any {
	return map[string]any{"ContactTargetInfo": map[string]any{"ContactId": arn, "IsEssential": essential}}
}

func contactPlan(stages ...map[string]any) map[string]any {
	list := []any{}
	for _, s := range stages {
		list = append(list, s)
	}
	return map[string]any{"Stages": list}
}

// person creates a contact whose email is paged at once and whose phone gets a
// text message ten minutes later. Both channels are activated with the codes
// that only the operator can read.
func (h *harness) person(alias string) (contact, email string) {
	h.t.Helper()
	contact = str(h.contactOK("CreateContact", map[string]any{"Alias": alias, "Type": "PERSONAL", "Plan": contactPlan()})["ContactArn"])
	channel := func(kind, address string) string {
		arn := str(h.contactOK("CreateContactChannel", map[string]any{"ContactId": contact, "Name": kind, "Type": kind, "DeliveryAddress": map[string]any{"SimpleAddress": address}})["ContactChannelArn"])
		code := h.messages()[0]
		if code.Kind != "ACTIVATION_CODE" || code.ChannelARN != arn || code.Address != address || code.Sent {
			h.t.Fatalf("activation code %+v", code)
		}
		expect(h.t, h.contacts("ActivateContactChannel", map[string]any{"ContactChannelId": arn, "ActivationCode": code.Code + "0"}), 400, "ValidationException")
		h.contactOK("ActivateContactChannel", map[string]any{"ContactChannelId": arn, "ActivationCode": code.Code})
		return arn
	}
	email, phone := channel("EMAIL", alias+"@example.test"), channel("SMS", "+819012345678")
	h.contactOK("UpdateContact", map[string]any{"ContactId": contact, "Plan": contactPlan(contactStage(10, toChannel(email)), contactStage(5, toChannel(phone)))})
	return contact, email
}

func (h *harness) pages(engagement string) []map[string]any {
	h.t.Helper()
	out := []map[string]any{}
	for _, page := range h.contactOK("ListPagesByEngagement", map[string]any{"EngagementId": engagement})["Pages"].([]any) {
		out = append(out, page.(map[string]any))
	}
	return out
}

func TestContactPlansPageChannelsAtTheirStageUntilSomebodyAccepts(t *testing.T) {
	h := incHarness(t)
	expect(t, h.contacts("CreateContact", map[string]any{"Alias": "early", "Type": "PERSONAL", "Plan": contactPlan()}), 400, "ValidationException")
	incSet(t, h, "us-east-1")
	first, _ := h.person("first")
	second, email := h.person("second")
	chain := str(h.contactOK("CreateContact", map[string]any{"Alias": "chain", "Type": "ESCALATION",
		"Plan": contactPlan(contactStage(15, toContact(first, true)), contactStage(5, toContact(second, false)))})["ContactArn"])
	begin := h.now
	start := func() string {
		return str(h.contactOK("StartEngagement", map[string]any{"ContactId": chain, "Sender": "s", "Subject": "secret", "Content": "secret text", "PublicSubject": "open", "PublicContent": "open text"})["EngagementArn"])
	}

	// Without an answer each channel is paged once, at the time of its stage.
	lost := start()
	if got := h.pages(lost); len(got) != 1 || got[0]["ContactArn"] != first || got[0]["SentTime"] != nil {
		t.Fatalf("pages at the start %v", got)
	}
	h.now = begin.Add(time.Hour)
	if got := h.pages(lost); len(got) != 4 || got[1]["ContactArn"] != second {
		t.Fatalf("pages after all stages %v", got)
	}
	texts := h.messages()
	if len(texts) != 4 || texts[0].Channel != "SMS" || texts[0].Content != "open text" || texts[3].Content != "secret text" ||
		texts[3].At != begin.Format(time.RFC3339Nano) || texts[1].ChannelARN != email || texts[1].At != begin.Add(15*time.Minute).Format(time.RFC3339Nano) {
		t.Fatalf("messages %+v", texts)
	}
	if got := h.contactOK("DescribeEngagement", map[string]any{"EngagementId": lost}); fmt.Sprint(got["StopTime"]) != fmt.Sprint(begin.Add(30*time.Minute).Unix()) {
		t.Fatalf("the engagement ends with the last stage of the second contact: %v", got)
	}

	// The first contact is essential: when they read the page, nobody else is paged.
	begin = h.now
	found := start()
	page := str(h.pages(found)[0]["PageArn"])
	code := h.messages()[0].Code
	h.now = begin.Add(5 * time.Minute)
	expect(t, h.contacts("AcceptPage", map[string]any{"PageId": page, "AcceptType": "READ", "AcceptCode": "0"}), 400, "ValidationException")
	h.contactOK("AcceptPage", map[string]any{"PageId": page, "AcceptType": "READ", "AcceptCode": code, "Note": "on it"})
	h.now = begin.Add(time.Hour)
	if got := h.pages(found); len(got) != 1 || got[0]["DeliveryTime"] != nil {
		t.Fatalf("pages after the answer %v", got)
	}
	if got := h.contactOK("DescribeEngagement", map[string]any{"EngagementId": found}); fmt.Sprint(got["StopTime"]) != fmt.Sprint(begin.Add(5*time.Minute).Unix()) {
		t.Fatalf("the answer ends the engagement: %v", got)
	}
	receipts := h.contactOK("ListPageReceipts", map[string]any{"PageId": page})["Receipts"].([]any)
	if len(receipts) != 1 || receipts[0].(map[string]any)["ReceiptType"] != "READ" || receipts[0].(map[string]any)["ReceiptInfo"] != "on it" {
		t.Fatalf("receipts %v", receipts)
	}

	// StopEngagement and a deactivated channel page nobody.
	begin = h.now
	stopped := start()
	h.contactOK("StopEngagement", map[string]any{"EngagementId": stopped})
	h.contactOK("DeactivateContactChannel", map[string]any{"ContactChannelId": email})
	silent := str(h.contactOK("StartEngagement", map[string]any{"ContactId": second, "Sender": "s", "Subject": "s", "Content": "c"})["EngagementArn"])
	h.now = begin.Add(time.Hour)
	if a, b := h.pages(stopped), h.pages(silent); len(a) != 1 || len(b) != 1 {
		t.Fatalf("stopped %v, without email %v", a, b)
	}

	// Rotations need schedules that the simulator does not have.
	expect(t, h.contacts("CreateContact", map[string]any{"Alias": "shift", "Type": "ONCALL_SCHEDULE", "Plan": map[string]any{"RotationIds": []any{}}}), 400, "ValidationException")
	expect(t, h.contacts("ListRotations", map[string]any{}), 501, "UnknownOperationException")
}

// exhaust leaves less room in the metadata budget than a page needs.
func (h *harness) exhaust() {
	h.t.Helper()
	tx, err := h.db.Begin()
	if err != nil {
		h.t.Fatal(err)
	}
	defer tx.Rollback()
	held, err := storedBytes(tx)
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO aws_catalog_resources("+columns+") VALUES('filler','','','','x','x','x',?,'{}',0,1)", strings.Repeat("x", int(maxStoredBytes-held)-100)); err != nil {
		h.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		h.t.Fatal(err)
	}
}

func TestContactEngagementsAreLimitedBeforeTheyStartAndGiveTheirRoomBack(t *testing.T) {
	h := incHarness(t)
	incSet(t, h, "us-east-1")
	busy, email := h.person("busy")
	phone := str(h.contactOK("GetContact", map[string]any{"ContactId": busy})["Plan"].(map[string]any)["Stages"].([]any)[1].(map[string]any)["Targets"].([]any)[0].(map[string]any)["ChannelTargetInfo"].(map[string]any)["ContactChannelId"])
	stages := []map[string]any{}
	for range contactsMaxStages {
		stages = append(stages, contactStage(0, toChannel(email), toChannel(phone), toChannel(email)))
	}
	h.contactOK("UpdateContact", map[string]any{"ContactId": busy, "Plan": contactPlan(stages...)})
	// Ten stages with two channels each make 20 pages, so five stages of an
	// escalation plan reach the limit of 100. All are due after an hour.
	chain := func(alias string, times int) reply {
		stages := []map[string]any{contactStage(30), contactStage(30)}
		for range times {
			stages = append(stages, contactStage(0, toContact(busy, false), toContact(busy, false)))
		}
		return h.contacts("CreateContact", map[string]any{"Alias": alias, "Type": "ESCALATION", "Plan": contactPlan(append(stages, contactStage(5))...)})
	}
	expect(t, chain("more", 6), 400, "ValidationException")
	most := chain("most", 5)
	expect(t, most, 200, "")
	start := func() reply {
		return h.contacts("StartEngagement", map[string]any{"ContactId": most.body["ContactArn"], "Sender": "s", "Subject": "s", "Content": "c"})
	}
	engagements := []string{}
	for range contactsMaxPages / contactsMaxSteps {
		started := start()
		expect(t, started, 200, "")
		engagements = append(engagements, str(started.body["EngagementArn"]))
	}
	expect(t, start(), 400, "ValidationException")

	// The pages come at their time without room in the budget, and stopping and
	// deleting still work.
	h.exhaust()
	h.now = h.now.Add(time.Hour)
	began := time.Now()
	if got := len(h.messages()); got != contactsMaxPages {
		t.Fatalf("%d pages", got)
	}
	t.Logf("%d pages created in %v", contactsMaxPages, time.Since(began))
	expect(t, start(), 400, "ValidationException")
	first := h.contactOK("ListPagesByContact", map[string]any{"ContactId": busy, "MaxResults": 7})
	second := h.contactOK("ListPagesByContact", map[string]any{"ContactId": busy, "MaxResults": 7, "NextToken": first["NextToken"]})
	if a, b := first["Pages"].([]any), second["Pages"].([]any); len(a) != 7 || len(b) != 7 || a[6].(map[string]any)["PageArn"] == b[0].(map[string]any)["PageArn"] {
		t.Fatalf("pages %v, then %v", a, b)
	}
	for _, engagement := range engagements {
		h.contactOK("StopEngagement", map[string]any{"EngagementId": engagement})
	}
	h.contactOK("DeleteContact", map[string]any{"ContactId": most.body["ContactArn"]})
	if got := h.messages(); len(got) != 0 {
		t.Fatalf("%d messages remain", len(got))
	}
}

func TestDeletingTheReplicationSetForgetsTheTokensOfContacts(t *testing.T) {
	h := incHarness(t)
	set := incSet(t, h, "us-east-1")
	h.contactOK("CreateContact", map[string]any{"Alias": "before", "Type": "PERSONAL", "Plan": contactPlan(), "IdempotencyToken": "token"})
	expect(t, h.rest("ssm-incidents", "POST", "/deleteReplicationSet?arn="+url.QueryEscape(set), nil), 204, "")
	incSet(t, h, "us-east-1")
	h.contactOK("CreateContact", map[string]any{"Alias": "after", "Type": "PERSONAL", "Plan": contactPlan(), "IdempotencyToken": "token"})
}
