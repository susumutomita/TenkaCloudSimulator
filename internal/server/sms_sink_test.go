package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

const smsSinkEast = smsSinkPrefix + "us-east-1/messages"

// smsOperation sends one End User Messaging SMS operation through the whole
// server as the client's identity.
func smsOperation(c sesDomainClient, op, body string, status int) map[string]any {
	c.t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body))
	r.Header.Set("X-Simulator-Token", c.token)
	r.Header.Set("X-Simulator-Region", c.region)
	r.Header.Set("X-Amz-Target", "PinpointSMSVoiceV2."+op)
	r.Header.Set("Content-Type", "application/x-amz-json-1.0")
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	if w.Code != status {
		c.t.Fatalf("%s expected %d got %d: %s", op, status, w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		c.t.Fatalf("%s answered %q", op, w.Body.String())
	}
	return out
}

func smsSinkMessages(c sesDomainClient) []map[string]any {
	c.t.Helper()
	var result struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(c.call("", "GET", smsSinkEast, "", 200), &result); err != nil || result.Messages == nil {
		c.t.Fatal("invalid local SMS sink list", err)
	}
	return result.Messages
}

func TestSMSSinkIsReadByTheTeamOperatorOnlyAndParticipantsFollowTheirPolicy(t *testing.T) {
	directory := t.TempDir()
	owner, closeOwner := openSESDomainClient(t, filepath.Join(directory, "a.db"), "a")
	defer func() { _ = closeOwner() }()
	peer, closePeer := openSESDomainClient(t, filepath.Join(directory, "b.db"), "b")
	defer func() { _ = closePeer() }()

	smsOperation(owner, "RequestSenderId", `{"SenderId":"Shop","IsoCountryCode":"AT","MessageTypes":["TRANSACTIONAL"]}`, 200)
	pool := smsOperation(owner, "CreatePool", `{"OriginationIdentity":"Shop","IsoCountryCode":"AT","MessageType":"TRANSACTIONAL"}`, 200)["PoolId"].(string)
	send := func(c sesDomainClient, origin string, status int) map[string]any {
		t.Helper()
		return smsOperation(c, "SendTextMessage", fmt.Sprintf(`{"DestinationPhoneNumber":"+43676800442031","OriginationIdentity":%q,"MessageBody":"code 1234","MessageFeedbackEnabled":true}`, origin), status)
	}
	first := send(owner, pool, 200)["MessageId"].(string)
	second := send(owner, "Shop", 200)["MessageId"].(string)
	messages := smsSinkMessages(owner)
	if len(messages) != 2 || messages[0]["messageId"] != second || messages[1]["messageId"] != first || messages[1]["body"] != "code 1234" ||
		messages[1]["statusDescription"] == nil || messages[1]["feedback"] != "PENDING" || messages[1]["country"] != "AT" ||
		messages[1]["pool"] != "arn:aws:sms-voice:us-east-1:000000000000:pool/"+pool || messages[0]["pool"] != nil {
		t.Fatalf("sink list %v", messages)
	}
	var one map[string]any
	if err := json.Unmarshal(owner.call("", "GET", smsSinkEast+"/"+first, "", 200), &one); err != nil || one["messageId"] != first || one["originationIdentity"] != "arn:aws:sms-voice:us-east-1:000000000000:sender-id/Shop/AT" {
		t.Fatalf("sink message %v %v", one, err)
	}
	// Another team's process, another Region and malformed paths see nothing.
	if len(smsSinkMessages(peer)) != 0 {
		t.Fatal("the peer team saw the messages")
	}
	peer.call("", "GET", smsSinkEast+"/"+first, "", 404)
	owner.call("", "GET", strings.Replace(smsSinkEast, "us-east-1", "us-west-2", 1)+"/"+first, "", 404)
	if err := json.Unmarshal(owner.call("", "GET", strings.Replace(smsSinkEast, "us-east-1", "us-west-2", 1), "", 200), &one); err != nil || len(one["messages"].([]any)) != 0 {
		t.Fatalf("another Region lists %v", one)
	}
	for _, path := range []string{smsSinkPrefix + "moon-1/messages", smsSinkPrefix + "us-east-1/inbox", smsSinkPrefix + "us-east-1", smsSinkEast + "/not-an-id", smsSinkEast + "/" + first + "/content"} {
		owner.call("", "GET", path, "", 404)
	}
	owner.call("", "GET", smsSinkEast+"?limit=1", "", 400)
	owner.call("", "DELETE", smsSinkEast+"/"+first, "{}", 400)
	owner.call("", "DELETE", smsSinkEast, "", 405)
	owner.call("", "POST", smsSinkEast+"/"+first, "", 405)
	owner.call("", "GET", smsSinkEast+"/00000000-0000-4000-8000-000000000000", "", 404)

	// A participant acts under its identity policy and never reads the sink.
	policy := func(document string) {
		t.Helper()
		owner.call("", "PUT", "/_simulator/v1/iam/principals/sender/policy", document, 200)
	}
	const shop = "arn:aws:sms-voice:us-east-1:000000000000:sender-id/Shop/AT"
	poolARN := "arn:aws:sms-voice:us-east-1:000000000000:pool/" + pool
	policy(fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["sms-voice:SendTextMessage","sms-voice:AssociateOriginationIdentity"],"Resource":%q}]}`, shop))
	var session struct{ AccessToken string }
	if err := json.Unmarshal(owner.call("", "POST", "/_simulator/v1/access", `{"Principal":"sender"}`, 200), &session); err != nil || session.AccessToken == "" {
		t.Fatal("no participant token")
	}
	participant := owner
	participant.token = session.AccessToken
	participant.call("", "GET", smsSinkEast, "", 403)
	participant.call("", "GET", smsSinkEast+"/"+first, "", 403)
	participant.call("", "DELETE", smsSinkEast+"/"+first, "", 403)
	// The clock moves the delivery history; everything else is stored as sent.
	stored := func(messages []map[string]any) string {
		for _, m := range messages {
			delete(m, "status")
			delete(m, "outcome")
			delete(m, "history")
		}
		return fmt.Sprint(messages)
	}
	before := stored(smsSinkMessages(owner))
	allowed := send(participant, "Shop", 200)["MessageId"].(string)
	// Implicit deny: the pool is not in the policy. The API reference gives HTTP 400.
	if out := send(participant, pool, 400); out["__type"] != "AccessDeniedException" {
		t.Fatalf("implicit deny %v", out)
	}
	if out := smsOperation(participant, "PutMessageFeedback", fmt.Sprintf(`{"MessageId":%q,"MessageFeedbackStatus":"RECEIVED"}`, allowed), 400); out["__type"] != "AccessDeniedException" {
		t.Fatalf("feedback without permission %v", out)
	}
	if out := smsOperation(participant, "RequestSenderId", `{"SenderId":"Mine","IsoCountryCode":"AT"}`, 400); out["__type"] != "AccessDeniedException" {
		t.Fatalf("request without permission %v", out)
	}
	// An association needs the pool and the sender ID: one of the two is not enough.
	smsOperation(owner, "RequestSenderId", `{"SenderId":"Extra","IsoCountryCode":"AT","MessageTypes":["TRANSACTIONAL"]}`, 200)
	if out := smsOperation(participant, "AssociateOriginationIdentity", fmt.Sprintf(`{"PoolId":%q,"OriginationIdentity":"Shop","IsoCountryCode":"AT"}`, pool), 400); out["__type"] != "AccessDeniedException" {
		t.Fatalf("association with the sender ID only %v", out)
	}
	// Explicit deny wins over an allow of everything.
	policy(fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sms-voice:*","Resource":"*"},{"Effect":"Deny","Action":"sms-voice:SendTextMessage","Resource":%q}]}`, poolARN))
	if out := send(participant, pool, 400); out["__type"] != "AccessDeniedException" {
		t.Fatalf("explicit deny %v", out)
	}
	if got := smsSinkMessages(owner); len(got) != 3 || stored(got[1:]) != before {
		t.Fatalf("denied sends changed the sink: %v", got)
	}
	send(participant, "Shop", 200)
	smsOperation(participant, "PutMessageFeedback", fmt.Sprintf(`{"MessageId":%q,"MessageFeedbackStatus":"RECEIVED"}`, allowed), 200)
	smsOperation(participant, "AssociateOriginationIdentity", fmt.Sprintf(`{"PoolId":%q,"OriginationIdentity":"Extra","IsoCountryCode":"AT"}`, pool), 200)
	if out := smsOperation(participant, "DescribePools", `{}`, 200); len(out["Pools"].([]any)) != 1 {
		t.Fatalf("participant pools %v", out)
	}

	// State and the sink survive a restart of the team's process.
	if err := closeOwner(); err != nil {
		t.Fatal(err)
	}
	owner, closeOwner = openSESDomainClient(t, filepath.Join(directory, "a.db"), "a")
	messages = smsSinkMessages(owner)
	if len(messages) != 4 || messages[3]["messageId"] != first || messages[1]["feedback"] != "RECEIVED" {
		t.Fatalf("sink after restart %v", messages)
	}
	if out := smsOperation(owner, "ListPoolOriginationIdentities", fmt.Sprintf(`{"PoolId":%q}`, pool), 200); len(out["OriginationIdentities"].([]any)) != 2 {
		t.Fatalf("pool after restart %v", out)
	}
	// The operator's deletion answers 204 once and removes only that message.
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodDelete, "http://127.0.0.1"+smsSinkEast+"/"+first, nil)
	request.Header.Set("X-Simulator-Token", owner.token)
	owner.h.ServeHTTP(recorder, request)
	if recorder.Code != 204 || recorder.Body.Len() != 0 || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("delete answered %d %q", recorder.Code, recorder.Body.String())
	}
	owner.call("", "DELETE", smsSinkEast+"/"+first, "", 404)
	owner.call("", "GET", smsSinkEast+"/"+first, "", 404)
	if len(smsSinkMessages(owner)) != 3 {
		t.Fatal("deletion removed another message")
	}
	smsOperation(owner, "DeletePool", fmt.Sprintf(`{"PoolId":%q}`, pool), 200)
	for _, id := range []string{"Shop", "Extra"} {
		smsOperation(owner, "ReleaseSenderId", fmt.Sprintf(`{"SenderId":%q,"IsoCountryCode":"AT"}`, id), 200)
	}
}
