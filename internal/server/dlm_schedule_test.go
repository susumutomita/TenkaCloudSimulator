package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDLMScheduleReadIsAuthorizedAndBounded(t *testing.T) {
	h, closeState, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeState(); err != nil {
			t.Error(err)
		}
	})
	token := strings.Repeat("a", 64)
	access, err := NewAccess(h, token, false)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(access)
	t.Cleanup(s.Close)
	owner := map[string]string{"X-Simulator-Token": token}
	signed := map[string]string{"X-Simulator-Token": token, "Content-Type": "application/json",
		"Authorization": "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/dlm/aws4_request, SignedHeaders=host, Signature=0"}
	body := `{"ExecutionRoleArn":"arn:aws:iam::000000000000:role/dlm","Description":"daily","State":"ENABLED","PolicyDetails":{"PolicyType":"EBS_SNAPSHOT_MANAGEMENT","ResourceTypes":["VOLUME"],"TargetTags":[{"Key":"backup","Value":"daily"}],"Schedules":[{"Name":"daily","CreateRule":{"Interval":24,"IntervalUnit":"HOURS","Times":["03:00"]}}]}}`
	var created struct{ PolicyId string }
	if err := json.Unmarshal(status(t, s, "POST", "/policies", body, 200, signed), &created); err != nil || created.PolicyId == "" {
		t.Fatalf("create: %v", err)
	}
	path := dlmSchedulePath + "?region=us-east-1&policy=" + created.PolicyId
	var view struct {
		Executes  bool
		Schedules []struct{ Occurrences []string }
	}
	response, data := call(t, s, "GET", path+"&count=3", "", owner)
	if response.StatusCode != 200 || response.Header.Get("Cache-Control") != "no-store" || json.Unmarshal(data, &view) != nil ||
		view.Executes || len(view.Schedules) != 1 || len(view.Schedules[0].Occurrences) != 3 {
		t.Fatalf("%d %s", response.StatusCode, data)
	}
	status(t, s, "GET", path, "", 401, nil)
	status(t, s, "GET", dlmSchedulePath+"?region=ap-northeast-1&policy="+created.PolicyId, "", 404, owner)
	for _, query := range []string{"", "?region=us-east-1", "?policy=" + created.PolicyId, path[len(dlmSchedulePath):] + "&count=x", path[len(dlmSchedulePath):] + "&count=0", path[len(dlmSchedulePath):] + "&count=2&count=3", path[len(dlmSchedulePath):] + "&other=1"} {
		status(t, s, "GET", dlmSchedulePath+query, "", 400, owner)
	}
	response, _ = call(t, s, "POST", path, "", owner)
	if response.StatusCode != http.StatusMethodNotAllowed || response.Header.Get("Allow") != "GET" {
		t.Fatalf("method: %v", response)
	}
	status(t, s, "PUT", "/_simulator/v1/iam/principals/reader/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"dlm:ListTagsForResource","Resource":"*"}]}`, 200, owner)
	raw := status(t, s, "POST", "/_simulator/v1/access", `{"Principal":"reader"}`, 200, owner)
	var session struct{ AccessToken string }
	if json.Unmarshal(raw, &session) != nil || session.AccessToken == "" {
		t.Fatal("missing reader token")
	}
	status(t, s, "GET", path, "", 403, map[string]string{"X-Simulator-Token": session.AccessToken})
	status(t, s, "PUT", "/_simulator/v1/iam/principals/reader/policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"dlm:GetLifecyclePolicy","Resource":"arn:aws:dlm:us-east-1:000000000000:policy/`+created.PolicyId+`"}]}`, 200, owner)
	status(t, s, "GET", path, "", 200, map[string]string{"X-Simulator-Token": session.AccessToken})
}

func TestDLMScheduleReadRequiresAnAuthenticatedActor(t *testing.T) {
	h, closeState, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = closeState() })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, dlmSchedulePath+"?region=us-east-1&policy=policy-0123456789abcdef0", nil))
	if w.Code != 403 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}
