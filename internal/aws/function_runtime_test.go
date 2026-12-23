package aws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// runtimeCall sends one request of a container.
func runtimeCall(r *functionRuntime, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	return runtimeCallUntil(context.Background(), r, method, path, body, headers...)
}

func runtimeCallUntil(ctx context.Context, r *functionRuntime, method, path, body string, headers ...string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, request)
	return w
}

const nextEvent = "/2018-06-01/runtime/invocation/next"

func TestTheRuntimeAPIAnswersOneEventAtATime(t *testing.T) {
	for name, test := range map[string]struct {
		path, body string
		headers    []string
		status     int
		payload    string
		fault      string
	}{
		"an answer":            {"one/response", `{"tide":1}`, nil, 202, `{"tide":1}`, ""},
		"an error":             {"one/error", `{"errorType":"Ebb","errorMessage":"low","stackTrace":["a",["b",2]]}`, nil, 202, "", `Ebb: low [a ["b",2]]`},
		"an error in a header": {"one/error", ``, []string{"Lambda-Runtime-Function-Error-Type", "Runtime.Tide"}, 202, "", "Runtime.Tide:  []"},
		"an unknown error":     {"one/error", `{}`, nil, 202, "", "Runtime.Unknown:  []"},
		"a stream":             {"one/response", `x`, []string{"Lambda-Runtime-Function-Response-Mode", "streaming"}, 202, "", "TenkaCloudSimulator.Unsupported: TenkaCloud Simulator does not support response streaming of a container image []"},
		"a large answer":       {"one/response", strings.Repeat("x", functionPayloadLimit+1), nil, 413, "", "Function.ResponseSizeTooLarge: Response payload size exceeded maximum allowed payload size (6291556 bytes). []"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newFunctionRuntime(hostedFunction{})
				event := &functionEvent{ID: "one", Event: json.RawMessage(`{}`), Deadline: 7}
				go func() {
					if w := runtimeCall(r, "POST", "/2018-06-01/runtime/invocation/one/response", ""); w.Code != 400 {
						t.Errorf("an answer before the event was given: %d", w.Code)
					}
					if w := runtimeCall(r, "GET", nextEvent, ""); w.Header().Get("Lambda-Runtime-Aws-Request-Id") != "one" || w.Header().Get("Lambda-Runtime-Deadline-Ms") != "7" || w.Body.String() != "{}" {
						t.Errorf("%v %s", w.Header(), w.Body)
					}
					for _, path := range []string{"two/response", "one/other", "one"} {
						if w := runtimeCall(r, "POST", "/2018-06-01/runtime/invocation/"+path, "x"); w.Code != 400 || !strings.Contains(w.Body.String(), "InvalidRequestID") {
							t.Errorf("%s: %d %s", path, w.Code, w.Body)
						}
					}
					time.Sleep(time.Second)
					if w := runtimeCall(r, "POST", "/2018-06-01/runtime/invocation/"+test.path, test.body, test.headers...); w.Code != test.status {
						t.Errorf("%d %s", w.Code, w.Body)
					}
					if w := runtimeCall(r, "POST", "/2018-06-01/runtime/invocation/one/response", "again"); w.Code != 400 {
						t.Errorf("a second answer: %d", w.Code)
					}
				}()
				synctest.Wait()
				if !r.invoke(t.Context(), event) {
					t.Fatal("no answer")
				}
				got := ""
				if event.fault != nil {
					got = event.fault.Error() + " [" + strings.Join(event.fault.Trace, " ") + "]"
				}
				if string(event.payload) != test.payload || got != test.fault {
					t.Errorf("%.80s, %q", event.payload, got)
				}
				synctest.Wait()
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				if fault, ok := r.ready(ctx); fault != nil || r.failed() || ok {
					// Nobody asked for the next event.
					t.Errorf("%v, %v", fault, ok)
				}
			})
		})
	}
}

