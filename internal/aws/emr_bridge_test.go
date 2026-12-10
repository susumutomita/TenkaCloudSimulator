package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// emrFixture builds the native stores, the EMR catalog service on top of them
// and a settable clock.
type emrFixture struct {
	t      *testing.T
	state  *core.Store
	s3     *S3Store
	iam    *IAMRoleStore
	engine *catalog.Engine
	now    time.Time
	deny   map[string]bool
}

const (
	emrEC2Trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"ec2.amazonaws.com"}}]}`
	emrSvcTrust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sts:AssumeRole","Principal":{"Service":"elasticmapreduce.amazonaws.com"}}]}`
)

func newEMRFixture(t *testing.T) *emrFixture {
	t.Helper()
	state, s3 := s3TestState(t)
	iam, err := NewIAMRoleStore(state.Database())
	if err != nil {
		t.Fatal(err)
	}
	f := &emrFixture{t: t, state: state, s3: s3, iam: iam, now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC), deny: map[string]bool{}}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "emr" {
			services = append(services, svc)
		}
	}
	f.engine, err = catalog.New(state.Database(), catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "operator",
		Now: func() time.Time { return f.now }, EMR: LocalEMR(),
		Authorize: func(_ context.Context, _ string, action, resource string) (string, error) {
			if f.deny[action] || f.deny[action+" "+resource] {
				return "explicit-deny", nil
			}
			return "allowed", nil
		}}, services)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *emrFixture) role(name, trust, policy string) IAMRole {
	f.t.Helper()
	role, err := f.iam.Create(f.t.Context(), name, trust, "", 3600)
	if err != nil {
		f.t.Fatal(err)
	}
	if policy != "" {
		if err := f.iam.PutPolicy(f.t.Context(), name, "p", policy); err != nil {
			f.t.Fatal(err)
		}
	}
	return role
}

