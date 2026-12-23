package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestInspectorScansFunctionsWithTheOperatorsFile(t *testing.T) {
	// https://peps.python.org/pep-0440/ (summary of permitted suffixes and relative ordering)
	ordered := []string{"1.0.dev456", "1.0a1", "1.0a2.dev456", "1.0a12", "1.0b1.dev456", "1.0b2", "1.0b2.post345", "1.0rc1", "1.0", "1.0+abc.5", "1.0+5", "1.0.post456.dev34", "1.0.post456", "1.1.dev1", "1.10", "1!0.1"}
	for i := 1; i < len(ordered); i++ {
		if slices.Compare(pythonVersion(ordered[i-1]), pythonVersion(ordered[i])) >= 0 {
			t.Fatalf("%s must be earlier than %s", ordered[i-1], ordered[i])
		}
	}
	wide := strings.Join(strings.Split("flask==2.2", ""), "\x00")
	for content, want := range map[string]int{"\ufeffflask==2.2\n": 1, "\xff\xfe" + wide + "\x00": 1, "\xfe\xff\x00" + wide: 1, "a==1\rflask==2.2": 2, wide + "\x00": -1} {
		var code bytes.Buffer
		archive := zip.NewWriter(&code)
		file, _ := archive.Create("requirements.txt")
		fmt.Fprint(file, content)
		_ = archive.Close()
		packages, err := inspectorPackages(code.Bytes())
		if (err != nil) != (want < 0) || err == nil && (len(packages) != want || packages[want-1].name != "flask" || packages[want-1].version != "2.2") {
			t.Fatalf("%q: %v %v", content, packages, err)
		}
	}
	h := newHarness(t, inspector)
	function := InspectorFunction{Name: "shop", ARN: "arn:aws:lambda:us-east-1:000000000000:function:shop", Role: "arn:aws:iam::000000000000:role/worker", Runtime: "PYTHON_3_12", Modified: h.now}
	deploy := func(files ...string) {
		var code bytes.Buffer
		archive := zip.NewWriter(&code)
		for i := 0; i < len(files); i += 2 {
			file, _ := archive.Create(files[i])
			fmt.Fprint(file, files[i+1])
		}
		_ = archive.Close()
		function.Code, function.CodeSHA256 = code.Bytes(), fmt.Sprintf("%x", code.Len())+files[1]
	}
	h.engine.cfg.InspectorFunctions = func(context.Context, *sql.Tx, string) ([]InspectorFunction, error) {
		return []InspectorFunction{function}, nil
	}
	load := func(affected string) error {
		path := filepath.Join(t.TempDir(), "vulnerabilities.json")
		content := `{"version":"2026-12","vulnerabilities":[{"id":"LOCAL-1","source":"exercise","severity":"HIGH","description":"Example.","affected":[` + affected + `]}]}`
		_ = os.WriteFile(path, []byte(content), 0o600)
		data, err := LoadInspectorVulnerabilities(path)
		if err == nil {
			h.engine.cfg.InspectorVulnerabilities = data
		}
		return err
	}
	post := func(path string, input map[string]any) reply { return h.rest("inspector2", "POST", path, input) }
	first := func(path, list string, criteria map[string]any) map[string]any {
		t.Helper()
		if criteria == nil {
			criteria = map[string]any{}
		}
		got := post(path, map[string]any{"filterCriteria": criteria})
		expect(t, got, 200, "")
		items := append(got.body[list].([]any), map[string]any(nil))
		if len(items) > 2 {
			t.Fatalf("%s: %s", path, got.raw)
		}
		return items[0].(map[string]any)
	}
	finding := func() map[string]any { t.Helper(); return first("/findings/list", "findings", nil) }
	reason := func(want string) {
		t.Helper()
		if got := lookupPath(first("/coverage/list", "coveredResources", nil), "scanStatus.reason"); got != want {
			t.Fatalf("reason %v, want %s", got, want)
		}
	}
	equals := func(value string) []any { return []any{map[string]any{"comparison": "EQUALS", "value": value}} }

	deploy("app.py", "1", "Flask-2.3.1.dist-info/METADATA", "Metadata-Version: 2.1\nName: Flask\nVersion: 2.3.1\n\nVersion: 9\n", "requirements.txt", "# flask==1.0\nflask[async]==2.2 ; python_version>'3'\nwerkzeug>=1\n")
	expect(t, post("/enable", map[string]any{"resourceTypes": []any{"LAMBDA", "EC2"}}), 400, "ValidationException")
	h.policy.deny = map[string]bool{"inspector2:Enable": true}
	expect(t, post("/enable", map[string]any{"resourceTypes": []any{"LAMBDA"}}), 403, "AccessDeniedException")
	h.policy.deny = nil
	enabled := post("/enable", map[string]any{"resourceTypes": []any{"LAMBDA"}, "accountIds": []any{"000000000000", "111122223333"}})
	expect(t, enabled, 200, "")
	if !strings.Contains(enabled.raw, `"lambda":"ENABLED"`) || !strings.Contains(enabled.raw, `"ec2":"DISABLED"`) || len(enabled.body["failedAccounts"].([]any)) != 1 {
		t.Fatalf("enable %s", enabled.raw)
	}
	if reason("PENDING_INITIAL_SCAN"); finding() != nil {
		t.Fatal("found something without the operator's file")
	}

	for _, refused := range []string{`"flask","introduced":"2.0","fixed":"2.0.0"`, `"flask","fixedIn":"2.0"`, `"flask "`, `"flask[async]"`, `"flask==2.2"`, `"org.apache:log4j"`} {
		if load(`{"package":`+refused+`}`) == nil {
			t.Fatalf("loaded a file with the package %s", refused)
		}
	}
	if err := load(`{"package":"FLASK","introduced":"2.3","fixed":"2.3.2"},{"package":"flask","fixed":"2.2.5"}`); err != nil {
		t.Fatal(err)
	}
	got := finding()
	if reason("SUCCESSFUL"); got["status"] != "ACTIVE" || got["severity"] != "HIGH" || got["fixAvailable"] != "YES" || len(refItems(got, "packageVulnerabilityDetails.vulnerablePackages[]")) != 2 ||
		!strings.Contains(str(got["description"]), "vulnerabilities.json, version 2026-12 (SHA-256 "+h.engine.cfg.InspectorVulnerabilities.digest) {
		t.Fatalf("finding %v", got)
	}
	arn := got["findingArn"]
	both := map[string]any{"severity": append(equals("LOW"), equals("HIGH")...), "vulnerablePackages": []any{map[string]any{"name": equals("flask")[0], "version": equals("2.2")[0]}}}
	if first("/findings/list", "findings", both) == nil || first("/findings/list", "findings", map[string]any{"ec2InstanceVpcId": equals("vpc-1")}) != nil {
		t.Fatal("criteria are not evaluated")
	}
	expect(t, post("/tags/"+strings.ReplaceAll(str(arn), "/", "%2F"), map[string]any{"tags": map[string]any{"a": "b"}}), 400, "ValidationException")

	rule := post("/filters/create", map[string]any{"name": "accepted", "action": "SUPPRESS", "filterCriteria": map[string]any{"vulnerabilityId": equals("LOCAL-1")}})
	expect(t, rule, 200, "")
	if got = finding(); got["status"] != "SUPPRESSED" {
		t.Fatalf("a SUPPRESS filter left %v", got["status"])
	}
	expect(t, post("/filters/delete", map[string]any{"arn": rule.body["arn"]}), 200, "")

	vulnerable := function
	deploy("app.py", "2", "requirements.txt", "flask==2.3.2\n")
	if got = finding(); got["status"] != "CLOSED" || got["findingArn"] != arn {
		t.Fatalf("after the update: %v", got)
	}
	h.now, function = h.now.Add(6*24*time.Hour), vulnerable
	if got = finding(); got["status"] != "ACTIVE" || got["findingArn"] != arn {
		t.Fatalf("after the vulnerable version came back: %v", got)
	}
	function.Tags = map[string]string{"InspectorExclusion": "LambdaStandardScanning"}
	if reason("EXCLUDED_BY_TAG"); finding()["status"] != "CLOSED" {
		t.Fatal("an excluded function keeps an open finding")
	}
	h.now = h.now.Add(3 * 24 * time.Hour)
	if finding() != nil {
		t.Fatal("the closed finding of an excluded function outlived 3 days")
	}
	expect(t, post("/disable", map[string]any{}), 200, "")
	if first("/coverage/list", "coveredResources", nil) != nil {
		t.Fatal("Disable left coverage")
	}
}
