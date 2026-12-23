package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func ggThingARN(region, name string) string {
	return "arn:aws:iot:" + region + ":" + ggAcct + ":thing/" + name
}

func ggGroupARN(region, name string) string {
	return "arn:aws:iot:" + region + ":" + ggAcct + ":thinggroup/" + name
}

// ggIoTMember adds a thing to a thing group through the IoT API.
func ggIoTMember(h *harness, group, thing string) reply {
	h.t.Helper()
	body, _ := json.Marshal(map[string]any{"thingGroupName": group, "thingName": thing})
	req := httptest.NewRequest("PUT", "/thing-groups/addThingToThingGroup", bytes.NewReader(body))
	sign(req, h.binding("iot").signingName(), "us-east-1")
	return h.do(req)
}

// ggIoT creates an AWS IoT thing or thing group through the IoT API.
func ggIoT(h *harness, region, path string) {
	h.t.Helper()
	req := httptest.NewRequest("POST", path, bytes.NewReader([]byte("{}")))
	sign(req, h.binding("iot").signingName(), region)
	if got := h.do(req); got.status != 200 {
		h.t.Fatalf("IoT %s: %d %s", path, got.status, got.raw)
	}
}

func ggDeploymentLab(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, greengrassV2, iotCore)
	h.now = time.Date(2026, 12, 13, 3, 4, 5, 678_000_000, time.UTC)
	ggIoT(h, "us-east-1", "/things/core-1")
	ggIoT(h, "us-east-1", "/thing-groups/fleet")
	ggIoT(h, "ap-northeast-1", "/things/tokyo-core")
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("com.example.App", "1.0.0", nil), nil), 201, "")
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("com.example.App", "1.1.0", nil), nil), 201, "")
	return h
}

func ggDeploy(h *harness, target string, extra map[string]any) reply {
	h.t.Helper()
	input := map[string]any{"targetArn": target, "deploymentName": "app",
		"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.0.0",
			"configurationUpdate": map[string]any{"merge": `{"Greeting":"hi"}`, "reset": []any{"/Old", ""}}}}}
	for k, v := range extra {
		if v == nil {
			delete(input, k)
		} else {
			input[k] = v
		}
	}
	return gg(h, "POST", "/greengrass/v2/deployments", input)
}

func ggDeploymentID(t *testing.T, r reply) string {
	t.Helper()
	expect(t, r, 201, "")
	id := str(r.body["deploymentId"])
	if len(id) != 36 || r.body["iotJobId"] != nil || r.body["iotJobArn"] != nil {
		t.Fatalf("create deployment %s", r.raw)
	}
	return id
}

