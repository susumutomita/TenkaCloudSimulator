package server

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func pushSend(c sesDomainClient, app string, status int) map[string]any {
	c.t.Helper()
	raw := c.call("mobiletargeting", "POST", "/v1/apps/"+app+"/messages", `{"MessageConfiguration":{"GCMMessage":{"Title":"Hi","Body":"Order shipped"}},"Addresses":{"device-token-1":{"ChannelType":"GCM"},"device-token-2":{"ChannelType":"APNS"}}}`, status)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func pushRecords(c sesDomainClient, app string) []map[string]any {
	c.t.Helper()
	var out struct {
		Messages []map[string]any `json:"messages"`
	}
	if err := json.Unmarshal(c.call("", "GET", "/_simulator/v1/push/sink/us-east-1/"+app+"/messages", "", 200), &out); err != nil || out.Messages == nil {
		c.t.Fatal(err)
	}
	return out.Messages
}

// The operator reads local delivery records of one team; a participant
// cannot, a second team's process has none, and they survive a restart.
func TestPushSinkIsOperatorOnlyPerTeamAndDurable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner.db")
	owner, closeOwner := openSESDomainClient(t, path, "a")
	defer func() { closeOwner() }()
	peer, closePeer := openSESDomainClient(t, filepath.Join(t.TempDir(), "peer.db"), "b")
	defer closePeer()
	var created map[string]any
	_ = json.Unmarshal(owner.call("mobiletargeting", "POST", "/v1/apps", `{"Name":"shop"}`, 201), &created)
	app := created["Id"].(string)
	sink := "/_simulator/v1/push/sink/us-east-1/" + app + "/messages"
	owner.call("mobiletargeting", "PUT", "/v1/apps/"+app+"/channels/gcm", `{"ApiKey":"local-key"}`, 200)
	result := pushSend(owner, app, 200)["Result"].(map[string]any)
	if result["device-token-1"].(map[string]any)["DeliveryStatus"] != "SUCCESSFUL" || result["device-token-2"].(map[string]any)["DeliveryStatus"] != "PERMANENT_FAILURE" {
		t.Fatal(result)
	}
	peer.call("", "GET", sink, "", 404)
	peer.call("mobiletargeting", "GET", "/v1/apps/"+app+"/channels/gcm", "", 404)
	owner.call("", "GET", strings.Replace(sink, "us-east-1", "us-west-2", 1), "", 404)
	owner.call("", "GET", sink+"?x=1", "", 400)
	owner.call("", "POST", sink, "", 405)
	owner.call("", "GET", "/_simulator/v1/push/sink/us-east-1/"+app, "", 404)
	if err := closeOwner(); err != nil {
		t.Fatal(err)
	}
	owner, closeOwner = openSESDomainClient(t, path, "a")
	records := pushRecords(owner, app)
	if len(records) != 2 || records[0]["address"] == records[1]["address"] {
		t.Fatal(records)
	}
	for _, r := range records {
		if r["address"] == "device-token-1" && (r["deliveryStatus"] != "SUCCESSFUL" || r["messageId"] != result["device-token-1"].(map[string]any)["MessageId"] || fmt.Sprint(r["payload"]) != "map[message:map[Body:Order shipped Title:Hi]]") {
			t.Fatal(r)
		}
	}

	allow := func(statement string) {
		t.Helper()
		owner.call("", "PUT", "/_simulator/v1/iam/principals/sender/policy", `{"Version":"2012-10-17","Statement":[`+statement+`]}`, 200)
	}
	messages := "arn:aws:mobiletargeting:us-east-1:000000000000:apps/" + app + "/messages"
	allow(`{"Effect":"Allow","Action":"mobiletargeting:GetApps","Resource":"*"}`)
	var session struct{ AccessToken string }
	if err := json.Unmarshal(owner.call("", "POST", "/_simulator/v1/access", `{"Principal":"sender"}`, 200), &session); err != nil || session.AccessToken == "" {
		t.Fatal("no participant token")
	}
	sender := owner
	sender.token = session.AccessToken
	sender.call("", "GET", sink, "", 403)
	sender.call("", "DELETE", sink, "", 403)
	pushSend(sender, app, 403)
	allow(fmt.Sprintf(`{"Effect":"Allow","Action":"mobiletargeting:SendMessages","Resource":%q},{"Effect":"Deny","Action":"mobiletargeting:SendMessages","Resource":%q}`, messages, messages))
	pushSend(sender, app, 403)
	if len(pushRecords(owner, app)) != 2 {
		t.Fatal("denied send recorded")
	}
	allow(fmt.Sprintf(`{"Effect":"Allow","Action":"mobiletargeting:SendMessages","Resource":%q}`, messages))
	pushSend(sender, app, 200)
	if len(pushRecords(owner, app)) != 4 {
		t.Fatal("allowed send not recorded")
	}
	owner.call("", "DELETE", sink, "", 204)
	if len(pushRecords(owner, app)) != 0 {
		t.Fatal("clear kept records")
	}
	owner.call("mobiletargeting", "DELETE", "/v1/apps/"+app, "", 200)
	owner.call("", "GET", sink, "", 404)
}
