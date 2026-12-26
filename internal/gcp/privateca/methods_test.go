package privateca

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest/resttest"
)

func TestEveryMethod(t *testing.T) {
	s := start(t, "", begin)
	s.authority("root", selfSigned, object{"tier": "ENTERPRISE"}, object{})
	s.call(200, "POST", "caPools/root/certificateAuthorities/root:enable", nil)
	_, public := newKey(t)
	s.issue("root", "leaf", object{"lifetime": "3600s", "config": object{"publicKey": public,
		"subjectConfig": object{"subjectAltName": object{"dnsNames": []string{"a.example.com"}}}}})
	s.call(200, "POST", "certificateTemplates?certificateTemplateId=web", object{})
	resttest.EveryMethod(t, s.engine.api, map[string]string{
		"locations": "us-east1", "caPools": "root", "certificateAuthorities": "root", "certificates": "leaf", "certificateTemplates": "web",
	}, func(method, target, body string) (int, string) {
		r := httptest.NewRequest(method, Prefix+"projects/p/"+target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.serve(s.engine, w, r)
		return w.Code, w.Body.String()
	})
}
