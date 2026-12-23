package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	pythonruntime "github.com/susumutomita/TenkaCloudSimulator/internal/workload/python"
)

func TestAppRunnerServicesAnswerAndKeepTheirHealthyVersion(t *testing.T) {
	h := newAppRunnerHarness(t)
	var logs []string
	h.engine.cfg.ContainerLog = func(_ context.Context, _ *sql.Tx, to ContainerLog) error {
		group := strings.Split(to.Group, "/") // "", aws, apprunner, name, ID, kind
		if !to.ServiceOwned || len(group) != 6 || len(group[4]) != 32 {
			t.Errorf("log group %v", to)
		}
		kind, instance, _ := strings.Cut(to.Stream, "/")
		logs = append(logs, fmt.Sprint(group[3], " ", group[5], " ", kind, " ", len(instance), " ", to.Messages))
		return nil
	}
	logged := func(want ...string) {
		t.Helper()
		for _, text := range want {
			if !slices.ContainsFunc(logs, func(line string) bool { return strings.Contains(line, text) }) {
				t.Fatalf("no %q in %q", text, logs)
			}
		}
		logs = nil
	}
	var seen struct {
		pythonruntime.Visit
		Argv []string
	}
	// The program answers with its variable. As version "bad" it is not healthy.
	h.server.visit = func(_ context.Context, in pythonruntime.Invocation) (served pythonruntime.Served, err error) {
		if err := json.Unmarshal(in.Event, &seen); err != nil || in.Environment["PORT"] != "3000" || in.Background != (seen.Check != nil) {
			t.Errorf("invocation %v %v", in, err)
		}
		version := in.Environment["VERSION"]
		if seen.Check != nil {
			return pythonruntime.Served{Healthy: version != "bad", Note: "status 500"}, nil
		}
		return pythonruntime.Served{Answer: []byte("HTTP/1.0 201 Created\r\nContent-Type: text/html\r\nX-App-Version: " + version + "\r\n\r\n<b>" + version)}, nil
	}
	source := func(image, version string) map[string]any {
		return map[string]any{"SourceConfiguration": map[string]any{"ImageRepository": map[string]any{"ImageIdentifier": image, "ImageRepositoryType": "ECR_PUBLIC", "ImageConfiguration": map[string]any{
			"Port": "3000", "StartCommand": `python3 -c 'serve("$1")' "a b" c\ d`, "RuntimeEnvironmentVariables": map[string]any{"VERSION": version}}}},
			"HealthCheckConfiguration": map[string]any{"Protocol": "HTTP", "Path": "/ok", "Timeout": 3}}
	}
	authorization := ""
	send := func(service map[string]any, status int, answer string) http.Header {
		t.Helper()
		request := httptest.NewRequest("POST", "/_apprunner/"+str(service["ServiceUrl"])+"/a%20b?q=1", strings.NewReader("hello"))
		request.Header.Set("X-Simulator-Service", "apprunner")
		request.Header.Set("Cookie", "tcsim_0=private-cookie")
		request.Header.Set("X-Simulator-Token", "private-token")
		if authorization != "" {
			request.Header.Set("Authorization", authorization)
		}
		request.Header.Set("X-App-Given", "yes")
		seen.Check = nil
		r := h.do(request)
		if r.status != status || !strings.Contains(r.raw, answer) {
			t.Fatalf("want %d %q, got %d %q", status, answer, r.status, r.raw)
		}
		return r.header
	}
	operation := func(service map[string]any, kind, status, serviceStatus string) {
		t.Helper()
		listed := h.must(h.call("ListOperations", map[string]any{"ServiceArn": service["ServiceArn"]}))["OperationSummaryList"].([]any)[0].(map[string]any)
		if listed["Type"] != kind || listed["Status"] != status || h.status(str(service["ServiceArn"])) != serviceStatus {
			t.Fatalf("want %s %s %s, got %v %s", kind, status, serviceStatus, listed, h.status(str(service["ServiceArn"])))
		}
	}

	web := h.must(h.create("web-app", source(arImage, "one")))["Service"].(map[string]any)
	arn := str(web["ServiceArn"])
	send(web, 503, "no healthy version")
	stopping, stop := context.WithCancel(t.Context())
	healthy := h.server.visit
	h.server.visit = func(ctx context.Context, _ pythonruntime.Invocation) (pythonruntime.Served, error) {
		stop()
		return pythonruntime.Served{}, ctx.Err()
	}
	if worked, err := h.engine.deployAppRunner(stopping); worked || err != nil {
		t.Fatal("an interrupted deployment was recorded", err)
	}
	h.server.visit = healthy
	h.settle() // The next start makes the interrupted deployment again.
	operation(web, "CREATE_SERVICE", "SUCCEEDED", "RUNNING")
	if !slices.Equal(seen.Argv, []string{"-c", "a b", "c d"}) || seen.Port != 3000 || *seen.Check != (pythonruntime.HealthCheck{Healthy: 1, Unhealthy: 5, Timeout: 3}) || !strings.HasPrefix(string(seen.Request), "GET /ok HTTP/1.1\r\n") {
		t.Fatalf("health check %+v %q", seen, seen.Request)
	}
	logged("web-app service deployment 32 [[AppRunner] The health check passed.", "web-app application instance 32 [printed]")
	if header := send(web, 201, "<b>one"); header.Get("X-App-Version") != "one" || header.Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("answer %v", header)
	}
	if sent := string(seen.Request); !strings.HasPrefix(sent, "POST /a%20b?q=1 HTTP/1.1\r\nHost: "+str(web["ServiceUrl"])) || !strings.HasSuffix(sent, "\r\n\r\nhello") || !strings.Contains(sent, "X-App-Given: yes") || strings.Contains(sent, "private") {
		t.Fatalf("request %q", sent)
	}
	logged("web-app application instance 32 [printed]")
	// Only an Authorization header that is no credential of the simulator is for the program.
	for given, passed := range map[string]bool{"Bearer own-key": true, "Bearer private-token": false, "Bearer private-cookie": false,
		"AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/apprunner/aws4_request, SignedHeaders=host, Signature=0": false} {
		authorization = given
		send(web, 201, "<b>one")
		if sent := string(seen.Request); strings.Contains(sent, "Authorization: "+given+"\r\n") != passed || strings.Contains(sent, "Authorization:") != passed || strings.Contains(sent, "private") {
			t.Fatalf("request with %s: %q", given, sent)
		}
	}
	authorization = ""

	// The live version answers during and after a failed update.
	update := source(arImage, "bad")
	update["ServiceArn"] = arn
	h.must(h.call("UpdateService", update))
	send(web, 201, "<b>one")
	h.settle()
	operation(web, "UPDATE_SERVICE", "FAILED", "RUNNING")
	logged("The deployment failed and the last healthy version stays. status 500")
	send(web, 201, "<b>one")
	if described := h.call("DescribeService", map[string]any{"ServiceArn": arn}).raw; !strings.Contains(described, `"VERSION":"one"`) || strings.Contains(described, `"_`) {
		t.Fatalf("service %s", described)
	}
	h.must(h.call("PauseService", map[string]any{"ServiceArn": arn}))
	send(web, 503, "paused")
	h.settle()
	h.server.visit = func(context.Context, pythonruntime.Invocation) (pythonruntime.Served, error) {
		return pythonruntime.Served{}, errors.New("no sandbox")
	}
	h.must(h.call("ResumeService", map[string]any{"ServiceArn": arn}))
	h.settle()
	operation(web, "RESUME_SERVICE", "FAILED", "PAUSED")

	// A service that cannot run is not RUNNING. Only a permitted caller rebuilds it.
	other := h.must(h.create("other-app", source("public.ecr.aws/example/web:1", "one")))["Service"].(map[string]any)
	h.settle()
	operation(other, "CREATE_SERVICE", "FAILED", "CREATE_FAILED")
	logged("other-app service deployment 32 [[AppRunner] The deployment failed. The simulator has no container runtime")
	send(other, 503, "no healthy version")
	// The live instance of a service does not count towards the limit of its description.
	stored, err := findARN(h.db, "apprunner", arn)
	if err != nil {
		t.Fatal(err)
	}
	instance := stored.Document["_instance"]
	delete(stored.Document, "_instance")
	raw, _ := json.Marshal(stored.Document)
	stored.Document["Padding"] = strings.Repeat("x", appRunnerRunBytes-len(raw)-len(`,"Padding":""`))
	for _, live := range []any{nil, instance} {
		stored.Document["_instance"] = live
		if _, refusal := appRunnerProgram(stored.Document); refusal != "" {
			t.Fatal(live, refusal)
		}
	}
	rebuild := map[string]any{"ServiceArn": other["ServiceArn"]}
	h.policy.deny["apprunner:UpdateService"] = true
	expect(t, h.call("UpdateService", rebuild), 403, "AccessDeniedException")
	operation(other, "CREATE_SERVICE", "FAILED", "CREATE_FAILED")
	delete(h.policy.deny, "apprunner:UpdateService")
	h.must(h.call("UpdateService", rebuild))
	operation(other, "UPDATE_SERVICE", "IN_PROGRESS", "OPERATION_IN_PROGRESS")
}
