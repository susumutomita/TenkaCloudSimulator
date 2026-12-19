package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

type chatbotClient struct{ sesDomainClient }

func (c chatbotClient) send(service, contentType, path, body string, status int) []byte {
	c.t.Helper()
	r := httptest.NewRequest("POST", "http://127.0.0.1"+path, strings.NewReader(body))
	r.Header.Set("X-Simulator-Token", c.token)
	r.Header.Set("X-Simulator-Service", service)
	r.Header.Set("X-Simulator-Region", c.region)
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	c.h.ServeHTTP(w, r)
	if w.Code != status {
		c.t.Fatalf("%s %s expected %d got %d: %s", service, path, status, w.Code, w.Body.String())
	}
	return w.Body.Bytes()
}

func (c chatbotClient) sns(fields url.Values, status int) {
	c.t.Helper()
	fields.Set("Version", "2010-03-31")
	c.send("sns", "application/x-www-form-urlencoded", "/", fields.Encode(), status)
}

func (c chatbotClient) chatbot(path string, input any, status int) map[string]any {
	c.t.Helper()
	body, _ := json.Marshal(input)
	out := map[string]any{}
	if raw := c.send("chatbot", "application/json", path, string(body), status); len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			c.t.Fatal(string(raw))
		}
	}
	return out
}

