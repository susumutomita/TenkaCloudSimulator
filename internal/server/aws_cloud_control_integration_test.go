package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const controlIntegrationType = "AWS::SSM::Parameter"

type cloudControlTestTeam struct {
	state  string
	t      *testing.T
	server *httptest.Server
	token  string
}

// Use independent team token authorities and physical SQLite files. Every
// operation goes through the same HTTP Access and provider routes as the CLI.
func newCloudControlTestTeam(t *testing.T, token string) cloudControlTestTeam {
	t.Helper()
	state := filepath.Join(t.TempDir(), "team.sqlite")
	h, closeDB, err := New(state)
	if err != nil {
		t.Fatal(err)
	}
	access, err := NewAccess(h, token, false)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(access)
	t.Cleanup(func() {
		server.Close()
		if err := closeDB(); err != nil {
			t.Error(err)
		}
	})
	return cloudControlTestTeam{state: state, t: t, server: server, token: token}
}

func (team cloudControlTestTeam) api(op string, input map[string]any, want int) map[string]any {
	team.t.Helper()
	return team.regional(op, input, "us-east-1", want)
}
func (team cloudControlTestTeam) regional(op string, input map[string]any, region string, want int) map[string]any {
	team.t.Helper()
	payload, err := json.Marshal(input)
	if err != nil {
		team.t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, team.server.URL+"/", strings.NewReader(string(payload)))
	if err != nil {
		team.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", "CloudApiService."+op)
	req.Header.Set("X-Simulator-Token", team.token)
	// Match the catalog's boto3 mode: the official cloudcontrolapi signing scope
	// and a synthetic SDK key, authenticated by the separate local team token.
	signPoolFixture("dummy-local-only", req, string(payload), "cloudcontrolapi", region)
	// The key ID is a credential label, outside the SigV4 string to sign.
	auth := strings.Replace(req.Header.Get("Authorization"), "Credential=TCSIMOPERATOR/", "Credential=TCSIMCATALOG/", 1)
	req.Header.Set("Authorization", auth)
	if !strings.Contains(auth, "/"+region+"/cloudcontrolapi/aws4_request") {
		team.t.Fatal("incorrect signer scope")
	}
	res, err := team.server.Client().Do(req)
	if err != nil {
		team.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		team.t.Fatalf("%s returned HTTP %d: %v", op, res.StatusCode, err)
	}
	if res.StatusCode != want {
		team.t.Fatalf("%s returned %d, want %d: %v", op, res.StatusCode, want, out)
	}
	return out
}
func (team cloudControlTestTeam) event(token string) map[string]any {
	team.t.Helper()
	return team.api("GetResourceRequestStatus", map[string]any{"RequestToken": token}, 200)["ProgressEvent"].(map[string]any)
}
func (team cloudControlTestTeam) terminal(token, status string) map[string]any {
	team.t.Helper()
	deadline := time.Now().Add(12 * time.Second)
	for {
		event := team.event(token)
		observed := event["OperationStatus"]
		if observed == status {
			return event
		}
		if observed != "PENDING" || time.Now().After(deadline) {
			team.t.Fatalf("request %s ended or timed out: %v; want %s", token, event, status)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
func (team cloudControlTestTeam) ssm(op string, body map[string]any, want int) map[string]any {
	team.t.Helper()
	return ssmCall(team.t, team.server, op, body, want, map[string]string{"X-Simulator-Token": team.token})
}
func (team cloudControlTestTeam) get(name string) map[string]any {
	team.t.Helper()
	d := team.api("GetResource", map[string]any{"TypeName": controlIntegrationType, "Identifier": name}, 200)["ResourceDescription"].(map[string]any)
	var p map[string]any
	if err := json.Unmarshal([]byte(d["Properties"].(string)), &p); err != nil || d["Identifier"] != name || p["Name"] != name || p["Type"] != "String" || p["Description"] != nil || p["Tier"] != nil {
		team.t.Fatal(d, p, err)
	}
	return p
}

func TestAWSCloudControlNativeWireAndRequestOwnership(t *testing.T) {
	a := newCloudControlTestTeam(t, strings.Repeat("a", 48))
	b := newCloudControlTestTeam(t, strings.Repeat("b", 48))
	name := "/wire/parameter"
	peer := map[string]any{"Name": name, "Type": "String", "Value": "peer"}
	b.ssm("PutParameter", peer, 200)
	cancelled := "/wire/cancel"
	desired := func(n, v string) string {
		data, err := json.Marshal(map[string]string{"Name": n, "Type": "String", "Value": v, "Description": "write-only", "Tier": "Standard"})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	create := func(n, v, client string) map[string]any {
		return map[string]any{"TypeName": controlIntegrationType, "DesiredState": desired(n, v), "ClientToken": client}
	}
	rejected := a.api("CreateResource", create(cancelled, "never saved", "cancel-me"), 200)["ProgressEvent"].(map[string]any)
	cancel := map[string]any{"RequestToken": rejected["RequestToken"]}
	out := a.api("CancelResourceRequest", cancel, 200)["ProgressEvent"].(map[string]any)
	if out["OperationStatus"] != "CANCEL_COMPLETE" || out["Operation"] != "CREATE" || out["Identifier"] != cancelled {
		t.Fatal(out)
	}
	if got := a.api("CancelResourceRequest", cancel, 500)["__type"]; got != "ConcurrentModificationException" {
		t.Fatal(got)
	}
	if res := a.ssm("GetParameter", map[string]any{"Name": cancelled}, 400); res["__type"] != "ParameterNotFound" {
		t.Fatal(res)
	}

	in := create(name, "first", "create-once")
	result := a.api("CreateResource", in, 200)["ProgressEvent"].(map[string]any)
	token := result["RequestToken"].(string)
	if result["OperationStatus"] != "PENDING" || result["Identifier"] != name {
		t.Fatal(result)
	}
	if got := a.terminal(token, "SUCCESS"); got["Operation"] != "CREATE" {
		t.Fatal(got)
	}
	if replay := a.api("CreateResource", in, 200)["ProgressEvent"].(map[string]any); replay["RequestToken"] != token || replay["OperationStatus"] != "SUCCESS" {
		t.Fatal(replay)
	}
	if res := a.api("CreateResource", create(name, "different", "create-once"), 400); res["__type"] != "ClientTokenConflictException" {
		t.Fatal(res)
	}
	param := a.ssm("GetParameter", map[string]any{"Name": name}, 200)["Parameter"].(map[string]any)
	if param["Value"] != "first" || param["Version"] != float64(1) || a.get(name)["Value"] != "first" || b.get(name)["Value"] != "peer" {
		t.Fatal(param)
	}
	a.ssm("PutParameter", map[string]any{"Name": name, "Type": "String", "Value": "written by SSM", "Overwrite": true}, 200)
	if v := a.get(name)["Value"]; v != "written by SSM" {
		t.Fatal(v)
	}
	update := map[string]any{"TypeName": controlIntegrationType, "Identifier": name, "PatchDocument": `[{"op":"test","path":"/Value","value":"written by SSM"},{"op":"replace","path":"/Value","value":"updated"}]`}
	updated := a.api("UpdateResource", update, 200)["ProgressEvent"].(map[string]any)["RequestToken"].(string)
	if event := a.terminal(updated, "SUCCESS"); event["Operation"] != "UPDATE" {
		t.Fatal(event)
	}
	if v := a.ssm("GetParameter", map[string]any{"Name": name}, 200)["Parameter"].(map[string]any); v["Value"] != "updated" || v["Version"] != float64(3) {
		t.Fatal(v)
	}

	detail := map[string]any{"RequestToken": token}
	if res := b.api("GetResourceRequestStatus", detail, 400); res["__type"] != "RequestTokenNotFoundException" {
		t.Fatal(res)
	}
	if res := a.regional("GetResourceRequestStatus", detail, "us-west-2", 400); res["__type"] != "RequestTokenNotFoundException" {
		t.Fatal(res)
	}
	if res := a.regional("ListResources", map[string]any{"TypeName": controlIntegrationType}, "us-west-2", 200); len(res["ResourceDescriptions"].([]any)) != 0 {
		t.Fatal(res)
	}
	// A different principal in the same team needs both native SSM read actions.
	// Request tokens and history are confined to the principal that submitted them.
	admin := map[string]string{"X-Simulator-Token": a.token, "Content-Type": "application/json"}
	const readerPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["cloudformation:GetResource","cloudformation:GetResourceRequestStatus","cloudformation:ListResourceRequests"],"Resource":"*"},{"Effect":"Allow","Action":["ssm:GetParameters"],"Resource":"arn:aws:ssm:us-east-1:000000000000:parameter/wire/parameter"}]}`
	policyPath := "/_simulator/v1/iam/principals/cc-wire-reader/policy"
	status(t, a.server, "PUT", policyPath, readerPolicy, 200, admin)
	var session struct{ AccessToken string }
	issued := status(t, a.server, "POST", "/_simulator/v1/access", `{"Principal":"cc-wire-reader"}`, 200, admin)
	if err := json.Unmarshal(issued, &session); err != nil || session.AccessToken == "" {
		t.Fatal("issue exercise reader", err)
	}
	reader := a
	reader.token = session.AccessToken
	if out := reader.api("GetResource", map[string]any{"TypeName": controlIntegrationType, "Identifier": name}, 403); out["__type"] != "AccessDeniedException" {
		t.Fatal(out)
	}
	if out := reader.api("GetResourceRequestStatus", detail, 400); out["__type"] != "RequestTokenNotFoundException" {
		t.Fatal(out)
	}
	if out := reader.api("ListResourceRequests", map[string]any{}, 200); len(out["ResourceRequestStatusSummaries"].([]any)) != 0 {
		t.Fatal(out)
	}
	bothReadActions := strings.Replace(readerPolicy, `["ssm:GetParameters"]`, `["ssm:GetParameters","ssm:ListTagsForResource"]`, 1)
	status(t, a.server, "PUT", policyPath, bothReadActions, 200, admin)
	if value := reader.get(name)["Value"]; value != "updated" {
		t.Fatal(value)
	}

	where := map[string]any{"Operations": []string{"UPDATE"}, "OperationStatuses": []string{"SUCCESS"}}
	filtered := a.api("ListResourceRequests", map[string]any{"ResourceRequestStatusFilter": where}, 200)["ResourceRequestStatusSummaries"].([]any)
	if len(filtered) != 1 || filtered[0].(map[string]any)["RequestToken"] != updated {
		t.Fatal(filtered)
	}
	seen := map[string]bool{}
	args := map[string]any{"MaxResults": 1}
	for {
		page := a.api("ListResourceRequests", args, 200)
		items := page["ResourceRequestStatusSummaries"].([]any)
		if len(items) != 1 {
			t.Fatal(page)
		}
		id := items[0].(map[string]any)["RequestToken"].(string)
		if seen[id] {
			t.Fatalf("repeated history entry %s", id)
		}
		seen[id] = true
		next, more := page["NextToken"].(string)
		if !more {
			break
		}
		if len(seen) > 3 {
			t.Fatal(seen)
		}
		args["NextToken"] = next
	}
	if len(seen) != 3 || !seen[token] || !seen[updated] || !seen[rejected["RequestToken"].(string)] {
		t.Fatal(seen)
	}
	native := "/wire/another"
	a.ssm("PutParameter", map[string]any{"Name": native, "Type": "String", "Value": "native"}, 200)
	list := map[string]any{"TypeName": controlIntegrationType, "MaxResults": 1}
	first := a.api("ListResources", list, 200)
	rows := first["ResourceDescriptions"].([]any)
	if len(rows) != 1 || len(rows[0].(map[string]any)) != 1 || rows[0].(map[string]any)["Identifier"] != native {
		t.Fatal(first)
	}
	list["NextToken"] = first["NextToken"]
	second := a.api("ListResources", list, 200)
	rows = second["ResourceDescriptions"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["Identifier"] != name || second["NextToken"] != nil {
		t.Fatal(second)
	}
	if res := b.api("ListResources", list, 400); res["__type"] != "InvalidRequestException" {
		t.Fatal(res)
	}
	// ListResourceRequests has no modeled InvalidRequestException in the pinned SDK.
	if res := a.api("ListResourceRequests", map[string]any{"NextToken": first["NextToken"]}, 400); res["__type"] != "ValidationException" {
		t.Fatal(res)
	}
	gone := a.api("DeleteResource", map[string]any{"TypeName": controlIntegrationType, "Identifier": name}, 200)["ProgressEvent"].(map[string]any)["RequestToken"].(string)
	if event := a.terminal(gone, "SUCCESS"); event["Operation"] != "DELETE" {
		t.Fatal(event)
	}
	if res := a.api("GetResource", map[string]any{"TypeName": controlIntegrationType, "Identifier": name}, 400); res["__type"] != "ResourceNotFoundException" {
		t.Fatal(res)
	}
	a.ssm("GetParameter", map[string]any{"Name": name}, 400)
	if b.get(name)["Value"] != "peer" {
		t.Fatal("owner deletion affected peer")
	}
	b.ssm("DeleteParameter", map[string]any{"Name": name}, 200)
	a.ssm("DeleteParameter", map[string]any{"Name": native}, 200)
}

func TestAWSCloudControlProtectsRealStackParameter(t *testing.T) {
	team := newCloudControlTestTeam(t, strings.Repeat("s", 48))
	const name = "/stack/cloud-control"
	const template = `{"Resources":{"Owned":{"Type":"AWS::SSM::Parameter","Properties":{"Name":"/stack/cloud-control","Type":"String","Value":"owner"}}}}`
	headers := map[string]string{"X-Simulator-Token": team.token}
	cfnCall(t, team.server, "CreateStack", url.Values{"StackName": {"cc-owner"}, "TemplateBody": {template}}, 200, headers)
	if props := team.get(name); props["Value"] != "owner" {
		t.Fatal(props)
	}
	change := map[string]any{"TypeName": controlIntegrationType, "Identifier": name, "PatchDocument": `[{"op":"replace","path":"/Value","value":"changed"}]`}
	del := map[string]any{"TypeName": controlIntegrationType, "Identifier": name}
	for action, body := range map[string]map[string]any{"UpdateResource": change, "DeleteResource": del} {
		req := team.api(action, body, 200)["ProgressEvent"].(map[string]any)["RequestToken"].(string)
		failed := team.terminal(req, "FAILED")
		if failed["ErrorCode"] != "ResourceConflict" {
			t.Fatalf("%s: %v", action, failed)
		}
	}
	if p := team.ssm("GetParameter", map[string]any{"Name": name}, 200)["Parameter"].(map[string]any); p["Value"] != "owner" || p["Version"] != float64(1) {
		t.Fatal(p)
	}
	cfnCall(t, team.server, "DeleteStack", url.Values{"StackName": {"cc-owner"}}, 200, headers)
	gone := team.ssm("GetParameter", map[string]any{"Name": name}, 400)
	if gone["__type"] != "ParameterNotFound" {
		t.Fatal(gone)
	}
}

func TestAWSCloudControlRollsBackFailedReceiptAndResumes(t *testing.T) {
	team := newCloudControlTestTeam(t, strings.Repeat("f", 48))
	store, err := core.New(team.state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db := store.Database()
	const name = "/control/blocked"
	team.ssm("PutParameter", map[string]any{"Name": name, "Type": "String", "Value": "original"}, 200)
	// Fail the final disposition after native SSM has run inside the same write
	// transaction. Another independently submitted request can still complete.
	_, err = db.Exec(`CREATE TRIGGER block_cc_final BEFORE UPDATE OF status ON aws_cloudcontrol_requests
 WHEN NEW.identifier='/control/blocked' AND NEW.status='SUCCESS'
 BEGIN SELECT RAISE(ABORT,'injected failed disposition'); END`)
	if err != nil {
		t.Fatal(err)
	}
	update := map[string]any{"TypeName": controlIntegrationType, "Identifier": name, "PatchDocument": `[{"op":"replace","path":"/Value","value":"recovered"}]`, "ClientToken": "one-native-update"}
	token := team.api("UpdateResource", update, 200)["ProgressEvent"].(map[string]any)["RequestToken"].(string)
	peer := team.api("CreateResource", map[string]any{"TypeName": controlIntegrationType, "DesiredState": `{"Name":"/control/healthy","Type":"String","Value":"complete"}`}, 200)["ProgressEvent"].(map[string]any)["RequestToken"].(string)
	team.terminal(peer, "SUCCESS")
	if event := team.event(token); event["OperationStatus"] != "PENDING" {
		t.Fatal(event)
	}
	if p := team.ssm("GetParameter", map[string]any{"Name": name}, 200)["Parameter"].(map[string]any); p["Version"] != float64(1) || p["Value"] != "original" {
		t.Fatal(p)
	}
	if _, err := db.Exec("DROP TRIGGER block_cc_final"); err != nil {
		t.Fatal(err)
	}
	if event := team.terminal(token, "SUCCESS"); event["RequestToken"] != token {
		t.Fatal(event)
	}
	if replay := team.api("UpdateResource", update, 200)["ProgressEvent"].(map[string]any); replay["RequestToken"] != token || replay["OperationStatus"] != "SUCCESS" {
		t.Fatal(replay)
	}
	if p := team.ssm("GetParameter", map[string]any{"Name": name}, 200)["Parameter"].(map[string]any); p["Version"] != float64(2) || p["Value"] != "recovered" {
		t.Fatal(p)
	}
	for _, n := range []string{name, "/control/healthy"} {
		team.ssm("DeleteParameter", map[string]any{"Name": n}, 200)
	}
}