func TestGreengrassDeploymentRevisionsCancelTheirPredecessor(t *testing.T) {
	h := ggDeploymentLab(t)
	target := ggThingARN("us-east-1", "core-1")
	first := ggDeploymentID(t, ggDeploy(h, target, map[string]any{"tags": map[string]any{"env": "test"},
		"iotJobConfiguration": map[string]any{"timeoutConfig": map[string]any{"inProgressTimeoutInMinutes": 10080},
			"jobExecutionsRolloutConfig": map[string]any{"exponentialRate": map[string]any{"baseRatePerMinute": 5, "incrementFactor": 1.5,
				"rateIncreaseCriteria": map[string]any{"numberOfNotifiedThings": 10}}},
			"abortConfig": map[string]any{"criteriaList": []any{map[string]any{"failureType": "ALL", "action": "CANCEL", "thresholdPercentage": 10.25, "minNumberOfExecutedThings": 1}}}},
		"deploymentPolicies": map[string]any{"componentUpdatePolicy": map[string]any{"action": "SKIP_NOTIFY_COMPONENTS"}}}))
	got := gg(h, "GET", "/greengrass/v2/deployments/"+first, nil)
	expect(t, got, 200, "")
	if got.body["deploymentStatus"] != "ACTIVE" || got.body["revisionId"] != "1" || got.body["isLatestForTarget"] != true ||
		got.body["targetArn"] != target || got.body["deploymentName"] != "app" || got.body["tags"].(map[string]any)["env"] != "test" {
		t.Fatalf("get deployment %s", got.raw)
	}
	if ts, ok := got.body["creationTimestamp"].(json.Number); !ok || ts.String() != fmt.Sprintf("%d.678", h.now.Unix()) {
		t.Fatalf("creationTimestamp must be epoch seconds: %s", got.raw)
	}
	policies := got.body["deploymentPolicies"].(map[string]any)
	update := policies["componentUpdatePolicy"].(map[string]any)
	if policies["failureHandlingPolicy"] != "ROLLBACK" || update["action"] != "SKIP_NOTIFY_COMPONENTS" || update["timeoutInSeconds"] != json.Number("60") ||
		policies["configurationValidationPolicy"].(map[string]any)["timeoutInSeconds"] != json.Number("30") {
		t.Fatalf("documented policy defaults must fill omitted members: %s", got.raw)
	}
	job := got.body["iotJobConfiguration"].(map[string]any)
	if lookupPath(job, "jobExecutionsRolloutConfig.exponentialRate.incrementFactor") != json.Number("1.5") || lookupPath(job, "timeoutConfig.inProgressTimeoutInMinutes") != json.Number("10080") {
		t.Fatalf("job configuration round trip %s", got.raw)
	}
	component := got.body["components"].(map[string]any)["com.example.App"].(map[string]any)
	if component["configurationUpdate"].(map[string]any)["merge"] != `{"Greeting":"hi"}` {
		t.Fatalf("components round trip %s", got.raw)
	}

	h.now = h.now.Add(time.Minute)
	second := ggDeploymentID(t, ggDeploy(h, target, map[string]any{"deploymentName": nil,
		"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.1.0"}}}))
	old := gg(h, "GET", "/greengrass/v2/deployments/"+first, nil)
	if old.body["deploymentStatus"] != "CANCELED" || old.body["isLatestForTarget"] != false {
		t.Fatalf("a replaced revision must cancel: %s", old.raw)
	}
	latest := gg(h, "GET", "/greengrass/v2/deployments/"+second, nil)
	if latest.body["revisionId"] != "2" || latest.body["deploymentStatus"] != "ACTIVE" || latest.body["deploymentName"] != nil {
		t.Fatalf("second revision %s", latest.raw)
	}
	if _, ok := latest.body["iotJobConfiguration"]; ok {
		t.Fatalf("an omitted job configuration must stay omitted: %s", latest.raw)
	}
	group := ggDeploymentID(t, ggDeploy(h, ggGroupARN("us-east-1", "fleet"), nil))

	ids := func(r reply) []string {
		var out []string
		for _, d := range r.body["deployments"].([]any) {
			out = append(out, str(d.(map[string]any)["deploymentId"]))
		}
		return out
	}
	if got := ids(gg(h, "GET", "/greengrass/v2/deployments", nil)); strings.Join(got, ",") != second+","+group {
		t.Fatalf("LATEST_ONLY is the default: %v", got)
	}
	if got := ids(gg(h, "GET", "/greengrass/v2/deployments?historyFilter=ALL&targetArn="+url.QueryEscape(target), nil)); strings.Join(got, ",") != first+","+second {
		t.Fatalf("ALL for one target: %v", got)
	}
	if got := ids(gg(h, "GET", "/greengrass/v2/deployments?parentTargetArn="+url.QueryEscape(ggGroupARN("us-east-1", "fleet")), nil)); len(got) != 0 {
		t.Fatalf("no subdeployment exists: %v", got)
	}

	cancel := gg(h, "POST", "/greengrass/v2/deployments/"+first+"/cancel", nil)
	expect(t, cancel, 409, "ConflictException")
	ggFields(t, cancel, "deployment", first)
	active := gg(h, "DELETE", "/greengrass/v2/deployments/"+second, nil)
	expect(t, active, 409, "ConflictException")
	ggFields(t, active, "deployment", second)
	expect(t, gg(h, "POST", "/greengrass/v2/deployments/"+second+"/cancel", nil), 200, "")
	if gg(h, "GET", "/greengrass/v2/deployments/"+second, nil).body["deploymentStatus"] != "CANCELED" {
		t.Fatal("cancel did not persist")
	}
	expect(t, gg(h, "DELETE", "/greengrass/v2/deployments/"+first, nil), 204, "")
	missing := gg(h, "GET", "/greengrass/v2/deployments/"+first, nil)
	expect(t, missing, 404, "ResourceNotFoundException")
	ggFields(t, missing, "deployment", first)
	expect(t, gg(h, "POST", "/greengrass/v2/deployments/"+first+"/cancel", nil), 404, "ResourceNotFoundException")
	expect(t, gg(h, "DELETE", "/greengrass/v2/deployments/"+first, nil), 404, "ResourceNotFoundException")
	// A deleted revision does not reuse its number.
	third := ggDeploymentID(t, ggDeploy(h, target, nil))
	if gg(h, "GET", "/greengrass/v2/deployments/"+third, nil).body["revisionId"] != "3" {
		t.Fatal("revision numbers must keep counting")
	}

	restarted := newHarnessOnServices(t, h.db, greengrassV2, iotCore)
	if got := gg(restarted, "GET", "/greengrass/v2/deployments/"+third, nil); got.body["deploymentStatus"] != "ACTIVE" || got.body["isLatestForTarget"] != true {
		t.Fatalf("deployment lost on restart: %s", got.raw)
	}
	if got := ggCall(restarted, "ap-northeast-1", "GET", "/greengrass/v2/deployments/"+third, nil); got.status != 404 {
		t.Fatalf("another Region reads the deployment: %s", got.raw)
	}
}

