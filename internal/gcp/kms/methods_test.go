package kms

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest/resttest"
)

func TestEveryMethod(t *testing.T) {
	s := start(t, "", begin)
	s.call(200, "POST", "keyRings?keyRingId=r", nil)
	s.key("k", "ENCRYPT_DECRYPT", "", nil)
	s.call(200, "POST", "keyRings/r/cryptoKeys/k/cryptoKeyVersions", nil)
	resttest.EveryMethod(t, s.engine.api, map[string]string{
		"locations": "global", "keyRings": "r", "cryptoKeys": "k", "cryptoKeyVersions": "2",
	}, func(method, target, body string) (int, string) {
		r := httptest.NewRequest(method, Prefix+"projects/p/"+target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.serve(s.engine, w, r)
		return w.Code, w.Body.String()
	})
}