func (f *emrFixture) profile(name string, role IAMRole) IAMInstanceProfile {
	f.t.Helper()
	p, err := f.iam.CreateInstanceProfile(f.t.Context(), name)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.iam.ChangeInstanceProfileRole(f.t.Context(), name, p.InstanceProfileID, role.RoleName, role.RoleID, true); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func (f *emrFixture) call(op string, input any) (int, map[string]any) {
	f.t.Helper()
	raw, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "ElasticMapReduce."+op)
	req.Header.Set("X-Simulator-Region", "us-east-1")
	w := httptest.NewRecorder()
	f.engine.ServeHTTP(w, req)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func (f *emrFixture) mustCall(op string, input any) map[string]any {
	f.t.Helper()
	code, body := f.call(op, input)
	if code != 200 {
		f.t.Fatalf("%s: %d %v", op, code, body)
	}
	return body
}

func emrCopyStep(src, dst string) map[string]any {
	return map[string]any{"Name": "copy", "ActionOnFailure": "CONTINUE", "HadoopJarStep": map[string]any{
		"Jar": "command-runner.jar", "Args": []any{"s3-dist-cp", "--src=s3://" + src, "--dest=s3://" + dst}}}
}

func emrRunInput(keepAlive bool, steps ...any) map[string]any {
	in := map[string]any{"Name": "etl", "ReleaseLabel": "emr-6.15.0", "ServiceRole": "emr-service", "JobFlowRole": "emr-ec2",
		"Instances": map[string]any{"KeepJobFlowAliveWhenNoSteps": keepAlive, "InstanceGroups": []any{
			map[string]any{"InstanceRole": "MASTER", "InstanceType": "m5.xlarge", "InstanceCount": 1}}}}
	if len(steps) > 0 {
		in["Steps"] = steps
	}
	return in
}

const emrFullAccess = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket","s3:GetObject","s3:PutObject"],"Resource":["arn:aws:s3:::versions-test","arn:aws:s3:::versions-test/*"]}]}`

// setup creates the roles, the profile and returns the profile.
func (f *emrFixture) setup(policy string) (IAMRole, IAMInstanceProfile) {
	f.role("emr-service", emrSvcTrust, "")
	ec2 := f.role("emr-ec2", emrEC2Trust, policy)
	return ec2, f.profile("emr-ec2", ec2)
}

func (f *emrFixture) objects(prefix string) map[string]string {
	f.t.Helper()
	versions, err := f.s3.Versions("versions-test")
	if err != nil {
		f.t.Fatal(err)
	}
	out := map[string]string{}
	for _, v := range versions {
		if strings.HasPrefix(v.Key, prefix) && v.Latest && !v.Marker {
			current, err := f.s3.Get("versions-test", v.Key, "")
			if err != nil {
				f.t.Fatal(err)
			}
			out[v.Key] = string(current.Data) + "|" + current.ContentType
		}
	}
	return out
}

func (f *emrFixture) versionsOf(key string) int {
	f.t.Helper()
	versions, err := f.s3.Versions("versions-test")
	if err != nil {
		f.t.Fatal(err)
	}
	n := 0
	for _, v := range versions {
		if v.Key == key {
			n++
		}
	}
	return n
}

// runStep submits one step and returns its terminal description.
func (f *emrFixture) runStep(src, dst string) map[string]any {
	f.t.Helper()
	id := str(f.mustCall("RunJobFlow", emrRunInput(true))["JobFlowId"])
	f.now = f.now.Add(10 * time.Second)
	ids := f.mustCall("AddJobFlowSteps", map[string]any{"JobFlowId": id, "Steps": []any{emrCopyStep(src, dst)}})["StepIds"].([]any)
	f.now = f.now.Add(10 * time.Second)
	return f.mustCall("DescribeStep", map[string]any{"ClusterId": id, "StepId": ids[0]})["Step"].(map[string]any)["Status"].(map[string]any)
}

func str(v any) string { s, _ := v.(string); return s }

func TestEMRCopiesBytesContentTypesAndNestedKeysWithTheInstanceProfileRole(t *testing.T) {
	f := newEMRFixture(t)
	f.setup(emrFullAccess)
	binary := string([]byte{0, 255, 10, 13})
	for key, body := range map[string]string{"in/a.bin": binary, "in/empty.txt": "", "in/deep/er/ü 日本.json": `{"k":1}`, "in/pct%_x": "wild", "in/dir/": "", "inx/other": "not copied"} {
		ct := "application/octet-stream"
		if strings.HasSuffix(key, ".json") {
			ct = "application/json"
		}
		if _, err := f.s3.Put("versions-test", key, ct, []byte(body), "", ""); err != nil {
			t.Fatal(err)
		}
	}
	status := f.runStep("versions-test/in/", "versions-test/out/")
	if status["State"] != "COMPLETED" {
		t.Fatalf("%v", status)
	}
	want := map[string]string{"out/a.bin": binary + "|application/octet-stream", "out/empty.txt": "|application/octet-stream",
		"out/deep/er/ü 日本.json": `{"k":1}|application/json`, "out/pct%_x": "wild|application/octet-stream"}
	got := f.objects("out/")
	if len(got) != len(want) {
		t.Fatalf("copied %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q want %q", k, got[k], v)
		}
	}
	// Source objects and the sibling prefix are untouched; the directory marker is not a file.
	if _, ok := got["out/dir/"]; ok || f.objects("inx/")["inx/other"] == "" {
		t.Fatal("marker copied or sibling lost")
	}
}

func TestEMRCopyOverwritesWithANewVersion(t *testing.T) {
	f := newEMRFixture(t)
	f.setup(emrFullAccess)
	if _, err := f.s3.Put("versions-test", "in/a", "text/plain", []byte("new"), "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s3.Put("versions-test", "out/a", "text/plain", []byte("old"), "", ""); err != nil {
		t.Fatal(err)
	}
	s3Enable(t, f.s3, "Enabled")
	if status := f.runStep("versions-test/in/", "versions-test/out/"); status["State"] != "COMPLETED" {
		t.Fatalf("%v", status)
	}
	if f.objects("out/")["out/a"] != "new|text/plain" || f.versionsOf("out/a") != 2 {
		t.Fatalf("%v versions %d", f.objects("out/"), f.versionsOf("out/a"))
	}
}

func TestEMRCopyRefusalsFailTheStepAndWriteNothing(t *testing.T) {
	cases := map[string]struct {
		policy, src, dst, reason string
		prepare                  func(*emrFixture)
	}{
		"no list permission":               {policy: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:GetObject","s3:PutObject"],"Resource":"*"}]}`, src: "versions-test/in/", dst: "versions-test/out/", reason: "AccessDenied"},
		"no read":                          {policy: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket","s3:PutObject"],"Resource":"*"}]}`, src: "versions-test/in/", dst: "versions-test/out/", reason: "AccessDenied"},
		"no write":                         {policy: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket","s3:GetObject"],"Resource":"*"}]}`, src: "versions-test/in/", dst: "versions-test/out/", reason: "AccessDenied"},
		"explicit deny on the second file": {policy: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"},{"Effect":"Deny","Action":"s3:PutObject","Resource":"arn:aws:s3:::versions-test/out/b"}]}`, src: "versions-test/in/", dst: "versions-test/out/", reason: "AccessDenied"},
		"missing source bucket":            {policy: emrFullAccess, src: "nosuchbucket/in/", dst: "versions-test/out/", reason: "NoSuchBucket"},
		"empty source prefix":              {policy: emrFullAccess, src: "versions-test/none/", dst: "versions-test/out/", reason: "NoInput"},
		"too many files": {policy: emrFullAccess, src: "versions-test/many/", dst: "versions-test/out/", reason: "LimitExceeded", prepare: func(f *emrFixture) {
			for i := 0; i < 17; i++ {
				_, _ = f.s3.Put("versions-test", "many/"+strings.Repeat("x", i+1), "text/plain", []byte("x"), "", "")
			}
		}},
		"destination key too long": {policy: emrFullAccess, src: "versions-test/long/", dst: "versions-test/" + strings.Repeat("d", 1000) + "/", reason: "KeyTooLong", prepare: func(f *emrFixture) {
			_, _ = f.s3.Put("versions-test", "long/"+strings.Repeat("k", 100), "text/plain", []byte("x"), "", "")
		}},
		"too many bytes": {policy: emrFullAccess, src: "versions-test/big/", dst: "versions-test/out/", reason: "LimitExceeded", prepare: func(f *emrFixture) {
			_, _ = f.s3.Put("versions-test", "big/a", "text/plain", make([]byte, 5<<20), "", "")
			_, _ = f.s3.Put("versions-test", "big/b", "text/plain", make([]byte, 4<<20), "", "")
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newEMRFixture(t)
			f.setup(tc.policy)
			for _, k := range []string{"in/a", "in/b"} {
				_, _ = f.s3.Put("versions-test", k, "text/plain", []byte(k), "", "")
			}
			if tc.prepare != nil {
				tc.prepare(f)
			}
			status := f.runStep(tc.src, tc.dst)
			details, _ := status["FailureDetails"].(map[string]any)
			if status["State"] != "FAILED" || details["Reason"] != tc.reason {
				t.Fatalf("%v", status)
			}
			if got := f.objects("out/"); len(got) != 0 {
				t.Fatalf("a failed step left output: %v", got)
			}
		})
	}
}

func TestEMRRunJobFlowChecksRolesAndProfileMembership(t *testing.T) {
	f := newEMRFixture(t)
	f.role("emr-service", emrSvcTrust, "")
	f.role("wrong-trust", emrEC2Trust, "")
	ec2 := f.role("emr-ec2", emrEC2Trust, emrFullAccess)
	bad := func(mutate func(map[string]any)) {
		t.Helper()
		in := emrRunInput(true)
		mutate(in)
		if code, body := f.call("RunJobFlow", in); code != 400 || body["__type"] != "ValidationException" {
			t.Fatalf("%d %v", code, body)
		}
	}
	bad(func(in map[string]any) {}) // the profile does not exist yet
	p := f.profile("emr-ec2", ec2)
	bad(func(in map[string]any) { in["ServiceRole"] = "wrong-trust" })                      // the service role must trust EMR
	bad(func(in map[string]any) { in["ServiceRole"] = "missing" })                          // unknown role
	bad(func(in map[string]any) { in["ServiceRole"] = "EMR-SERVICE" })                      // case must match
	bad(func(in map[string]any) { in["JobFlowRole"] = "EMR-EC2" })                          // case must match
	bad(func(in map[string]any) { in["ServiceRole"] = "arn:aws:iam::000000000000:role/x" }) // unknown ARN
	f.role("emr-svc2", emrEC2Trust, "")
	other := f.role("other-name", emrEC2Trust, "")
	f.profile("holder", other)
	bad(func(in map[string]any) { in["JobFlowRole"] = "holder" }) // role and profile names differ
	f.mustCall("RunJobFlow", emrRunInput(true))
	in := emrRunInput(true)
	in["ServiceRole"] = "arn:aws:iam::000000000000:role/emr-service"
	f.mustCall("RunJobFlow", in)
	// The profile loses its role: new clusters are refused.
	if err := f.iam.ChangeInstanceProfileRole(t.Context(), "emr-ec2", p.InstanceProfileID, ec2.RoleName, ec2.RoleID, false); err != nil {
		t.Fatal(err)
	}
	bad(func(in map[string]any) {})
}

func TestEMRStepFailsWhenTheProfileOrRoleIsReplacedAfterSubmission(t *testing.T) {
	for name, replace := range map[string]func(f *emrFixture, role IAMRole, p IAMInstanceProfile){
		"profile recreated": func(f *emrFixture, role IAMRole, p IAMInstanceProfile) {
			if err := f.iam.ChangeInstanceProfileRole(t.Context(), "emr-ec2", p.InstanceProfileID, role.RoleName, role.RoleID, false); err != nil {
				t.Fatal(err)
			}
			if err := f.iam.DeleteInstanceProfile(t.Context(), "emr-ec2", p.InstanceProfileID); err != nil {
				t.Fatal(err)
			}
			f.profile("emr-ec2", role)
		},
		"role detached": func(f *emrFixture, role IAMRole, p IAMInstanceProfile) {
			if err := f.iam.ChangeInstanceProfileRole(t.Context(), "emr-ec2", p.InstanceProfileID, role.RoleName, role.RoleID, false); err != nil {
				t.Fatal(err)
			}
		},
		"trust removed": func(f *emrFixture, role IAMRole, p IAMInstanceProfile) {
			if err := f.iam.UpdateTrust(t.Context(), "emr-ec2", emrSvcTrust, role.RoleID); err != nil {
				t.Fatal(err)
			}
		},
		"permission revoked": func(f *emrFixture, role IAMRole, p IAMInstanceProfile) {
			if err := f.iam.DeletePolicy(t.Context(), "emr-ec2", "p", role.RoleID); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEMRFixture(t)
			role, p := f.setup(emrFullAccess)
			_, _ = f.s3.Put("versions-test", "in/a", "text/plain", []byte("a"), "", "")
			id := str(f.mustCall("RunJobFlow", emrRunInput(true, emrCopyStep("versions-test/in/", "versions-test/out/")))["JobFlowId"])
			replace(f, role, p)
			f.now = f.now.Add(10 * time.Second)
			steps := f.mustCall("ListSteps", map[string]any{"ClusterId": id})["Steps"].([]any)
			if state := steps[0].(map[string]any)["Status"].(map[string]any)["State"]; state != "FAILED" {
				t.Fatalf("%v", steps)
			}
			if len(f.objects("out/")) != 0 {
				t.Fatal("output written")
			}
		})
	}
}

func TestEMRRunJobFlowAuthorizationAndRestartKeepCopiedBytes(t *testing.T) {
	f := newEMRFixture(t)
	f.setup(emrFullAccess)
	_, _ = f.s3.Put("versions-test", "in/a", "text/plain", []byte("a"), "", "")
	f.deny["iam:PassRole arn:aws:iam::000000000000:role/emr-ec2"] = true
	if code, _ := f.call("RunJobFlow", emrRunInput(true)); code != 403 {
		t.Fatalf("%d", code)
	}
	delete(f.deny, "iam:PassRole arn:aws:iam::000000000000:role/emr-ec2")
	status := f.runStep("versions-test/in/", "versions-test/out/")
	if status["State"] != "COMPLETED" {
		t.Fatalf("%v", status)
	}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "emr" {
			services = append(services, svc)
		}
	}
	engine, err := catalog.New(f.state.Database(), catalog.Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "operator",
		Now: func() time.Time { return f.now }, EMR: LocalEMR(), Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, services)
	if err != nil {
		t.Fatal(err)
	}
	f.engine = engine
	clusters := f.mustCall("ListClusters", map[string]any{})["Clusters"].([]any)
	if len(clusters) != 1 || f.objects("out/")["out/a"] != "a|text/plain" || f.versionsOf("out/a") != 1 {
		t.Fatalf("%v %v", clusters, f.objects("out/"))
	}
}

func TestEMRStepFailsWhenABucketIsInAnotherRegion(t *testing.T) {
	f := newEMRFixture(t)
	f.setup(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}`)
	_, _ = f.s3.Put("versions-test", "in/a", "text/plain", []byte("a"), "", "")
	if err := f.s3.Create("elsewhere", "us-west-2"); err != nil {
		t.Fatal(err)
	}
	for _, dst := range []string{"elsewhere/out/", "versions-test/out/"} {
		src := "versions-test/in/"
		if dst == "versions-test/out/" {
			src = "elsewhere/in/"
			_, _ = f.s3.Put("elsewhere", "in/a", "text/plain", []byte("a"), "", "")
		}
		status := f.runStep(src, dst)
		details, _ := status["FailureDetails"].(map[string]any)
		if status["State"] != "FAILED" || details["Reason"] != "NoSuchBucket" {
			t.Fatalf("%s -> %s: %v", src, dst, status)
		}
	}
	if len(f.objects("out/")) != 0 {
		t.Fatal("a cross-Region step wrote output")
	}
}
