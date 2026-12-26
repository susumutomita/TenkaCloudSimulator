package appengine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// A request of the project reaches the routed version with its marks, which
// nobody else can send. The default firewall rule does not hold it back.
func TestSendReachesTheApplicationAsTheProject(t *testing.T) {
	runner := &fakeRunner{result: wsgiResult("500 No", nil, "not yet")}
	h := newHarness(t, options{runner: runner})
	send := func(target Target) Outcome {
		t.Helper()
		if err := target.Check("Target"); err != nil {
			t.Fatal(err)
		}
		got, err := h.engine.Send(t.Context(), &target, [][2]string{{"X-AppEngine-TaskName", "one"}})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := send(Target{}); got.HTTP != 404 || got.Code != 5 {
		t.Fatal(got)
	}
	h.createApp("us-central")
	h.deploy("default", "v1", map[string]string{"main.py": app})
	h.deploy("worker", "v1", map[string]string{"main.py": app})
	h.deploy("worker", "v2", map[string]string{"main.py": app})
	h.ok("PATCH", base+"/firewall/ingressRules/2147483647?updateMask=action", map[string]any{"action": "DENY"})
	if got := send(Target{RelativeURI: "/a%20b?x=1#y", Body: []byte("hi"), AppEngineRouting: &Routing{Service: "worker", Version: "v2"}}); got.HTTP != 500 || got.Code != 13 || !strings.HasSuffix(got.Message, "500: not yet") {
		t.Fatal(got)
	}
	var event struct {
		Method, Path, Query, Body, RemoteAddr string
		Headers                               [][2]string
	}
	call := runner.calls[len(runner.calls)-1]
	if err := json.Unmarshal(call.Event, &event); err != nil {
		t.Fatal(err)
	}
	marked := false
	for _, header := range event.Headers {
		marked = marked || header == [2]string{"X-AppEngine-TaskName", "one"}
	}
	if !call.Background || call.Context["service"]+call.Context["version"] != "workerv2" || event.Method != "POST" || event.Path != "/a b" || event.Query != "x=1" || event.Body != "aGk=" || event.RemoteAddr != "0.1.0.2" || !marked {
		t.Fatalf("%+v %+v", call.Context, event)
	}
	h.ok("POST", base+"/firewall/ingressRules", map[string]any{"priority": 5, "action": "DENY", "sourceRange": "0.1.0.2/32"})
	if got := send(Target{}); got.HTTP != 403 {
		t.Fatal(got)
	}
	h.ok("DELETE", base+"/firewall/ingressRules/5", nil)
	h.ok("POST", base+"/firewall/ingressRules", map[string]any{"priority": 6, "action": "ALLOW", "sourceRange": "192.0.2.0/24"})
	stopped, stop := context.WithCancel(t.Context())
	runner.err = context.Canceled
	runner.during = stop
	if got, err := h.engine.Send(stopped, &Target{HTTPMethod: "GET", RelativeURI: "/"}, nil); err == nil {
		t.Fatal("a stopped attempt has an outcome", got)
	}
	// A public request cannot carry the marks. WSGI writes a dash as an underscore,
	// so an underscore in the name of a header is not taken either.
	runner.err, runner.during = nil, nil
	public := httptest.NewRequest("GET", "/appspot/"+project+".uc.r.appspot.com/", nil)
	public = public.WithContext(context.WithValue(public.Context(), subjectKey{}, "somebody"))
	public.Header = http.Header{"X-Appengine-Taskname": {"one"}, "X_AppEngine_QueueName": {"jobs"}, "X-AppEngine_TaskName": {"one"}, "Content_Type": {"x"}, "X-Note": {"n"}}
	h.engine.ServeHTTP(httptest.NewRecorder(), public)
	event.Headers = nil
	if err := json.Unmarshal(runner.calls[len(runner.calls)-1].Event, &event); err != nil || event.RemoteAddr != "192.0.2.1" || len(event.Headers) != 1 || event.Headers[0][0] != "X-Note" {
		t.Fatalf("%+v %v", event, err)
	}
	for _, name := range []string{"X-AppEngine-TaskRetryCount", "X_AppEngine_TaskRetryCount", "x-appengine_a", "Content_Length", "X-Google-A"} {
		if err := (&Target{Headers: rest.Texts{name: "0"}}).Check("Target"); err == nil {
			t.Error(name, "can be set")
		}
	}
}

func TestTargetDefaults(t *testing.T) {
	target := Target{Headers: rest.Texts{"user-agent": "mine"}, Body: []byte("x")}
	for range 2 { // A caller may send back what it read.
		if err := target.Check("Target"); err != nil {
			t.Fatal(err)
		}
		if target.HTTPMethod != "POST" || target.RelativeURI != "/" || len(target.Headers) != 2 || target.Headers["user-agent"] != "mine "+internalAgent || target.Headers["Content-Type"] != "application/octet-stream" {
			t.Fatal(target)
		}
	}
}