func TestARuntimeIsReadyWithItsExtensions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFunctionRuntime(hostedFunction{name: "tides", version: "3", account: "000000000000"})
		r.handler = "app.handler"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ready := make(chan bool, 1)
		go func() { _, ok := r.ready(ctx); ready <- ok }()
		waits := func(what string) {
			t.Helper()
			synctest.Wait()
			if len(ready) != 0 {
				t.Fatal("ready before " + what)
			}
		}
		r.expect(2)
		waits("the runtime asked")
		answers := make(chan *httptest.ResponseRecorder, 4)
		ask := func(path string, headers ...string) { answers <- runtimeCallUntil(ctx, r, "GET", path, "", headers...) }
		go ask(nextEvent)
		waits("the extensions registered")
		register := func(name, body string) *httptest.ResponseRecorder {
			return runtimeCall(r, "POST", "/2020-01-01/extension/register", body, "Lambda-Extension-Name", name)
		}
		gauge, quiet := register("gauge", `{"events":["INVOKE","SHUTDOWN"]}`), register("quiet", "")
		if gauge.Code != 200 || strings.TrimSpace(gauge.Body.String()) != `{"accountId":"000000000000","functionName":"tides","functionVersion":"3","handler":"app.handler"}` || gauge.Header().Get("Lambda-Extension-Identifier") == "" {
			t.Errorf("%d %s", gauge.Code, gauge.Body)
		}
		for name, body := range map[string]string{"": "{}", "bad": "{"} {
			if w := register(name, body); w.Code != 400 {
				t.Errorf("%q: %d", name, w.Code)
			}
		}
		for i := 2; i <= maxExtensions; i++ {
			if w := register("many", "{}"); (w.Code == 200) != (i < maxExtensions) || i == maxExtensions && (w.Code != 403 || !strings.Contains(w.Body.String(), "at most 10 extensions")) {
				t.Errorf("extension %d: %d %s", i+1, w.Code, w.Body)
			}
		}
		r.mu.Lock()
		if len(r.extensions) != maxExtensions {
			t.Errorf("%d extensions", len(r.extensions))
		}
		for token, extension := range r.extensions {
			if extension.name == "many" {
				delete(r.extensions, token)
			}
		}
		r.mu.Unlock()
		waits("the extensions asked")
		const next = "/2020-01-01/extension/event/next"
		go ask(next, "Lambda-Extension-Identifier", gauge.Header().Get("Lambda-Extension-Identifier"))
		waits("the second extension asked")
		go ask(next, "Lambda-Extension-Identifier", quiet.Header().Get("Lambda-Extension-Identifier"))
		synctest.Wait()
		if len(ready) != 1 || !<-ready {
			t.Fatal("not ready")
		}
		if w := runtimeCall(r, "GET", next, "", "Lambda-Extension-Identifier", "guess"); w.Code != 403 {
			t.Errorf("an unknown extension: %d", w.Code)
		}
		event := &functionEvent{ID: "one", Event: json.RawMessage(`{}`), Deadline: 7, ARN: "arn", Trace: "Root=1"}
		go r.invoke(ctx, event)
		synctest.Wait()
		if len(answers) != 2 {
			t.Fatalf("%d of 3 callers got the event, and one did not ask for events", len(answers))
		}
		if texts := (<-answers).Body.String() + (<-answers).Body.String(); !strings.Contains(texts, `{"deadlineMs":7,"eventType":"INVOKE","invokedFunctionArn":"arn","requestId":"one","tracing":{"type":"X-Amzn-Trace-Id","value":"Root=1"}}`) {
			t.Errorf("%s", texts)
		}
		// The same event comes once.
		go ask(next, "Lambda-Extension-Identifier", gauge.Header().Get("Lambda-Extension-Identifier"))
		synctest.Wait()
		if len(answers) != 0 {
			t.Error("the extension got the event twice")
		}
		r.fail(functionFault{Type: "First"})
		r.fail(functionFault{Type: "Second"})
		synctest.Wait()
		if event.fault == nil || event.fault.Type != "First" || !r.failed() {
			t.Errorf("%+v", event.fault)
		}
		if late := (&functionEvent{ID: "two"}); !r.invoke(ctx, late) || late.fault.Type != "First" {
			t.Errorf("%+v", late.fault)
		}
		if fault, ok := r.ready(ctx); ok || fault.Type != "First" {
			t.Errorf("%v, %v", fault, ok)
		}
		cancel()
		synctest.Wait()
	})
}

