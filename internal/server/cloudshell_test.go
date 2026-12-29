package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/workload/guestsession"
)

// cloudShellMachines launches a machine whose shell is the one of flowBackend.
type cloudShellMachines struct{ backend *flowBackend }

func (m cloudShellMachines) LaunchShell(context.Context, string, aws.MetadataRole) (aws.CloudShellMachine, error) {
	return m, nil
}
func (m cloudShellMachines) Open(ctx context.Context, rows, cols uint16) (*guestsession.Driver, error) {
	driver, err := m.backend.OpenSessionChannel(ctx, aws.SSMSessionTarget{})
	if err != nil {
		return nil, err
	}
	return driver, driver.Open(ctx, guestsession.ID{1}, rows, cols)
}
func (cloudShellMachines) Ended() <-chan struct{}     { return nil }
func (cloudShellMachines) Stop(context.Context) error { return nil }

// A host learns from the capabilities whether it can open CloudShell, and the page of a
// participant whether it may show it.
func TestCloudShellIsAdvertisedWithAVirtualMachineOnly(t *testing.T) {
	for _, available := range []bool{false, true} {
		for _, scope := range []any{nil, consoleScope{ParameterName: "/clue", Region: "us-east-1"}} {
			w, r := httptest.NewRecorder(), httptest.NewRequest("GET", "/_simulator/v1/capabilities", nil)
			w.Header().Set("X-Simulator-Authentication", "required")
			got := addConsoleHandoffCapabilities(w, r.WithContext(context.WithValue(r.Context(), consoleScopeKey{}, scope)), false, available, map[string]any{"services": map[string]any{}})
			handoff := got["consoleHandoff"].(map[string]any)["services"].([]string)
			_, page := got["services"].(map[string]any)["cloudshell"]
			if slices.Contains(handoff, "cloudshell") != available || page != (available && scope != nil) {
				t.Fatal("CloudShell", available, scope, handoff, page)
			}
		}
	}
}

func TestCloudShellInTheConsoleOfAParticipant(t *testing.T) {
	f := newInstanceConsole(t, &flowBackend{})
	f.policy.Statement[0].Action = core.StringList{"cloudshell:*", "ssm:*", "ssmmessages:*", "ec2:DescribeInstances"}
	origin := map[string]string{"Origin": "http://127.0.0.1:4566"}
	signIn := func(body, destination string) {
		t.Helper()
		var out struct{ Code string }
		_ = json.Unmarshal(f.issue(body).Body.Bytes(), &out)
		login := handoffRedeem(f.a, out.Code)
		if login.Code != 303 || login.Header().Get("Location") != destination {
			t.Fatal("sign-in", login.Code, login.Header())
		}
		f.cookie = login.Result().Cookies()[0]
	}
	for _, body := range []string{`{"CloudShell":true}`, `{"CloudShell":false,"Region":"us-east-1"}`, `{"CloudShell":true,"InstanceId":"` + instanceID + `","Region":"us-east-1"}`} {
		if w := f.issue(body); w.Code != 400 {
			t.Fatal("handoff", body, w.Code)
		}
	}
	signIn(`{"CloudShell":true,"Region":"us-east-1"}`, "/_simulator/console/#/cloudshell?region=us-east-1")
	if w := f.do("POST", cloudShellPath, origin, ""); w.Code != http.StatusNotImplemented {
		t.Fatal("CloudShell without virtual machines", w.Code)
	}
	lifetime, end := context.WithCancel(context.Background())
	t.Cleanup(end)
	handler, next := &cloudShellHandler{shell: aws.NewCloudShell(lifetime, cloudShellMachines{&flowBackend{}})}, f.a.next
	f.a.next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, cloudShellPath) {
			handler.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
	status := func(method string) (status aws.CloudShellStatus) {
		t.Helper()
		w := f.do(method, cloudShellPath, origin, "")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &status) != nil {
			t.Fatal(method, w.Code, w.Body.String())
		}
		return status
	}
	wait := func(method, want string) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); status(method).Status != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("no", want)
			}
		}
	}
	wait("POST", aws.CloudShellRunning)
	attach := func(shown string) *wsConn {
		t.Helper()
		ws, line := (&terminalFlow{t: t, server: f.server, cookie: f.cookie}).dialPath(cloudShellChannelPath, nil)
		if err := ws.sendJSON(map[string]any{"type": "open", "rows": 24, "cols": 80}); err != nil || !strings.Contains(line, "101") {
			t.Fatal("upgrade", line, err)
		}
		// What the terminal showed before is ahead of `ready`.
		for before := ""; ; {
			m, err := ws.next()
			if err == nil && m["type"] == "ready" && strings.HasPrefix(before, shown) && (before == "") == (shown == "") {
				return ws
			}
			data, _ := base64.StdEncoding.DecodeString(m["data"])
			if before += string(data); err != nil || m["type"] != "output" {
				t.Fatalf("%v %v after %q", m, err, before)
			}
		}
	}
	ws := attach("")
	_ = ws.sendJSON(map[string]string{"type": "input", "data": base64.StdEncoding.EncodeToString([]byte("id\n"))})
	ws.expectOutput(t, "echo:id\n")
	long := strings.Repeat("0123456789", 800) + "\n" // The next page gets it in more than one message.
	for range 2 {
		_ = ws.sendJSON(map[string]string{"type": "input", "data": base64.StdEncoding.EncodeToString([]byte(long))})
		ws.expectOutput(t, "echo:"+long)
	}

	// The cookie opens CloudShell only, and only from its own page.
	if w := f.describe(nil, "Action=DescribeInstances&Version=2016-11-15"); w.Code != 403 {
		t.Fatal("a CloudShell sign-in called Amazon EC2", w.Code)
	}
	for name, headers := range map[string]map[string]string{"no origin": nil, "another site": {"Origin": "http://example.com"}} {
		if w := f.do("DELETE", cloudShellPath, headers, ""); w.Code != 403 {
			t.Fatal(name, w.Code)
		}
	}
	operator, _ := http.NewRequest("POST", "http://127.0.0.1:4566"+cloudShellPath, bytes.NewReader(nil))
	operator.Header.Set("X-Simulator-Token", strings.Repeat("a", 32))
	if w := handoffRequest(f.a, operator); w.Code != 403 {
		t.Fatal("the operator has no role for it", w.Code)
	}

	// The other sign-ins of the same participant have it too, and their end ends the
	// terminal.
	signIn(`{"InstanceId":"`+instanceID+`","Region":"us-east-1"}`, "/_simulator/console/#/home?region=us-east-1")
	other := attach("echo:id\n")
	if w := f.do("POST", "/_simulator/logout", origin, ""); w.Code != 204 {
		t.Fatal("sign-out", w.Code)
	}
	for {
		m, err := other.next()
		if err == nil && m["type"] == "output" {
			continue
		}
		var late interface{ Timeout() bool }
		if err == nil || errors.As(err, &late) && late.Timeout() {
			t.Fatal("terminal open after the sign-out", m, err)
		}
		break
	}
	signIn(`{"CloudShell":true,"Region":"us-east-1"}`, "/_simulator/console/#/cloudshell?region=us-east-1")
	status("DELETE")
	wait("GET", aws.CloudShellSuspended)
	f.policy.Statement[0].Action = core.StringList{"ssm:*"}
	if w := f.do("POST", cloudShellPath, origin, ""); w.Code != 403 || !strings.Contains(w.Body.String(), "cloudshell:CreateEnvironment") {
		t.Fatal("CloudShell without the permission", w.Code, w.Body.String())
	}
}