func TestGreengrassDeploymentRefusalsChangeNothing(t *testing.T) {
	h := ggDeploymentLab(t)
	target := ggThingARN("us-east-1", "core-1")
	before := ggState(t, h.db)
	cases := []struct {
		name   string
		extra  map[string]any
		status int
		code   string
	}{
		{"missing thing", map[string]any{"targetArn": ggThingARN("us-east-1", "absent")}, 404, "ResourceNotFoundException"},
		{"missing group", map[string]any{"targetArn": ggGroupARN("us-east-1", "absent")}, 404, "ResourceNotFoundException"},
		{"thing of another Region", map[string]any{"targetArn": ggThingARN("ap-northeast-1", "tokyo-core")}, 404, "ResourceNotFoundException"},
		{"group named like a thing", map[string]any{"targetArn": ggGroupARN("us-east-1", "core-1")}, 404, "ResourceNotFoundException"},
		{"thing of another account", map[string]any{"targetArn": strings.Replace(target, ggAcct, "111111111111", 1)}, 404, "ResourceNotFoundException"},
		{"missing component version", map[string]any{"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "9.0.0"}}}, 404, "ResourceNotFoundException"},
		{"public component", map[string]any{"components": map[string]any{"aws.greengrass.Nucleus": map[string]any{"componentVersion": "2.14.0"}}}, 404, "ResourceNotFoundException"},
		{"subdeployment", map[string]any{"parentTargetArn": ggGroupARN("us-east-1", "fleet")}, 400, "ValidationException"},
		{"merge not JSON", map[string]any{"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.0.0", "configurationUpdate": map[string]any{"merge": "{"}}}}, 400, "ValidationException"},
		{"merge not object", map[string]any{"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.0.0", "configurationUpdate": map[string]any{"merge": "[1]"}}}}, 400, "ValidationException"},
		{"merge trailing", map[string]any{"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.0.0", "configurationUpdate": map[string]any{"merge": "{} {}"}}}}, 400, "ValidationException"},
		{"reset not pointer", map[string]any{"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.0.0", "configurationUpdate": map[string]any{"reset": []any{"Old"}}}}}, 400, "ValidationException"},
		{"reset bad escape", map[string]any{"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.0.0", "configurationUpdate": map[string]any{"reset": []any{"/a~2b"}}}}}, 400, "ValidationException"},
		{"reset trailing tilde", map[string]any{"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.0.0", "configurationUpdate": map[string]any{"reset": []any{"/a~"}}}}}, 400, "ValidationException"},
		{"runWith control", map[string]any{"components": map[string]any{"com.example.App": map[string]any{"componentVersion": "1.0.0", "runWith": map[string]any{"posixUser": "a\u0000"}}}}, 400, "ValidationException"},
		{"component name control", map[string]any{"components": map[string]any{"a\u0007": map[string]any{"componentVersion": "1.0.0"}}}, 400, "ValidationException"},
		{"name control", map[string]any{"deploymentName": "a\u0000b"}, 400, "ValidationException"},
		{"timeout zero", map[string]any{"iotJobConfiguration": map[string]any{"timeoutConfig": map[string]any{"inProgressTimeoutInMinutes": 0}}}, 400, "ValidationException"},
		{"timeout over 7 days", map[string]any{"iotJobConfiguration": map[string]any{"timeoutConfig": map[string]any{"inProgressTimeoutInMinutes": 10081}}}, 400, "ValidationException"},
		{"increment two decimals", map[string]any{"iotJobConfiguration": map[string]any{"jobExecutionsRolloutConfig": map[string]any{"exponentialRate": map[string]any{"baseRatePerMinute": 1, "incrementFactor": 1.55, "rateIncreaseCriteria": map[string]any{}}}}}, 400, "ValidationException"},
		{"threshold three decimals", map[string]any{"iotJobConfiguration": map[string]any{"abortConfig": map[string]any{"criteriaList": []any{map[string]any{"failureType": "ALL", "action": "CANCEL", "thresholdPercentage": 10.999, "minNumberOfExecutedThings": 1}}}}}, 400, "ValidationException"},
		{"reserved tag", map[string]any{"tags": map[string]any{"AWS:x": "y"}}, 400, "ValidationException"},
	}
	for _, c := range cases {
		got := ggDeploy(h, target, c.extra)
		if got.status != c.status || got.code() != c.code {
			t.Fatalf("%s: want %d %s, got %d %s", c.name, c.status, c.code, got.status, got.raw)
		}
	}
	h.policy.deny["greengrass:CreateDeployment *"] = true
	expect(t, ggDeploy(h, target, nil), 403, "AccessDeniedException")
	if after := ggState(t, h.db); after != before {
		t.Fatalf("refused deployments changed state:\n%s\n%s", before, after)
	}
	delete(h.policy.deny, "greengrass:CreateDeployment *")
	id := ggDeploymentID(t, ggDeploy(h, target, nil))
	arn := "arn:aws:greengrass:us-east-1:" + ggAcct + ":deployments:" + id
	for _, op := range []struct{ action, method, suffix string }{
		{"GetDeployment", "GET", ""}, {"CancelDeployment", "POST", "/cancel"}, {"DeleteDeployment", "DELETE", ""},
	} {
		h.policy.deny["greengrass:"+op.action+" "+arn] = true
		expect(t, gg(h, op.method, "/greengrass/v2/deployments/"+id+op.suffix, nil), 403, "AccessDeniedException")
		delete(h.policy.deny, "greengrass:"+op.action+" "+arn)
		h.policy.deny["greengrass:"+op.action] = true
		expect(t, gg(h, op.method, "/greengrass/v2/deployments/absent"+op.suffix, nil), 403, "AccessDeniedException")
		delete(h.policy.deny, "greengrass:"+op.action)
	}
	h.policy.deny["greengrass:ListDeployments *"] = true
	expect(t, gg(h, "GET", "/greengrass/v2/deployments", nil), 403, "AccessDeniedException")
	if gg(h, "GET", "/greengrass/v2/deployments/"+id, nil).body["deploymentStatus"] != "ACTIVE" {
		t.Fatal("a denied cancel changed the deployment")
	}
}

