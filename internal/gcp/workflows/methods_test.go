package workflows

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest/resttest"
)

func TestEveryMethod(t *testing.T) {
	f := newFixture(t)
	f.create("greet", "main:\n  steps:\n    - done:\n        return: hi\n")
	stop := f.work()
	run := f.start("greet", nil)
	f.until(run, "SUCCEEDED")
	stop()
	for prefix, api := range map[string]rest.API{Prefix: f.deploy, ExecutionsPrefix: f.executing} {
		resttest.EveryMethod(t, api, map[string]string{
			"locations": "us-central1", "workflows": "greet", "executions": run[strings.LastIndex(run, "/")+1:], "stepEntries": "1",
		}, func(method, target, body string) (int, string) {
			r := httptest.NewRequest(method, prefix+"projects/demo/"+target, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			f.db.Serve(f.Handler(prefix), w, r)
			return w.Code, w.Body.String()
		})
	}
}
