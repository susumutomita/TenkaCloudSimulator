package cloudfunctions

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest/resttest"
)

func TestEveryMethod(t *testing.T) {
	f := newFixture(t)
	f.upload("seen.zip", zipped("main.py", "def function(request):\n    return 'hi'\n"))
	operation := f.call(200, "POST", base+"functions?functionId=seen", spec("seen.zip", nil))["name"].(string)
	resttest.EveryMethod(t, f.api, map[string]string{
		"locations": "us-central1", "functions": "seen", "operations": operation[strings.LastIndex(operation, "/")+1:],
	}, func(method, target, body string) (int, string) {
		r := httptest.NewRequest(method, Prefix+"projects/demo-shop/"+target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.db.Serve(f.Handler(Prefix), w, r)
		return w.Code, w.Body.String()
	})
}
