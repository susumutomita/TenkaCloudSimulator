package catalog

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDeviceFarmUploadsAndRuns drives one app from its upload URL to a run
// that ends without a device, and the refusals around that path.
func TestDeviceFarmUploadsAndRuns(t *testing.T) {
	h := dfHarness(t)
	project := dfProjectARN(h, "app")
	pool := dfPoolARN(h, project, "phones")
	call := func(want int, code, op string, in map[string]any) map[string]any {
		t.Helper()
		r := df(h, op, in)
		expect(t, r, want, code)
		for _, member := range []string{"upload", "run"} {
			if value, ok := r.body[member].(map[string]any); ok {
				return value
			}
		}
		return r.body
	}
	send := func(want int, code, method string, upload map[string]any, body string) string {
		t.Helper()
		r := h.do(httptest.NewRequest(method, str(upload["url"]), strings.NewReader(body)))
		expect(t, r, want, code)
		return r.raw
	}
	arn := func(value map[string]any) map[string]any { return map[string]any{"arn": value["arn"]} }
	create := func(name, kind string) map[string]any {
		t.Helper()
		return call(200, "", "CreateUpload", map[string]any{"projectArn": project, "name": name, "type": kind})
	}

	// The URL takes the file once; the checks of the simulator settle the upload.
	call(400, "ArgumentException", "CreateUpload", map[string]any{"projectArn": project, "name": "site.zip", "type": "WEB_APP"})
	call(400, "ArgumentException", "CreateUpload", map[string]any{"projectArn": project, "name": "app.zip", "type": "ANDROID_APP"})
	app, broken, late := create("app.apk", "ANDROID_APP"), create("broken.apk", "ANDROID_APP"), create("late.apk", "ANDROID_APP")
	if app["status"] != "INITIALIZED" || app["category"] != "PRIVATE" {
		t.Fatalf("new upload %v", app)
	}
	apk := string(tnbZip(t, map[string]string{"AndroidManifest.xml": "", "classes.dex": ""}))
	send(400, "NotFoundException", http.MethodGet, app, "")
	h.policy.deny["devicefarm:CreateUpload "+project] = true
	send(403, "AccessDeniedException", http.MethodPut, app, apk)
	h.policy.deny = map[string]bool{}
	send(200, "", http.MethodPut, app, apk)
	send(400, "ArgumentException", http.MethodPut, app, apk)
	if got := send(200, "", http.MethodGet, app, ""); got != apk {
		t.Fatalf("stored file differs: %d bytes", len(got))
	}
	send(200, "", http.MethodPut, broken, string(tnbZip(t, map[string]string{"classes.dex": ""})))
	if got := call(200, "", "GetUpload", arn(broken)); got["status"] != "FAILED" || !strings.Contains(str(got["message"]), "ANDROID_APP_AAPT_DUMP_XMLTREE_FAILED") {
		t.Fatalf("broken upload %v", got)
	}
	spec := create("steps.yml", "INSTRUMENTATION_TEST_SPEC")
	send(200, "", http.MethodPut, spec, "version: 0.1\nphases:\n  test:\n    commands:\n      - ./gradlew test\n")
	tests := create("tests.apk", "INSTRUMENTATION_TEST_PACKAGE")
	send(200, "", http.MethodPut, tests, apk)
	if got := call(200, "", "ListUploads", map[string]any{"arn": project, "type": "ANDROID_APP"})["uploads"].([]any); len(got) != 3 {
		t.Fatalf("app uploads %v", got)
	}
	call(400, "ArgumentException", "TagResource", map[string]any{"ResourceARN": app["arn"], "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})

	// A run needs processed uploads of the right type and one device choice.
	request := func(app map[string]any) map[string]any {
		return map[string]any{"projectArn": project, "appArn": app["arn"], "devicePoolArn": pool, "name": "nightly",
			"test": map[string]any{"type": "INSTRUMENTATION", "testPackageArn": tests["arn"], "testSpecArn": spec["arn"]}}
	}
	call(400, "ArgumentException", "ScheduleRun", request(broken))
	noDevices := request(app)
	delete(noDevices, "devicePoolArn")
	call(400, "ArgumentException", "ScheduleRun", noDevices)
	h.policy.deny["devicefarm:ScheduleRun "+pool] = true
	call(403, "AccessDeniedException", "ScheduleRun", request(app))
	h.policy.deny = map[string]bool{}
	run := call(200, "", "ScheduleRun", request(app))
	if run["status"] != "PENDING_DEVICE" || run["result"] != "PENDING" || run["platform"] != "ANDROID" || run["appUpload"] != app["arn"] || asText(run["jobTimeoutMinutes"]) != "150" {
		t.Fatalf("scheduled run %v", run)
	}
	call(400, "ArgumentException", "DeleteRun", arn(run))
	call(400, "ArgumentException", "DeleteProject", map[string]any{"arn": project})
	stopped := call(200, "", "StopRun", arn(call(200, "", "ScheduleRun", request(app))))
	if stopped["status"] != "COMPLETED" || stopped["result"] != "STOPPED" {
		t.Fatalf("stopped run %v", stopped)
	}

	// No device takes the run: it ends as an error and never reports a test.
	h.now = h.now.Add(dfRunWait)
	ended := call(200, "", "GetRun", arn(run))
	if ended["status"] != "COMPLETED" || ended["result"] != "ERRORED" || ended["started"] != nil || asText(ended["totalJobs"]) != "0" || ended["message"] != dfRunNoDevice {
		t.Fatalf("ended run %v", ended)
	}
	if jobs := call(200, "", "ListJobs", arn(run))["jobs"].([]any); len(jobs) != 0 {
		t.Fatalf("jobs %v", jobs)
	}
	call(400, "ArgumentException", "StopRun", arn(run))
	call(200, "", "DeleteRun", arn(run))
	if runs := call(200, "", "ListRuns", map[string]any{"arn": project})["runs"].([]any); len(runs) != 1 {
		t.Fatalf("runs %v", runs)
	}
	h.now = h.now.Add(dfUploadLife)
	send(403, "AccessDeniedException", http.MethodPut, late, apk)
	call(200, "", "DeleteUpload", arn(app))
	call(200, "", "DeleteProject", map[string]any{"arn": project})
	var files int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_devicefarm_uploads").Scan(&files); err != nil || files != 0 {
		t.Fatalf("%d files outlive their project: %v", files, err)
	}
}