func TestAnExtensionGetsTheEventOfAFasterRuntime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newFunctionRuntime(hostedFunction{})
		w := runtimeCall(r, "POST", "/2020-01-01/extension/register", `{"events":["INVOKE"]}`, "Lambda-Extension-Name", "gauge")
		ask := func(ctx context.Context) *httptest.ResponseRecorder {
			return runtimeCallUntil(ctx, r, "GET", "/2020-01-01/extension/event/next", "", "Lambda-Extension-Identifier", w.Header().Get("Lambda-Extension-Identifier"))
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			runtimeCallUntil(ctx, r, "GET", nextEvent, "")
			runtimeCall(r, "POST", "/2018-06-01/runtime/invocation/one/response", "1")
			runtimeCallUntil(ctx, r, "GET", nextEvent, "")
		}()
		lost, lose := context.WithTimeout(ctx, time.Second)
		defer lose()
		ask(lost) // The connection ends before the event comes.
		if _, ok := r.ready(ctx); !ok || !r.invoke(ctx, &functionEvent{ID: "one", Event: json.RawMessage(`{}`)}) {
			t.Fatal("the runtime does not answer")
		}
		synctest.Wait()
		ready := func() bool {
			soon, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			_, ok := r.ready(soon)
			return ok
		}
		if ready() {
			t.Error("ready before the extension got its event")
		}
		late, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		if event := ask(late); !strings.Contains(event.Body.String(), `"requestId":"one"`) {
			t.Errorf("the extension got %q", event.Body)
		}
		if ready() {
			t.Error("ready while the extension works")
		}
		go ask(ctx)
		if !ready() {
			t.Error("not ready although everybody asks for an event")
		}
	})
}

func TestReportsToTheRuntimeAPI(t *testing.T) {
	for want, call := range map[string][]string{
		"Storm: no start": {"POST", "/2018-06-01/runtime/init/error", `{"errorType":"Storm","errorMessage":"no start"}`},
		"Extension.Tide: RequestId: 1 Error: An extension reported an error":  {"POST", "/2020-01-01/extension/init/error", "", "Lambda-Extension-Function-Error-Type", "Extension.Tide"},
		"Extension.Crash: RequestId: 1 Error: An extension reported an error": {"POST", "/2020-01-01/extension/exit/error", ""},
	} {
		r := newFunctionRuntime(hostedFunction{})
		if w := runtimeCall(r, call[0], call[1], call[2], call[3:]...); w.Code != 202 || r.fault == nil || r.fault.of("1").Error() != want {
			t.Errorf("%s: %d, %v", call[1], w.Code, r.fault)
		}
	}
	r := newFunctionRuntime(hostedFunction{})
	for _, call := range [][2]string{{"POST", nextEvent + "/x/y"}, {"PUT", "/2022-07-01/telemetry"}, {"PUT", "/2020-08-15/logs"}, {"GET", "/"}, {"GET", "/2018-06-01/runtime/init/error"}, {"DELETE", "/2020-01-01/extension/register"}} {
		w := runtimeCall(r, call[0], call[1], "{}")
		if w.Code != http.StatusNotImplemented && w.Code != http.StatusBadRequest || r.fault != nil {
			t.Errorf("%v: %d", call, w.Code)
		}
	}
}

func TestTheLogOfAContainer(t *testing.T) {
	var log functionLog
	_, _ = log.Write([]byte("low \xff\n"))
	if text := log.take(); text != "low \uFFFD\n" || log.take() != "" {
		t.Errorf("%q", text)
	}
	for range 3 {
		if n, err := log.Write(make([]byte, functionLogLimit/2+1)); n != functionLogLimit/2+1 || err != nil {
			t.Error(n, err)
		}
	}
	if text := log.take(); !strings.HasSuffix(text, "the rest is lost\n") || len(text) > functionLogLimit+100 {
		t.Errorf("%d bytes", len(text))
	}
	if _, _ = log.Write([]byte("again")); log.take() != "again" {
		t.Error("the log stays full")
	}
}
