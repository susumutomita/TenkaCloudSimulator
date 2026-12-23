package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A participant answers a customer message: the operator supplies it, it
// reaches the queue behind the account's SNS event destination, the answer
// stays in the local sink, and only the operator reads and clears that sink.
func TestSocialMessagesStayLocalAndReachTheEventDestination(t *testing.T) {
	h, closeState, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer closeState()
	access, err := NewAccess(h, strings.Repeat("a", 64), false)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(access)
	defer s.Close()
	operator := map[string]string{"X-Simulator-Token": strings.Repeat("a", 64)}
	call := func(token map[string]string, method, path, body string, want int) map[string]any {
		t.Helper()
		headers := map[string]string{"X-Simulator-Service": "social-messaging", "X-Simulator-Region": "us-east-1", "Content-Type": "application/json"}
		for k, v := range token {
			headers[k] = v
		}
		if strings.HasPrefix(path, "/_simulator/") {
			delete(headers, "X-Simulator-Service")
		}
		var out map[string]any
		_ = json.Unmarshal(status(t, s, method, path, body, want, headers), &out)
		return out
	}

	signup := call(operator, "POST", "/v1/whatsapp/signup", `{"signupCallback":{"accessToken":"tcsim-local-whatsapp-signup-07"}}`, 200)["signupCallbackResult"].(map[string]any)
	var waba, phone string
	for _, v := range signup["linkedAccountsWithIncompleteSetup"].(map[string]any) {
		account := v.(map[string]any)
		waba, phone = account["wabaId"].(string), account["unregisteredWhatsAppPhoneNumbers"].([]any)[0].(map[string]any)["phoneNumberId"].(string)
	}
	call(operator, "POST", "/v1/whatsapp/signup", fmt.Sprintf(`{"setupFinalization":{"associateInProgressToken":%q,"phoneNumbers":[{"id":%q,"twoFactorPin":"123456"}]}}`, signup["associateInProgressToken"], phone), 200)
	sink := "/_simulator/v1/social/sink/us-east-1/" + phone + "/messages"
	messages := func() []any {
		t.Helper()
		return call(operator, "GET", sink, "", 200)["messages"].([]any)
	}

	// No destination, then a topic whose policy does not allow the service:
	// the customer message is refused and nothing is stored.
	topic, inbound := "arn:aws:sns:us-east-1:000000000000:whatsapp", "/_simulator/v1/social/inbound"
	hello := fmt.Sprintf(`{"region":"us-east-1","phoneNumberId":%q,"from":"+14255550150","profileName":"Diego","text":"Hi <3"}`, phone)
	call(operator, "POST", inbound, hello, 409)
	call(operator, "PUT", "/v1/whatsapp/waba/eventdestinations", fmt.Sprintf(`{"id":%q,"eventDestinations":[{"eventDestinationArn":%q}]}`, waba, topic), 200)
	call(operator, "POST", inbound, hello, 409)
	snsForm(t, s, url.Values{"Action": {"CreateTopic"}, "Name": {"whatsapp"}}, 200, operator)
	queue := sqsCall(t, s, "CreateQueue", map[string]any{"QueueName": "inbox"}, 200, operator)["QueueUrl"]
	snsForm(t, s, url.Values{"Action": {"Subscribe"}, "TopicArn": {topic}, "Protocol": {"sqs"}, "Endpoint": {"arn:aws:sqs:us-east-1:000000000000:inbox"}}, 200, operator)
	policy := func(service string) {
		snsForm(t, s, url.Values{"Action": {"SetTopicAttributes"}, "TopicArn": {topic}, "AttributeName": {"Policy"}, "AttributeValue": {
			fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":%q},"Action":"SNS:Publish","Resource":%q}]}`, service, topic)}}, 200, operator)
	}
	policy("codestar-notifications.amazonaws.com")
	call(operator, "POST", inbound, hello, 409)
	policy("social-messaging.amazonaws.com")
	call(operator, "POST", inbound, strings.Replace(hello, `"text"`, `"image"`, 1), 400)
	if len(messages()) != 0 {
		t.Fatal("a refused customer message was stored")
	}
	received := call(operator, "POST", inbound, hello, 200)

	var notification, event struct{ MessageId, Message, WhatsAppWebhookEntry string }
	body := sqsCall(t, s, "ReceiveMessage", map[string]any{"QueueUrl": queue}, 200, operator)["Messages"].([]any)[0].(map[string]any)["Body"].(string)
	if json.Unmarshal([]byte(body), &notification) != nil || json.Unmarshal([]byte(notification.Message), &event) != nil ||
		notification.MessageId != received["snsMessageId"] || event.MessageId != received["messageId"] {
		t.Fatal(body, received)
	}
	for _, part := range []string{`"display_phone_number":"12065550107"`, `"from":"14255550150"`, `"name":"Diego"`, `"id":"wamid.local-`} {
		if !strings.Contains(event.WhatsAppWebhookEntry, part) {
			t.Fatal(part, event.WhatsAppWebhookEntry)
		}
	}

	send := func(token map[string]string, message string, want int) map[string]any {
		t.Helper()
		return call(token, "POST", "/v1/whatsapp/send", fmt.Sprintf(`{"originationPhoneNumberId":%q,"metaApiVersion":"v20.0","message":%q}`, phone, base64.StdEncoding.EncodeToString([]byte(message))), want)
	}
	answer := `{"messaging_product":"whatsapp","to":"14255550150","type":"text","text":{"body":"Hello"}}`
	grant := func(effect string) {
		call(operator, "PUT", "/_simulator/v1/iam/principals/agent/policy", fmt.Sprintf(`{"Version":"2012-10-17","Statement":[{"Effect":%q,"Action":"social-messaging:SendWhatsAppMessage","Resource":"arn:aws:social-messaging:us-east-1:000000000000:phone-number-id/%s"}]}`, effect, strings.TrimPrefix(phone, "phone-number-id-")), 200)
	}
	grant("Deny")
	agent := map[string]string{"X-Simulator-Token": call(operator, "POST", "/_simulator/v1/access", `{"Principal":"agent"}`, 200)["AccessToken"].(string)}
	send(agent, answer, 403)
	grant("Allow")
	sent := send(agent, answer, 200)
	send(agent, strings.Replace(answer, `"text":{`, `"template":{},"text":{`, 1), 400)
	for _, method := range []string{"GET", "DELETE"} {
		call(agent, method, sink, "", 403)
	}
	kept := messages()
	if len(kept) != 2 {
		t.Fatal(kept)
	}
	out, in := kept[0].(map[string]any), kept[1].(map[string]any)
	if out["direction"] != "OUTBOUND" || out["messageId"] != sent["messageId"] || out["customer"] != in["customer"] || in["direction"] != "INBOUND" || in["snsMessageId"] != received["snsMessageId"] {
		t.Fatal(kept)
	}
	call(operator, "DELETE", sink, "", 204)
	if len(messages()) != 0 {
		t.Fatal("clear kept messages")
	}
	send(agent, answer, 200)
	call(operator, "DELETE", "/v1/whatsapp/waba/disassociate?id="+waba, "", 200)
	call(operator, "GET", sink, "", 404)
	send(agent, answer, 404)
}
