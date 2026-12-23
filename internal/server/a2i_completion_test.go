package server

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

// The synthetic reviewer is the team operator's control: an operator acting
// as a participant, a participant token and the console cannot reach it or
// any other operator control, and it accepts only one strict JSON request.
func TestA2ICompletionIsOperatorOnly(t *testing.T) {
	operator, closeOwner := openSESDomainClient(t, filepath.Join(t.TempDir(), "a2i.db"), "a")
	defer closeOwner()
	operator.call("", "PUT", "/_simulator/v1/iam/principals/reviewer/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sagemaker:*","Resource":"*"}]}`, 200)
	var issued struct{ AccessToken string }
	if err := json.Unmarshal(operator.call("", "POST", "/_simulator/v1/access", `{"Principal":"reviewer"}`, 200), &issued); err != nil || issued.AccessToken == "" {
		t.Fatal("participant token", err)
	}
	body := `{"region":"us-east-1","humanLoopName":"missing","answers":[{"answerContent":{"ok":true}}]}`
	participant := operator
	participant.token = issued.AccessToken
	acting := operator
	acting.principal = "reviewer"
	for path := range operatorControls(nil) {
		participant.call("", "POST", path, body, 403)
		acting.call("", "POST", path, body, 403)
	}
	operator.call("", "GET", a2iCompletionPath, "", 405)
	operator.call("", "POST", a2iCompletionPath+"?region=us-east-1", body, 400)
	operator.call("", "POST", a2iCompletionPath, body+`]`, 400)
	operator.call("", "POST", a2iCompletionPath, strings.Replace(body, `"answers"`, `"extra":1,"answers"`, 1), 400)
	operator.call("", "POST", a2iCompletionPath, `{"region":"us-east-1","humanLoopName":"`+strings.Repeat("x", 5<<20)+`"}`, 400)
	operator.call("", "POST", a2iCompletionPath, strings.Replace(body, "us-east-1", "mars-1", 1), 400)
	operator.call("", "POST", a2iCompletionPath, body, 404)
	// The AWS API itself still answers for a missing loop.
	operator.call("sagemaker", "GET", "/human-loops/missing", "", 404)
}

// The whole workflow through the server: IAM role, S3 bucket, SageMaker flow
// definition, StartHumanLoop, the operator's synthetic completion and the
// output object read back from S3.
func TestA2ICompletionWritesOutputThroughTheServer(t *testing.T) {
	operator, closeOwner := openSESDomainClient(t, filepath.Join(t.TempDir(), "a2i.db"), "a")
	defer closeOwner()
	form := func(values ...string) string {
		v := url.Values{"Version": {"2010-05-08"}}
		for i := 0; i < len(values); i += 2 {
			v.Set(values[i], values[i+1])
		}
		return v.Encode()
	}
	iam := func(body string) {
		t.Helper()
		r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body))
		r.Header.Set("X-Simulator-Token", operator.token)
		r.Header.Set("X-Simulator-Service", "iam")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		operator.h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("iam %d %s", w.Code, w.Body.String())
		}
	}
	iam(form("Action", "CreateRole", "RoleName", "a2i-flow", "AssumeRolePolicyDocument", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"sagemaker.amazonaws.com"},"Action":"sts:AssumeRole"}]}`))
	iam(form("Action", "PutRolePolicy", "RoleName", "a2i-flow", "PolicyName", "out", "PolicyDocument", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:PutObject","Resource":"arn:aws:s3:::a2i-out/reviews/*"}]}`))
	operator.call("s3", "PUT", "/a2i-out", "", 200)
	sm := func(op, body string) []byte {
		t.Helper()
		r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body))
		r.Header.Set("X-Simulator-Token", operator.token)
		r.Header.Set("X-Simulator-Region", "us-east-1")
		r.Header.Set("X-Amz-Target", "SageMaker."+op)
		r.Header.Set("Content-Type", "application/x-amz-json-1.1")
		w := httptest.NewRecorder()
		operator.h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s %d %s", op, w.Code, w.Body.String())
		}
		return w.Body.Bytes()
	}
	var ui struct{ HumanTaskUiArn string }
	_ = json.Unmarshal(sm("CreateHumanTaskUi", `{"HumanTaskUiName":"ui","UiTemplate":{"Content":"<crowd-form></crowd-form>"}}`), &ui)
	var flow struct{ FlowDefinitionArn string }
	_ = json.Unmarshal(sm("CreateFlowDefinition", `{"FlowDefinitionName":"review","RoleArn":"arn:aws:iam::000000000000:role/a2i-flow","OutputConfig":{"S3OutputPath":"s3://a2i-out/reviews"},`+
		`"HumanLoopConfig":{"WorkteamArn":"arn:aws:sagemaker:us-east-1:000000000000:workteam/private-crowd/team","HumanTaskUiArn":"`+ui.HumanTaskUiArn+`","TaskTitle":"Review","TaskDescription":"Review it.","TaskCount":1}}`), &flow)
	operator.call("sagemaker", "POST", "/human-loops", `{"HumanLoopName":"loop-1","FlowDefinitionArn":"`+flow.FlowDefinitionArn+`","HumanLoopInput":{"InputContent":"{\"q\":1}"}}`, 200)
	raw := operator.call("", "POST", a2iCompletionPath, `{"region":"us-east-1","humanLoopName":"loop-1","answers":[{"workerId":"w1","answerContent":{"ok":true}}]}`, 200)
	var done struct{ HumanLoopStatus, OutputS3Uri string }
	if err := json.Unmarshal(raw, &done); err != nil || done.HumanLoopStatus != "Completed" || !strings.HasPrefix(done.OutputS3Uri, "s3://a2i-out/reviews/review/") {
		t.Fatalf("completion %s", raw)
	}
	object := operator.call("s3", "GET", "/a2i-out/"+strings.TrimPrefix(done.OutputS3Uri, "s3://a2i-out/"), "", 200)
	var output struct {
		HumanAnswers []struct {
			WorkerID      string         `json:"workerId"`
			AnswerContent map[string]any `json:"answerContent"`
		} `json:"humanAnswers"`
		InputContent map[string]any `json:"inputContent"`
	}
	if err := json.Unmarshal(object, &output); err != nil || len(output.HumanAnswers) != 1 || output.HumanAnswers[0].WorkerID != "w1" || output.InputContent["q"] != float64(1) {
		t.Fatalf("output %s", object)
	}
	// A second completion is refused and the store refuses a broken role.
	operator.call("", "POST", a2iCompletionPath, `{"region":"us-east-1","humanLoopName":"loop-1","answers":[{"answerContent":{}}]}`, 409)
	operator.call("sagemaker", "POST", "/human-loops", `{"HumanLoopName":"loop-2","FlowDefinitionArn":"`+flow.FlowDefinitionArn+`","HumanLoopInput":{"InputContent":"{}"}}`, 200)
	iam(form("Action", "DeleteRolePolicy", "RoleName", "a2i-flow", "PolicyName", "out"))
	operator.call("", "POST", a2iCompletionPath, `{"region":"us-east-1","humanLoopName":"loop-2","answers":[{"answerContent":{}}]}`, 409)
}