func TestGreengrassDeploymentListPagesAndRejectsForeignTokens(t *testing.T) {
	h := ggDeploymentLab(t)
	var want []string
	for _, name := range []string{"a", "b", "c"} {
		ggIoT(h, "us-east-1", "/things/page-"+name)
		want = append(want, ggDeploymentID(t, ggDeploy(h, ggThingARN("us-east-1", "page-"+name), nil)))
	}
	// A superseded revision between the listed ones must not take a page slot.
	ggDeploymentID(t, ggDeploy(h, ggThingARN("us-east-1", "page-b"), nil))
	want[1] = str(gg(h, "GET", "/greengrass/v2/deployments?targetArn="+url.QueryEscape(ggThingARN("us-east-1", "page-b")), nil).body["deployments"].([]any)[0].(map[string]any)["deploymentId"])
	want = []string{want[0], want[2], want[1]}
	var got []string
	token := ""
	for page := 0; page < 5; page++ {
		path := "/greengrass/v2/deployments?maxResults=1"
		if token != "" {
			path += "&nextToken=" + token
		}
		r := gg(h, "GET", path, nil)
		expect(t, r, 200, "")
		items := r.body["deployments"].([]any)
		if len(items) != 1 {
			t.Fatalf("page %d %s", page, r.raw)
		}
		got = append(got, str(items[0].(map[string]any)["deploymentId"]))
		token = str(r.body["nextToken"])
		if token == "" {
			break
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("pages %v want %v", got, want)
	}
	first := gg(h, "GET", "/greengrass/v2/deployments?maxResults=1", nil)
	expect(t, gg(h, "GET", "/greengrass/v2/deployments?historyFilter=ALL&nextToken="+str(first.body["nextToken"]), nil), 400, "ValidationException")
	expect(t, ggCall(h, "ap-northeast-1", "GET", "/greengrass/v2/deployments?nextToken="+str(first.body["nextToken"]), nil), 400, "ValidationException")
}

func TestGreengrassConcurrentDeploymentsKeepOneActiveRevision(t *testing.T) {
	h := ggDeploymentLab(t)
	target := ggThingARN("us-east-1", "core-1")
	var wg sync.WaitGroup
	statuses := make(chan int, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- ggDeploy(h, target, nil).status
		}()
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 201 {
			t.Fatalf("concurrent create answered %d", status)
		}
	}
	var active, revisions, distinct int
	if err := h.db.QueryRow("SELECT count(*) FILTER (WHERE status='ACTIVE'), max(revision), count(DISTINCT revision) FROM aws_gg_deployments WHERE target=?", target).Scan(&active, &revisions, &distinct); err != nil {
		t.Fatal(err)
	}
	if active != 1 || revisions != 20 || distinct != 20 {
		t.Fatalf("active %d, max revision %d, distinct %d", active, revisions, distinct)
	}
}

func TestGreengrassDeploymentCreationIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: ggAcct, DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) }}, []*Service{greengrassV2, iotCore})
		if err != nil {
			t.Fatal(err)
		}
		send := func(ctx context.Context, method, path, service string, body any) (int, string) {
			raw, _ := json.Marshal(body)
			req := httptest.NewRequest(method, path, bytes.NewReader(raw)).WithContext(ctx)
			sign(req, service, "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			return recorder.Code, recorder.Body.String()
		}
		if code, body := send(context.Background(), "POST", "/things/core-1", "iot", map[string]any{}); code != 200 {
			t.Fatal(body)
		}
		recipe := base64.StdEncoding.EncodeToString(ggRecipeJSON("f.app", "1.0.0", nil))
		if code, body := send(context.Background(), "POST", "/greengrass/v2/createComponentVersion", "greengrass", map[string]any{"inlineRecipe": recipe}); code != 201 {
			t.Fatal(body)
		}
		if code, body := send(context.Background(), "POST", "/greengrass/v2/deployments", "greengrass", map[string]any{"targetArn": ggThingARN("us-east-1", "core-1")}); code != 201 {
			t.Fatal(body)
		}
		return func(ctx context.Context) error {
			code, body := send(ctx, "POST", "/greengrass/v2/deployments", "greengrass", map[string]any{"targetArn": ggThingARN("us-east-1", "core-1"),
				"clientToken": "fault-token", "components": map[string]any{"f.app": map[string]any{"componentVersion": "1.0.0"}}})
			if code != 201 {
				return fmt.Errorf("status %d: %s", code, body)
			}
			return nil
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

func TestGreengrassUnreportedCoreDevicesDoNotExist(t *testing.T) {
	h := newHarness(t, greengrassV2)
	listed := gg(h, "GET", "/greengrass/v2/coreDevices?status=HEALTHY", nil)
	expect(t, listed, 200, "")
	if devices, ok := listed.body["coreDevices"].([]any); !ok || len(devices) != 0 {
		t.Fatalf("list core devices %s", listed.raw)
	}
	expect(t, gg(h, "GET", "/greengrass/v2/coreDevices?nextToken=00000000000000000000000000000001", nil), 400, "ValidationException")
	for _, method := range []string{"GET", "DELETE"} {
		got := gg(h, method, "/greengrass/v2/coreDevices/core-1", nil)
		expect(t, got, 404, "ResourceNotFoundException")
		ggFields(t, got, "coreDevice", "core-1")
		expect(t, gg(h, method, "/greengrass/v2/coreDevices/"+strings.Repeat("c", 125), nil), 400, "ValidationException")
		expect(t, gg(h, method, "/greengrass/v2/coreDevices/"+strings.Repeat("c", 124), nil), 404, "ResourceNotFoundException")
	}
	arn := "arn:aws:greengrass:us-east-1:" + ggAcct + ":coreDevices:core-1"
	h.policy.deny["greengrass:GetCoreDevice "+arn] = true
	expect(t, gg(h, "GET", "/greengrass/v2/coreDevices/core-1", nil), 403, "AccessDeniedException")
	h.policy.deny["greengrass:ListCoreDevices *"] = true
	expect(t, gg(h, "GET", "/greengrass/v2/coreDevices", nil), 403, "AccessDeniedException")
	h.policy.deny["greengrass:DeleteCoreDevice"] = true
	expect(t, gg(h, "DELETE", "/greengrass/v2/coreDevices/core-1", nil), 403, "AccessDeniedException")
	expect(t, gg(h, "GET", "/tags/"+url.PathEscape(arn), nil), 404, "ResourceNotFoundException")
}

func TestGreengrassConnectivityInfoUsesTheSharedV1V2WireShape(t *testing.T) {
	h := newHarness(t, greengrassV2)
	path := "/greengrass/things/core-1/connectivityInfo"
	empty := gg(h, "GET", path, nil)
	expect(t, empty, 200, "")
	if len(empty.body) != 0 {
		t.Fatalf("no connectivity information was set: %s", empty.raw)
	}
	info := []any{map[string]any{"Id": "lan", "HostAddress": "192.0.2.10", "PortNumber": 8883, "Metadata": "primary"}}
	updated := gg(h, "PUT", path, map[string]any{"ConnectivityInfo": info})
	expect(t, updated, 200, "")
	version := str(updated.body["Version"])
	if len(version) != 36 || !strings.Contains(updated.raw, `"Version"`) {
		t.Fatalf("update %s", updated.raw)
	}
	got := gg(h, "GET", path, nil)
	if !strings.Contains(got.raw, `"ConnectivityInfo":[{`) || !strings.Contains(got.raw, `"HostAddress":"192.0.2.10"`) || !strings.Contains(got.raw, `"PortNumber":8883`) {
		t.Fatalf("connectivity information must use the capitalized wire names V1 and V2 share: %s", got.raw)
	}
	again := gg(h, "PUT", path, map[string]any{"ConnectivityInfo": []any{}})
	if str(again.body["Version"]) == version {
		t.Fatal("every update must produce a new version")
	}
	if got := ggCall(h, "ap-northeast-1", "GET", path, nil); len(got.body) != 0 {
		t.Fatalf("connectivity information leaked to another Region: %s", got.raw)
	}
	expect(t, gg(h, "PUT", path, map[string]any{"ConnectivityInfo": []any{map[string]any{"HostAddress": "a\u0000"}}}), 400, "ValidationException")
	expect(t, gg(h, "PUT", path, map[string]any{"ConnectivityInfo": []any{map[string]any{"PortNumber": 65536}}}), 400, "ValidationException")
	expect(t, gg(h, "PUT", "/greengrass/things/"+strings.Repeat("t", 125)+"/connectivityInfo", map[string]any{"ConnectivityInfo": []any{}}), 400, "ValidationException")
	arn := "arn:aws:greengrass:us-east-1:" + ggAcct + ":/greengrass/things/core-1/connectivityInfo"
	h.policy.deny["greengrass:UpdateConnectivityInfo "+arn] = true
	before := ggState(t, h.db)
	expect(t, gg(h, "PUT", path, map[string]any{"ConnectivityInfo": info}), 403, "AccessDeniedException")
	if ggState(t, h.db) != before {
		t.Fatal("a denied update changed state")
	}
	h.policy.deny["greengrass:GetConnectivityInfo "+arn] = true
	expect(t, gg(h, "GET", path, nil), 403, "AccessDeniedException")
	restarted := newHarnessOnServices(t, h.db, greengrassV2)
	if got := gg(restarted, "GET", path, nil); got.status != 200 || !strings.Contains(got.raw, `"ConnectivityInfo":[]`) {
		t.Fatalf("connectivity information lost on restart: %s", got.raw)
	}
}

func TestGreengrassTagsFollowTheirResource(t *testing.T) {
	h := ggDeploymentLab(t)
	version := ggVersionARN("us-east-1", "com.example.App", "1.0.0")
	component := "arn:aws:greengrass:us-east-1:" + ggAcct + ":components:com.example.App"
	id := ggDeploymentID(t, ggDeploy(h, ggThingARN("us-east-1", "core-1"), nil))
	deployment := "arn:aws:greengrass:us-east-1:" + ggAcct + ":deployments:" + id
	for _, arn := range []string{version, component, deployment} {
		path := "/tags/" + url.PathEscape(arn)
		expect(t, gg(h, "POST", path, map[string]any{"tags": map[string]any{"a": "1", "b": "2"}}), 200, "")
		expect(t, gg(h, "DELETE", path+"?tagKeys=a", nil), 200, "")
		listed := gg(h, "GET", path, nil)
		if tags := listed.body["tags"].(map[string]any); len(tags) != 1 || tags["b"] != "2" {
			t.Fatalf("%s tags %s", arn, listed.raw)
		}
		expect(t, gg(h, "POST", path, map[string]any{"tags": map[string]any{"aws:reserved": "x"}}), 400, "ValidationException")
		expect(t, gg(h, "DELETE", path+"?tagKeys=aws%3Areserved", nil), 400, "ValidationException")
		many := map[string]any{}
		for i := 0; i < ggTagLimit; i++ {
			many[fmt.Sprintf("k%d", i)] = "v"
		}
		expect(t, gg(h, "POST", path, map[string]any{"tags": many}), 400, "ValidationException")
		h.policy.deny["greengrass:TagResource "+arn] = true
		expect(t, gg(h, "POST", path, map[string]any{"tags": map[string]any{"c": "3"}}), 403, "AccessDeniedException")
		delete(h.policy.deny, "greengrass:TagResource "+arn)
		h.policy.deny["greengrass:UntagResource "+arn] = true
		expect(t, gg(h, "DELETE", path+"?tagKeys=b", nil), 403, "AccessDeniedException")
		delete(h.policy.deny, "greengrass:UntagResource "+arn)
		h.policy.deny["greengrass:ListTagsForResource "+arn] = true
		expect(t, gg(h, "GET", path, nil), 403, "AccessDeniedException")
		delete(h.policy.deny, "greengrass:ListTagsForResource "+arn)
		if tags := gg(h, "GET", path, nil).body["tags"].(map[string]any); len(tags) != 1 {
			t.Fatalf("a refused tag change was applied: %v", tags)
		}
		expect(t, ggCall(h, "ap-northeast-1", "GET", "/tags/"+url.PathEscape(arn), nil), 404, "ResourceNotFoundException")
		expect(t, ggCall(h, "ap-northeast-1", "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"z": "1"}}), 404, "ResourceNotFoundException")
	}
	described := gg(h, "GET", ggComponentPath(version, "/metadata"), nil)
	if described.body["tags"].(map[string]any)["b"] != "2" {
		t.Fatalf("DescribeComponent must return the version tags: %s", described.raw)
	}
	expect(t, gg(h, "GET", "/tags/"+url.PathEscape(ggVersionARN("us-east-1", "com.example.App", "7.0.0")), nil), 404, "ResourceNotFoundException")
	expect(t, gg(h, "GET", "/tags/"+url.PathEscape("arn:aws:greengrass:us-east-1:"+ggAcct+":components:a:b"), nil), 400, "ValidationException")
}

func TestGreengrassV1OnlyPathsAndUnboundV2OperationsAreRefused(t *testing.T) {
	h := newHarness(t, greengrassV2)
	// AWS ended support for the V1 API on October 7, 2026: its paths match no operation.
	for _, path := range []struct{ method, path string }{
		{"POST", "/greengrass/groups"}, {"GET", "/greengrass/groups"}, {"POST", "/greengrass/definition/cores"}, {"GET", "/greengrass/bulk/deployments"},
	} {
		expect(t, gg(h, path.method, path.path, map[string]any{}), 404, "UnknownOperationException")
	}
	for _, path := range []struct{ method, path string }{
		{"POST", "/greengrass/v2/resolveComponentCandidates"},
		{"GET", ggComponentPath(ggVersionARN("us-east-1", "a", "1.0.0"), "/artifacts/a.zip")},
		{"POST", "/greengrass/v2/coreDevices/core-1/associateClientDevices"},
	} {
		expect(t, gg(h, path.method, path.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestGreengrassServiceRoleRowsOfThePreviousReleaseStillLoad(t *testing.T) {
	h := newHarness(t, greengrassV2)
	role := "arn:aws:iam::000000000000:role/Greengrass_ServiceRole"
	// The generic association path is unchanged from the previous release,
	// so it writes the row exactly as that release did.
	expect(t, gg(h, "PUT", "/greengrass/servicerole", map[string]any{"RoleArn": role}), 200, "")
	var document string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE service='greengrassv2' AND kind='serviceRole'").Scan(&document); err != nil {
		t.Fatal(err)
	}
	restarted := newHarnessOnServices(t, h.db, greengrassV2)
	got := gg(restarted, "GET", "/greengrass/servicerole", nil)
	if got.status != 200 || got.body["RoleArn"] != role || !strings.Contains(document, role) {
		t.Fatalf("stored service role %s from %s", got.raw, document)
	}
	expect(t, gg(restarted, "DELETE", "/greengrass/servicerole", nil), 200, "")
}

// ggDecide makes the authorizer answer decisions[action] (default allowed).
func ggDecide(h *harness, decisions map[string]string) {
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		h.policy.mu.Lock()
		h.policy.calls = append(h.policy.calls, action+" "+resource)
		h.policy.mu.Unlock()
		if d, ok := decisions[action]; ok {
			return d, nil
		}
		return "allowed", nil
	}
}

func TestGreengrassCreatesWithTagsNeedTagResource(t *testing.T) {
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		h := ggDeploymentLab(t)
		before := ggState(t, h.db)
		ggDecide(h, map[string]string{"greengrass:TagResource": decision})
		expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("tag.c", "1.0.0", nil), map[string]any{"tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
		expect(t, ggDeploy(h, ggThingARN("us-east-1", "core-1"), map[string]any{"tags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
		if ggState(t, h.db) != before {
			t.Fatalf("%s on TagResource: a create with tags stored state", decision)
		}
		// Without tags the create does not ask for TagResource.
		h.policy.calls = nil
		expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("tag.c", "1.0.0", nil), nil), 201, "")
		ggDeploymentID(t, ggDeploy(h, ggThingARN("us-east-1", "core-1"), nil))
		for _, call := range h.policy.calls {
			if strings.HasPrefix(call, "greengrass:TagResource") {
				t.Fatalf("an untagged create checked %s", call)
			}
		}
	}
	h := ggDeploymentLab(t)
	ggDecide(h, nil)
	expect(t, ggCreate(h, "us-east-1", ggRecipeJSON("tag.c", "1.0.0", nil), map[string]any{"tags": map[string]any{"k": "v"}}), 201, "")
	id := ggDeploymentID(t, ggDeploy(h, ggThingARN("us-east-1", "core-1"), map[string]any{"tags": map[string]any{"k": "v"}}))
	want := map[string]bool{
		"greengrass:TagResource " + ggVersionARN("us-east-1", "tag.c", "1.0.0"):                false,
		"greengrass:TagResource arn:aws:greengrass:us-east-1:" + ggAcct + ":deployments:" + id: false,
	}
	for _, call := range h.policy.calls {
		if _, ok := want[call]; ok {
			want[call] = true
		}
	}
	for call, seen := range want {
		if !seen {
			t.Fatalf("missing authorization %s in %v", call, h.policy.calls)
		}
	}
}

func TestGreengrassServiceRoleAssociationNeedsPassRole(t *testing.T) {
	role := "arn:aws:iam::000000000000:role/Greengrass_ServiceRole"
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		h := newHarness(t, greengrassV2)
		ggDecide(h, map[string]string{"iam:PassRole": decision})
		expect(t, gg(h, "PUT", "/greengrass/servicerole", map[string]any{"RoleArn": role}), 403, "AccessDeniedException")
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='greengrassv2'").Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s on iam:PassRole stored the association (%d, %v)", decision, n, err)
		}
	}
	h := newHarness(t, greengrassV2)
	ggDecide(h, nil)
	expect(t, gg(h, "PUT", "/greengrass/servicerole", map[string]any{"RoleArn": role}), 200, "")
	if h.policy.calls[0] != "iam:PassRole "+role {
		t.Fatalf("iam:PassRole must be checked on the role: %v", h.policy.calls)
	}
}
