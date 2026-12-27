package secretmanager

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest/resttest"
)

func TestEveryMethod(t *testing.T) {
	s := start(t, "", begin)
	s.call(200, "POST", "secrets?secretId=s", automatic)
	s.add("secrets/s", "one")
	s.add("secrets/s", "two")
	s.call(200, "POST", "locations/global/parameters?parameterId=q", object{})
	s.call(200, "POST", "locations/global/parameters/q/versions?parameterVersionId=1", object{"payload": object{"data": []byte("x")}})
	for prefix, api := range map[string]rest.API{Prefix: s.engine.secrets, ParameterPrefix: s.engine.parameters} {
		resttest.EveryMethod(t, api, map[string]string{
			"locations": "global", "secrets": "s", "parameters": "q", "versions": "1",
		}, func(method, target, body string) (int, string) {
			r := httptest.NewRequest(method, prefix+"projects/p/"+target, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			s.serve(s.engine, w, r)
			return w.Code, w.Body.String()
		})
	}
}