func (c chatbotClient) sink(name string, status int) ([]map[string]any, bool) {
	c.t.Helper()
	raw := c.call("", "GET", chatbotSinkPrefix+"chime-webhook/"+name+"/notifications", "", status)
	if status != 200 {
		return nil, false
	}
	var result struct {
		Notifications []map[string]any `json:"notifications"`
		Truncated     bool             `json:"truncated"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Notifications == nil {
		c.t.Fatal("invalid local chat notification list", err, string(raw))
	}
	return result.Notifications, result.Truncated
}

func chimeConfig(name string, topics ...string) map[string]any {
	list := []any{}
	for _, topic := range topics {
		list = append(list, topic)
	}
	return map[string]any{"ConfigurationName": name, "WebhookDescription": "ops/room", "WebhookUrl": "https://hooks.chime.aws/incomingwebhooks/abc?token=x",
		"SnsTopicArns": list, "IamRoleArn": "arn:aws:iam::000000000000:role/chat"}
}

func messages(list []map[string]any) []string {
	var out []string
	for _, item := range list {
		out = append(out, item["message"].(string))
	}
	return out
}

// Messages published to a local SNS topic reach every Amazon Chime webhook
// configuration that names the topic, newest first, through the operator's
// local sink; nothing is posted to Chime.
func TestChatbotConfigurationsReceiveLocalSNSNotifications(t *testing.T) {
	file := filepath.Join(t.TempDir(), "chatbot.db")
	opened, closeState := openSESDomainClient(t, file, "c")
	c := chatbotClient{opened}
	alerts := "arn:aws:sns:us-east-1:000000000000:alerts"
	quiet := "arn:aws:sns:us-east-1:000000000000:quiet"
	west := "arn:aws:sns:us-west-2:000000000000:alerts"
	c.sns(url.Values{"Action": {"CreateTopic"}, "Name": {"alerts"}}, 200)
	c.sns(url.Values{"Action": {"CreateTopic"}, "Name": {"quiet"}}, 200)
	westClient := c
	westClient.region = "us-west-2"
	westClient.sns(url.Values{"Action": {"CreateTopic"}, "Name": {"alerts"}}, 200)

	c.chatbot("/create-chime-webhook-configuration", chimeConfig("ops", alerts, west), 201)
	c.chatbot("/create-chime-webhook-configuration", chimeConfig("other", quiet), 201)
	if list, more := c.sink("ops", 200); len(list) != 0 || more {
		t.Fatalf("a new configuration has no notification: %v", list)
	}
	c.sns(url.Values{"Action": {"Publish"}, "TopicArn": {alerts}, "Message": {"cpu high"}, "Subject": {"Alarm"}}, 200)
	westClient.sns(url.Values{"Action": {"Publish"}, "TopicArn": {west}, "Message": {"west disk"}}, 200)
	c.sns(url.Values{"Action": {"Publish"}, "TopicArn": {quiet}, "Message": {"other room"}}, 200)
	list, _ := c.sink("ops", 200)
	if strings.Join(messages(list), "|") != "west disk|cpu high" || list[1]["subject"] != "Alarm" || list[1]["topicArn"] != alerts || list[0]["topicArn"] != west ||
		len(list[1]["messageId"].(string)) == 0 || list[1]["published"].(float64) <= 0 {
		t.Fatalf("ops notifications: %v", list)
	}
	if list, _ := c.sink("other", 200); strings.Join(messages(list), "|") != "other room" {
		t.Fatalf("other notifications: %v", list)
	}
	// A refused publication records no notification.
	c.sns(url.Values{"Action": {"Publish"}, "TopicArn": {alerts}, "Message": {""}}, 400)
	// Dropping the topic stops new notifications and keeps the received ones.
	arn := "arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/ops"
	c.chatbot("/update-chime-webhook-configuration", map[string]any{"ChatConfigurationArn": arn, "SnsTopicArns": []any{west}}, 200)
	c.sns(url.Values{"Action": {"Publish"}, "TopicArn": {alerts}, "Message": {"after update"}}, 200)
	if list, _ := c.sink("ops", 200); strings.Join(messages(list), "|") != "west disk|cpu high" {
		t.Fatalf("a removed topic still delivers: %v", list)
	}
	// Deleting the topic deletes its SNS messages; what was received stays.
	c.sns(url.Values{"Action": {"DeleteTopic"}, "TopicArn": {quiet}}, 200)
	if list, _ := c.sink("other", 200); strings.Join(messages(list), "|") != "other room" || list[0]["topicArn"] != quiet {
		t.Fatalf("after the topic was deleted: %v", list)
	}
	// The notifications survive a restart.
	if err := closeState(); err != nil {
		t.Fatal(err)
	}
	reopened, closeState := openSESDomainClient(t, file, "c")
	t.Cleanup(func() { _ = closeState() })
	c = chatbotClient{reopened}
	if list, _ := c.sink("ops", 200); strings.Join(messages(list), "|") != "west disk|cpu high" {
		t.Fatalf("after restart: %v", list)
	}
	// Deleting the configuration removes its notifications; a new configuration
	// of the same name starts empty.
	c.chatbot("/delete-chime-webhook-configuration", map[string]any{"ChatConfigurationArn": arn}, 204)
	c.sink("ops", 404)
	c.chatbot("/create-chime-webhook-configuration", chimeConfig("ops", alerts), 201)
	if list, _ := c.sink("ops", 200); len(list) != 0 {
		t.Fatalf("a recreated configuration inherited notifications: %v", list)
	}
	// The endpoint is operator-only, read-only and canonical.
	c.sink("missing", 404)
	c.sink("bad%20name", 404)
	c.call("", "GET", chatbotSinkPrefix+"slack/ops/notifications", "", 404)
	c.call("", "GET", chatbotSinkPrefix+"chime-webhook/ops/notifications?x=1", "", 400)
	c.call("", "DELETE", chatbotSinkPrefix+"chime-webhook/ops/notifications", "", 405)
	participant := c
	participant.principal = "reader"
	c.call("", "PUT", "/_simulator/v1/iam/principals/reader/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`, 200)
	participant.call("", "GET", chatbotSinkPrefix+"chime-webhook/ops/notifications", "", http.StatusForbidden)
}

// More than one page of notifications reports the newest page and says that
// older ones exist.
func TestChatbotLocalSinkReportsTruncation(t *testing.T) {
	opened, closeState := openSESDomainClient(t, filepath.Join(t.TempDir(), "chatbot-page.db"), "d")
	t.Cleanup(func() { _ = closeState() })
	c := chatbotClient{opened}
	topic := "arn:aws:sns:us-east-1:000000000000:busy"
	c.sns(url.Values{"Action": {"CreateTopic"}, "Name": {"busy"}}, 200)
	c.chatbot("/create-chime-webhook-configuration", chimeConfig("busy", topic), 201)
	for i := range 101 {
		c.sns(url.Values{"Action": {"Publish"}, "TopicArn": {topic}, "Message": {"m" + strings.Repeat("x", i%3) + string(rune('a'+i%26))}}, 200)
	}
	list, more := c.sink("busy", 200)
	if len(list) != 100 || !more || list[0]["sequence"].(float64) <= list[99]["sequence"].(float64) {
		t.Fatalf("page: %d %v", len(list), more)
	}
}
