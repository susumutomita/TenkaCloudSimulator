package catalog

import (
	"encoding/json"
	"errors"
	"net/url"
	"testing"
	"time"
)

// ggReportCore reports core-1 with status and installed components.
func ggReportCore(h *harness, thing, status string, installed string) error {
	h.t.Helper()
	report := GreengrassCoreReport{Region: "us-east-1", CoreDevice: map[string]any{"coreDeviceThingName": thing, "coreVersion": "2.14.0",
		"platform": "linux", "architecture": "amd64", "runtime": "aws_nucleus_classic", "status": status}}
	if err := json.Unmarshal([]byte(installed), &report.InstalledComponents); err != nil {
		h.t.Fatal(err)
	}
	_, err := h.engine.ReportGreengrassCoreDevice(h.t.Context(), report)
	return err
}

// A core device is the operator's report: it is listed, read, tagged and
// deleted, its components follow the last report, and the deployments of its
// thing and thing groups stay queued because nothing delivers them.
func TestGreengrassCoreDeviceFollowsTheOperatorReportAndRunsNothing(t *testing.T) {
	h := ggDeploymentLab(t)
	first := h.now
	const app, nucleus = `{"componentName":"com.example.App","componentVersion":"1.0.0","lifecycleState":"RUNNING","isRoot":true}`,
		`{"componentName":"aws.greengrass.Nucleus","componentVersion":"2.14.0","lifecycleState":"FINISHED","isRoot":false}`
	if err := ggReportCore(h, "core-1", "HEALTHY", "["+app+","+nucleus+"]"); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Minute)
	if err := ggReportCore(h, "core-1", "UNHEALTHY", `[`+app+`,{"componentName":"com.example.Old","componentVersion":"0.1.0","lifecycleState":"BROKEN","isRoot":true,"lifecycleStatusCodes":["RUN_ERROR"]}]`); err != nil {
		t.Fatal(err)
	}
	seconds := func(at time.Time) json.Number {
		raw, _ := json.Marshal(float64(at.UnixMilli()) / 1000)
		return json.Number(raw)
	}
	core := "/greengrass/v2/coreDevices/core-1"
	got := gg(h, "GET", core, nil)
	if got.status != 200 || got.body["status"] != "UNHEALTHY" || got.body["coreVersion"] != "2.14.0" || got.body["lastStatusUpdateTimestamp"] != seconds(h.now) {
		t.Fatalf("core device %d %s", got.status, got.raw)
	}
	for query, want := range map[string]int{"": 1, "?status=UNHEALTHY&runtime=aws_nucleus_classic": 1, "?status=HEALTHY": 0, "?thingGroupArn=" + url.QueryEscape(ggGroupARN("us-east-1", "fleet")): 0} {
		if listed := gg(h, "GET", "/greengrass/v2/coreDevices"+query, nil); listed.status != 200 || len(listed.body["coreDevices"].([]any)) != want {
			t.Fatalf("list %q: %s", query, listed.raw)
		}
	}
	page := gg(h, "GET", core+"/installedComponents?maxResults=1", nil)
	next := gg(h, "GET", core+"/installedComponents?nextToken="+str(page.body["nextToken"]), nil)
	kept, broken := lookupPath(page.body, "installedComponents").([]any)[0].(map[string]any), lookupPath(next.body, "installedComponents").([]any)
	if kept["lastStatusChangeTimestamp"] != seconds(first) || kept["lastReportedTimestamp"] != seconds(h.now) || len(broken) != 1 || broken[0].(map[string]any)["lifecycleState"] != "BROKEN" {
		t.Fatalf("installed components %s %s", page.raw, next.raw)
	}

	expect(t, ggIoTMember(h, "fleet", "core-1"), 200, "")
	group := ggDeploymentID(t, ggDeploy(h, ggGroupARN("us-east-1", "fleet"), nil))
	single := ggDeploymentID(t, ggDeploy(h, ggThingARN("us-east-1", "core-1"), nil))
	h.now = h.now.Add(time.Minute)
	expect(t, gg(h, "POST", "/greengrass/v2/deployments/"+single+"/cancel", nil), 200, "")
	effective := gg(h, "GET", core+"/effectiveDeployments", nil)
	jobs := effective.body["effectiveDeployments"].([]any)
	if len(jobs) != 2 {
		t.Fatalf("effective deployments %s", effective.raw)
	}
	queued, canceled := jobs[0].(map[string]any), jobs[1].(map[string]any)
	if queued["deploymentId"] != group || queued["coreDeviceExecutionStatus"] != "QUEUED" || queued["reason"] != ggNotDelivered ||
		canceled["deploymentId"] != single || canceled["coreDeviceExecutionStatus"] != "CANCELED" || canceled["modifiedTimestamp"] != seconds(h.now) {
		t.Fatalf("effective deployments %s", effective.raw)
	}

	arn := "arn:aws:greengrass:us-east-1:" + ggAcct + ":coreDevices:core-1"
	expect(t, gg(h, "POST", "/tags/"+url.PathEscape(arn), map[string]any{"tags": map[string]any{"site": "a"}}), 200, "")
	for action, path := range map[string]string{"ListInstalledComponents": core + "/installedComponents", "ListEffectiveDeployments": core + "/effectiveDeployments"} {
		h.policy.deny["greengrass:"+action+" "+arn] = true
		expect(t, gg(h, "GET", path, nil), 403, "AccessDeniedException")
	}
	if tagged := gg(newHarnessOnServices(t, h.db, greengrassV2, iotCore), "GET", core, nil); lookupPath(tagged.body, "tags.site") != "a" {
		t.Fatalf("reopened core device %s", tagged.raw)
	}
	expect(t, gg(h, "DELETE", core, nil), 204, "")
	expect(t, gg(h, "GET", core, nil), 404, "ResourceNotFoundException")
}

func TestGreengrassCoreReportRefusalsStoreNothing(t *testing.T) {
	h := ggDeploymentLab(t)
	before := ggState(t, h.db)
	for name, c := range map[string]struct {
		thing, status, installed string
		code                     int
	}{
		"unknown thing":        {"absent", "HEALTHY", `[]`, 404},
		"unknown status":       {"core-1", "RUNNING", `[]`, 400},
		"healthy but broken":   {"core-1", "HEALTHY", `[{"componentName":"a","componentVersion":"1.0.0","lifecycleState":"BROKEN","isRoot":true}]`, 400},
		"claimed installation": {"core-1", "HEALTHY", `[{"componentName":"a","componentVersion":"1.0.0","lifecycleState":"RUNNING","isRoot":true,"lastInstallationSource":"LOCAL"}]`, 400},
	} {
		var refused *ControlError
		if err := ggReportCore(h, c.thing, c.status, c.installed); !errors.As(err, &refused) || refused.Status != c.code {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if ggState(t, h.db) != before {
		t.Fatal("a refused report stored state")
	}
}
