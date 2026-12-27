package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestRePostMemberLocalProtocol(t *testing.T) {
	const path = rePostMemberPrefix + "us-east-1/spaces/s1/channels/c1/questions"
	const valid = `{"title":"Example","body":"First\nSecond"}`
	for _, tc := range []struct {
		method, url, body string
		want              int
	}{
		{"GET", rePostMemberPrefix + "us-east-1/spaces", "", 200},
		{"GET", path, "", 200},
		{"POST", path, valid, 201},
		{"DELETE", path + "/example", "", 204},
		{"POST", path, `{"title":"A","body":"B","author":"alice"}`, 0},
		{"POST", path, `{"title":"A","title":"B"}`, 0},
		{"POST", path, `{"title":"A","Body":"B"}`, 0},
		{"POST", path, `{"title":"A","body":null}`, 0},
		{"POST", path, valid + valid, 0},
		{"POST", path, strings.Repeat(" ", 65536) + valid, 0},
		{"GET", path + "?user=alice", "", 0},
		{"GET", path, valid, 0},
		{"DELETE", path + "/foo%2Fbar", "", 0},
		{"PUT", path, valid, 0},
	} {
		r := httptest.NewRequest(tc.method, tc.url, strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		input, status := rePostMemberRoute(r)
		if status != 0 && !rePostQuestionBody(r, &input) {
			status = 0
		}
		if status != tc.want {
			t.Errorf("%s %s want %d got %d", tc.method, tc.url, tc.want, status)
		}
	}
	// An unconfigured handler never grants access on the basis of caller headers.
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("X-Simulator-Principal", "alice")
	w := httptest.NewRecorder()
	var disabled *catalog.RePostMembers
	rePostMemberAPI(disabled)(w, r)
	if w.Code != 403 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(w.Code, w.Header())
	}
}
