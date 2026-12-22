package aws

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const archiveRole = "arn:aws:iam::000000000000:role/service/archive-build"

func queryEmulator(t *testing.T, answer func(form url.Values) (int, string)) *localEmulator {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		status, body := answer(r.PostForm)
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return &localEmulator{host: server.Listener.Addr().String(), key: "EMULATORONLY", secret: "synthetic", transport: server.Client().Transport.(*http.Transport)}
}

func TestARoleSessionIsKnownToTheSimulator(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	grant := func(key, secret, token string) string {
		return "<AssumeRoleResponse><AssumeRoleResult><Credentials><AccessKeyId>" + key + "</AccessKeyId><SecretAccessKey>" + secret + "</SecretAccessKey><SessionToken>" + token +
			"</SessionToken><Expiration>" + expires.Format(time.RFC3339) + "</Expiration></Credentials></AssumeRoleResult></AssumeRoleResponse>"
	}
	var asked url.Values
	status, body := 200, grant("ASIAARCHIVE", "synthetic-key", "synthetic-token")
	emulator := queryEmulator(t, func(form url.Values) (int, string) { asked = form; return status, body })
	routes := &ServiceRoutes{emulator: emulator, roles: &emulatorRoleGrants{keep: true}}
	session, err := routes.assume(t.Context(), "us-east-1", archiveRole, "AWSCodeBuild-1", time.Hour)
	if err != nil || session.signer != (signer{"ASIAARCHIVE", "synthetic-key", "synthetic-token"}) || !session.expires.Equal(expires) {
		t.Fatalf("%+v, %v", session, err)
	}
	if asked.Get("RoleArn") != archiveRole || asked.Get("RoleSessionName") != "AWSCodeBuild-1" || asked.Get("DurationSeconds") != "3600" {
		t.Errorf("asked %v", asked)
	}
	if known, live := routes.roles.find("ASIAARCHIVE", "synthetic-token", time.Now()); !live || known.signer != session.signer {
		t.Error("the simulator does not know the session")
	}
	for name, answer := range map[string]struct {
		status int
		body   string
	}{
		"refused": {403, grant("ASIAOTHER01", "synthetic-key", "synthetic-token")}, "without a secret": {200, grant("ASIAOTHER02", "", "synthetic-token")}, "without a token": {200, grant("ASIAOTHER03", "synthetic-key", "")}, "unreadable": {200, "<"},
		"without a key": {200, grant("", "synthetic-key", "synthetic-token")}, "repeated": {200, body},
	} {
		status, body = answer.status, answer.body
		if session, err := routes.assume(t.Context(), "us-east-1", archiveRole, "AWSCodeBuild-2", time.Hour); err == nil || session.key != "" || strings.Contains(err.Error(), "synthetic-") {
			t.Errorf("%s: %+v, %v", name, session, err)
		}
	}
	// Without a memory of grants, the answer alone must be complete.
	status, body = 200, grant("ASIAOTHER04", "synthetic-key", "")
	if _, err := (&ServiceRoutes{emulator: emulator}).assume(t.Context(), "us-east-1", archiveRole, "AWSCodeBuild-3", time.Hour); err == nil {
		t.Error("a session without a token")
	}
	var none *ServiceRoutes
	if _, err := none.assume(t.Context(), "us-east-1", archiveRole, "x", time.Hour); err == nil {
		t.Error("a session without an emulator")
	}
	if _, err := routes.assume(t.Context(), "us-east-1", "archive-build", "x", time.Hour); err == nil {
		t.Error("a session of a role without its ARN")
	}
}
