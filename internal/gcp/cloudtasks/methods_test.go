package cloudtasks

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest/resttest"
)

func TestEveryMethod(t *testing.T) {
	c := newClient(t)
	c.call(200, "POST", "us-central1/queues", `{"name":"@jobs"}`)
	c.call(200, "POST", jobs+"/tasks", `{"task":{"name":"@jobs/tasks/one","appEngineHttpRequest":{}}}`)
	resttest.EveryMethod(t, c.e.api, map[string]string{
		"locations": "us-central1", "queues": "jobs", "tasks": "one",
	}, func(method, target, body string) (int, string) {
		r := httptest.NewRequest(method, Prefix+"projects/demo/"+target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		c.db.Serve(c.e, w, r)
		return w.Code, w.Body.String()
	})
}
