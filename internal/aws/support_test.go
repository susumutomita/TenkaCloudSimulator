package aws

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// tideAccount is an AWS Emulator with parameters and a Shield subscription.
type tideAccount struct {
	t          *testing.T
	server     *httptest.Server
	mu         sync.Mutex
	parameters map[string]map[string]any // by Region and name
	subscribed bool
	calls      []string
	refuse     map[string]string // operation to error code
	stack      string            // the parameter that a stack has created
	status     string            // of the parameter in that stack
	lost       string            // the change about which a caller gets no answer
	before     func()            // what happens before a change
	reused     map[string]any    // the parameter that takes the name of a deleted one
}

func newTideAccount(t *testing.T) *tideAccount {
	a := &tideAccount{t: t, parameters: map[string]map[string]any{}, refuse: map[string]string{}}
	a.server = httptest.NewTLSServer(a)
	t.Cleanup(a.server.Close)
	return a
}

func (a *tideAccount) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, operation, _ := strings.Cut(r.Header.Get("X-Amz-Target"), ".")
	_, scope, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
	region := strings.Split(scope, "/")[2]
	a.calls = append(a.calls, operation)
	if operation == "" { // a question about a stack
		if _ = r.ParseForm(); r.Form.Get("Action") != "DescribeStackResources" {
			a.t.Errorf("unexpected question %v", r.Form)
		}
		if a.stack == "" || r.Form.Get("PhysicalResourceId") != a.stack {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprintf(w, `<DescribeStackResourcesResponse><DescribeStackResourcesResult><StackResources><member><StackName>harbor</StackName><PhysicalResourceId>%s</PhysicalResourceId><ResourceType>AWS::SSM::Parameter</ResourceType><ResourceStatus>%s</ResourceStatus></member></StackResources></DescribeStackResourcesResult></DescribeStackResourcesResponse>`, a.stack, a.status)
		return
	}
	lost := operation == a.lost
	fail := func(code string) {
		if lost {
			panic(http.ErrAbortHandler)
		}
		status := http.StatusBadRequest
		if strings.HasPrefix(code, "Internal") {
			status = http.StatusInternalServerError
		} else if code == "SlowDown" {
			status = http.StatusTooManyRequests
		}
		w.WriteHeader(status)
		// A service can repeat the input.
		_ = json.NewEncoder(w).Encode(map[string]string{"__type": "com.amazonaws#" + code, "message": "refused spring-tide"})
	}
	if code := a.refuse[operation]; code != "" {
		fail(code)
		return
	}
	var input map[string]any
	_ = json.NewDecoder(r.Body).Decode(&input)
	name, _ := input["Name"].(string)
	name = name[strings.LastIndex(name, ":parameter")+1:]
	name = strings.TrimPrefix(name, "parameter")
	present := a.parameters[region+name]
	answer := func(value any) { _ = json.NewEncoder(w).Encode(value) }
	if lost {
		answer = func(any) { panic(http.ErrAbortHandler) }
	}
	if a.before != nil && (operation == "PutParameter" || operation == "DeleteParameter") {
		a.mu.Unlock()
		a.before()
		a.mu.Lock()
		present = a.parameters[region+name]
	}
	switch operation {
	case "AddTagsToResource": // to a document
		answer(map[string]any{})
	case "PutParameter":
		if present != nil && input["Overwrite"] != true {
			fail("ParameterAlreadyExists")
			return
		}
		input["Name"] = name
		delete(input, "Overwrite")
		stored := map[string]any{"Tier": "Standard", "DataType": "text"}
		maps.Copy(stored, present)
		maps.Copy(stored, input)
		if stored["Type"] == "SecureString" && stored["KeyId"] == nil {
			stored["KeyId"] = "alias/aws/ssm"
		}
		a.parameters[region+name] = stored
		answer(map[string]any{"Version": 1})
	case "GetParameter":
		if present == nil {
			fail("ParameterNotFound")
			return
		}
		if present["Type"] == "SecureString" && input["WithDecryption"] != true {
			present = maps.Clone(present)
			present["Value"] = "AQICAHg="
		}
		answer(map[string]any{"Parameter": present})
	case "DescribeParameters":
		name := input["ParameterFilters"].([]any)[0].(map[string]any)["Values"].([]any)[0].(string)
		about := maps.Clone(a.parameters[region+name])
		if policies, ok := about["Policies"].(string); ok {
			about["Policies"] = []map[string]string{{"PolicyText": strings.Trim(policies, "[]")}}
		}
		answer(map[string]any{"Parameters": []any{about}})
	case "ListTagsForResource":
		answer(map[string]any{"TagList": a.parameters[region+input["ResourceId"].(string)]["Tags"]})
	case "DeleteParameter":
		if present == nil {
			fail("ParameterNotFound")
			return
		}
		delete(a.parameters, region+name)
		if a.reused != nil {
			a.parameters[region+name] = a.reused
		}
		answer(map[string]any{})
	case "DeleteParameters":
		deleted, invalid := []string{}, []string{}
		for _, name := range input["Names"].([]any) {
			if a.parameters[region+name.(string)] == nil {
				invalid = append(invalid, name.(string))
				continue
			}
			delete(a.parameters, region+name.(string))
			deleted = append(deleted, name.(string))
		}
		answer(map[string]any{"DeletedParameters": deleted, "InvalidParameters": invalid})
	case "GetSubscriptionState":
		answer(map[string]string{"SubscriptionState": map[bool]string{true: "ACTIVE", false: "INACTIVE"}[a.subscribed]})
	case "CreateSubscription":
		if a.subscribed {
			fail("ResourceAlreadyExistsException")
			return
		}
		a.subscribed = true
		answer(map[string]any{})
	case "DeleteSubscription":
		a.subscribed = false
		answer(map[string]any{})
	default:
		a.t.Errorf("unexpected operation %q", operation)
	}
}

func (a *tideAccount) count(operation string) (n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, call := range a.calls {
		if call == operation {
			n++
		}
	}
	return n
}

// start is one start of the simulator with its directory.
func (a *tideAccount) start(directory string) (*ServiceRoutes, func(caller, service, region, operation string, input any) int) {
	a.t.Helper()
	support, err := OpenSupport(directory)
	if err != nil {
		a.t.Fatal(err)
	}
	routes := &ServiceRoutes{external: map[string]bool{"ssm": true}, others: true,
		emulator: &localEmulator{host: a.server.Listener.Addr().String(), key: "EmulatorOperator", secret: "operator-secret", transport: a.server.Client().Transport.(*http.Transport).Clone()}}
	if err := routes.UseSupport(support); err != nil {
		a.t.Fatal(err)
	}
	a.t.Cleanup(func() { routes.Close(); support.Close() })
	return routes, func(caller, service, region, operation string, input any) int {
		a.t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			a.t.Fatal(err)
		}
		if input == nil {
			body = nil
		}
		r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
		r.Header.Set("X-Amz-Target", routeTargets[service]+operation)
		if service == "shield" {
			r.Header.Set("X-Amz-Target", shieldTarget+operation)
		}
		w := httptest.NewRecorder()
		routes.finish(w, r, sdkSignature{key: caller, service: service, region: region}, roleGrant{}, body, func() (*http.Response, error) {
			return routes.emulator.invoke(r.Context(), region, service, http.MethodPost, "/", cognitoMedia, r.Header.Get("X-Amz-Target"), body)
		})
		return w.Code
	}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &output
}

func TestSettingsReachTheNextEmulator(t *testing.T) {
	output := captureLog(t)
	directory := filepath.Join(t.TempDir(), "support")
	first := newTideAccount(t)
	routes, call := first.start(directory)
	const operator = "TCSIMOPERATOR"
	secret := map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide", "Description": "key of the tide service", "Tags": []map[string]string{{"Key": "team", "Value": "harbor"}}}
	policy := `{"Type":"Expiration","Version":"1.0","Attributes":{"Timestamp":"2099-01-01T00:00:00.000Z"}}`
	for _, step := range []struct {
		caller, service, region, operation string
		input                              map[string]any
	}{
		{operator, "ssm", "us-east-1", "PutParameter", secret},
		{operator, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Value": "neap-tide", "Overwrite": true}},
		{operator, "ssm", "eu-west-1", "PutParameter", map[string]any{"Name": "arn:aws:ssm:eu-west-1:000000000000:parameter/tide/url", "Type": "String", "Value": "https://tides.example.test", "AllowedPattern": "^https:", "Policies": "[" + policy + "]"}},
		{operator, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/old", "Type": "String", "Value": "x"}},
		{operator, "ssm", "us-east-1", "DeleteParameter", map[string]any{"Name": "/tide/old"}},
		{operator, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/kms", "Type": "SecureString", "Value": "spring-tide", "KeyId": "alias/harbor"}},
		{operator, "shield", "us-east-1", "CreateSubscription", nil},
		// A role keeps nothing, but what it changes must not come back.
		{"ASIAHARBOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/own", "Type": "String", "Value": "x"}},
		{"ASIAHARBOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Value": "ebb-tide", "Overwrite": true}},
	} {
		if code := call(step.caller, step.service, step.region, step.operation, step.input); code != http.StatusOK {
			t.Fatalf("%s: HTTP %d", step.operation, code)
		}
	}
	if code := call(operator, "ssm", "us-east-1", "PutParameter", secret); code != http.StatusBadRequest {
		t.Errorf("the emulator's error became HTTP %d", code)
	}
	routes.Close()
	if text := output.String(); strings.Count(text, "\n") != 1 || !strings.Contains(text, `the next start will not have the parameter "/tide/kms" in us-east-1: its KMS key ends`) {
		t.Errorf("log: %s", text)
	}
	// Nothing on the disk shows a value or a name.
	err := filepath.WalkDir(directory, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: %v %v", path, info.Mode(), err)
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		for _, text := range []string{"tide", "SecureString"} {
			if bytes.Contains(data, []byte(text)) {
				t.Errorf("%s shows %q", path, text)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	second := newTideAccount(t)
	routes, call = second.start(directory)
	if code := call(operator, "ssm", "us-east-1", "GetParameter", map[string]any{"Name": "/tide/none"}); code != http.StatusBadRequest {
		t.Errorf("a parameter that nobody set: HTTP %d", code)
	}
	// The first answer already sees every setting.
	want := map[string]map[string]any{
		"us-east-1/tide/key": {"Name": "/tide/key", "Type": "SecureString", "Value": "ebb-tide", "Description": "key of the tide service", "KeyId": "alias/aws/ssm", "Tier": "Standard", "DataType": "text", "Tags": []any{map[string]any{"Key": "team", "Value": "harbor"}}},
		"eu-west-1/tide/url": {"Name": "/tide/url", "Type": "String", "Value": "https://tides.example.test", "AllowedPattern": "^https:", "Policies": "[" + policy + "]", "Tier": "Standard", "DataType": "text"},
	}
	got, _ := json.Marshal(second.parameters)
	if expected, _ := json.Marshal(want); !bytes.Equal(got, expected) || !second.subscribed {
		t.Errorf("parameters: %s, subscribed: %t", got, second.subscribed)
	}
	// Only the simulator starts again. A program that calls the emulator directly
	// has changed the value.
	second.mu.Lock()
	second.parameters["us-east-1/tide/key"]["Value"] = "slack-tide"
	second.mu.Unlock()
	if call(operator, "shield", "us-east-1", "DeleteSubscription", nil) != http.StatusOK {
		t.Error("the subscription stays")
	}
	routes.Close()
	output.Reset()
	routes, _ = second.start(directory)
	routes.settings.wait(t.Context())
	routes.Close()
	if text := output.String(); strings.Count(text, "\n") != 1 || !strings.Contains(text, `the parameter "/tide/key" in us-east-1 of an earlier start: the AWS Emulator has another one with this name`) || second.parameters["us-east-1/tide/key"]["Value"] != "slack-tide" {
		t.Errorf("log: %s, parameters: %v", text, second.parameters)
	}
	third := newTideAccount(t)
	routes, _ = third.start(directory)
	routes.settings.wait(t.Context())
	if third.parameters["us-east-1/tide/key"]["Value"] != "ebb-tide" || len(third.parameters) != 2 || third.subscribed {
		t.Errorf("third emulator: %v %t", third.parameters, third.subscribed)
	}
}

func TestSettingsThatTheEmulatorRefuses(t *testing.T) {
	output := captureLog(t)
	directory := t.TempDir()
	if err := os.Chmod(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	account := newTideAccount(t)
	routes, call := account.start(directory)
	account.refuse["DescribeParameters"] = "AccessDeniedException"
	put := map[string]any{"Name": "/tide/key", "Type": "String", "Value": "spring-tide"}
	if code := call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", put); code != http.StatusOK {
		t.Errorf("HTTP %d for a value that the emulator took", code)
	}
	delete(account.refuse, "DescribeParameters")
	put["Overwrite"] = true
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", put)
	routes.Close()
	next := newTideAccount(t)
	next.refuse["PutParameter"] = "ParameterLimitExceeded"
	routes, _ = next.start(directory)
	routes.settings.wait(t.Context())
	if len(next.parameters) != 0 || next.count("PutParameter") != 1 {
		t.Errorf("parameters %v after %d calls", next.parameters, next.count("PutParameter"))
	}
	text := output.String()
	for _, want := range []string{
		`the next start will not have the change to the parameter "/tide/key" in us-east-1: the AWS Emulator answered DescribeParameters with AccessDeniedException`,
		`the AWS Emulator does not take the parameter "/tide/key" in us-east-1 of an earlier start: the AWS Emulator answered PutParameter with ParameterLimitExceeded`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in %s", want, text)
		}
	}
	if strings.Contains(text, "spring-tide") {
		t.Error("the log shows a value")
	}
}

func TestSettingsWaitForTheEmulator(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "shield", "us-east-1", "CreateSubscription", nil)
	routes.Close()
	account.subscribed = false
	account.refuse["CreateSubscription"] = "InternalErrorException"
	routes, _ = account.start(directory)
	for deadline := time.Now().Add(5 * time.Second); account.count("CreateSubscription") < 2 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
	}
	account.mu.Lock()
	delete(account.refuse, "CreateSubscription")
	account.mu.Unlock()
	if routes.settings.wait(t.Context()); !account.subscribed {
		t.Error("the subscription is missing after the emulator recovered")
	}
}

func TestARoleChangesAKeptSetting(t *testing.T) {
	for name, limited := range map[string]bool{"a session": false, "a session that may do less": true} {
		directory := filepath.Join(t.TempDir(), "support")
		account := newTideAccount(t)
		routes, call := account.start(directory)
		for _, parameter := range []string{"/tide/key", "/tide/old"} {
			call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": parameter, "Type": "SecureString", "Value": "spring-tide"})
		}
		routes.roles = &emulatorRoleGrants{}
		if !routes.roles.remember(nil, issuedSession("ASIACALLER01", stageSession, time.Now().Add(time.Hour)), limited, time.Now()) {
			t.Fatal("grant refused")
		}
		for operation, body := range map[string]string{
			"PutParameter":    `{"Name":"/tide/key","Value":"ebb-tide","Overwrite":true}`,
			"DeleteParameter": `{"Name":"/tide/old"}`,
		} {
			w := httptest.NewRecorder()
			if !routes.ForwardEmulatorRole(w, roleRequest(t.Context(), signer{"ASIACALLER01", rolesSecret, rolesToken}, "ssm", operation, body, time.Now())) || w.Code != http.StatusOK {
				t.Fatalf("%s: %s: %d %s", name, operation, w.Code, w.Body)
			}
		}
		routes.Close()
		next := newTideAccount(t)
		routes, _ = next.start(directory)
		routes.settings.wait(t.Context())
		if len(next.parameters) != 1 || next.parameters["us-east-1/tide/key"]["Value"] != "ebb-tide" {
			t.Errorf("%s: %v", name, next.parameters)
		}
	}
}

// The emulator can lack a setting that nobody has deleted.
func TestAChangeLeavesTheOtherSettingsAlone(t *testing.T) {
	for name, limited := range map[string]bool{"a session": false, "a session that may do less": true} {
		directory := filepath.Join(t.TempDir(), "support")
		account := newTideAccount(t)
		routes, call := account.start(directory)
		for _, parameter := range []string{"/tide/key", "/tide/other"} {
			call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": parameter, "Type": "SecureString", "Value": "spring-tide"})
		}
		routes.Close()
		refusing := newTideAccount(t)
		refusing.refuse["PutParameter"] = "ParameterLimitExceeded"
		routes, _ = refusing.start(directory)
		routes.settings.wait(t.Context())
		delete(refusing.refuse, "PutParameter")
		routes.roles = &emulatorRoleGrants{}
		if !routes.roles.remember(nil, issuedSession("ASIACALLER01", stageSession, time.Now().Add(time.Hour)), limited, time.Now()) {
			t.Fatal("grant refused")
		}
		w := httptest.NewRecorder()
		if !routes.ForwardEmulatorRole(w, roleRequest(t.Context(), signer{"ASIACALLER01", rolesSecret, rolesToken}, "ssm", "PutParameter", `{"Name":"/harbor/own","Type":"String","Value":"x"}`, time.Now())) || w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
		routes.Close()
		next := newTideAccount(t)
		routes, _ = next.start(directory)
		routes.settings.wait(t.Context())
		if len(next.parameters) != 2 || next.parameters["us-east-1/harbor/own"] != nil {
			t.Errorf("%s: %v", name, next.parameters)
		}
	}
}

// The answer to a change can be lost, and an emulator can refuse a setting for
// good.
func TestACopyIsNeitherLostNorStale(t *testing.T) {
	const operator, role = "TCSIMOPERATOR", "ASIACALLER01"
	type change struct {
		caller, operation string
		input             map[string]any
		status            int
	}
	for name, test := range map[string]struct {
		lost, refused bool
		change        change
		want          any // the value at the next start
	}{
		"a lost answer to a change":                {true, false, change{operator, "PutParameter", map[string]any{"Name": "tide", "Value": "ebb-tide", "Overwrite": true}, http.StatusBadGateway}, "ebb-tide"},
		"a KMS key that ends with the emulator":    {false, false, change{role, "PutParameter", map[string]any{"Name": "tide", "Value": "ebb-tide", "KeyId": "alias/harbor", "Overwrite": true}, http.StatusOK}, nil},
		"a lost answer to a deletion":              {true, false, change{operator, "DeleteParameter", map[string]any{"Name": "tide"}, http.StatusBadGateway}, nil},
		"a role that hears nothing of a deletion":  {true, false, change{role, "DeleteParameter", map[string]any{"Name": "tide"}, http.StatusBadGateway}, "spring-tide"},
		"a role that hears no refusal":             {true, true, change{role, "DeleteParameter", map[string]any{"Name": "tide"}, http.StatusBadGateway}, "spring-tide"},
		"a role that is refused":                   {false, true, change{role, "DeleteParameter", map[string]any{"Name": "tide"}, http.StatusBadRequest}, "spring-tide"},
		"a document with the same name":            {false, true, change{operator, "AddTagsToResource", map[string]any{"ResourceType": "Document", "ResourceId": "tide"}, http.StatusOK}, "spring-tide"},
		"new tags while the emulator lacks it":     {false, true, change{operator, "AddTagsToResource", map[string]any{"ResourceType": "Parameter", "ResourceId": "tide"}, http.StatusOK}, "spring-tide"},
		"a deletion of what the emulator refuses":  {false, true, change{operator, "DeleteParameter", map[string]any{"Name": "tide"}, http.StatusBadRequest}, nil},
		"a deletion with an ARN":                   {false, false, change{operator, "DeleteParameters", map[string]any{"Names": []string{"arn:aws:ssm:us-east-1:000000000000:parameter/tide"}}, http.StatusOK}, "spring-tide"},
		"a deletion of a parameter that was there": {false, false, change{role, "DeleteParameter", map[string]any{"Name": "tide"}, http.StatusOK}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), "support")
			account := newTideAccount(t)
			routes, call := account.start(directory)
			call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "tide", "Type": "SecureString", "Value": "spring-tide"})
			if test.refused {
				routes.Close()
				account = newTideAccount(t)
				account.refuse["PutParameter"] = "ParameterLimitExceeded"
				routes, call = account.start(directory)
				routes.settings.wait(t.Context())
			}
			if test.lost {
				account.lost = test.change.operation
			}
			if status := call(test.change.caller, "ssm", "us-east-1", test.change.operation, test.change.input); status != test.change.status {
				t.Errorf("%s: HTTP %d", test.change.operation, status)
			}
			routes.Close()
			next := newTideAccount(t)
			routes, _ = next.start(directory)
			routes.settings.wait(t.Context())
			if got := next.parameters["us-east-1tide"]["Value"]; got != test.want {
				t.Errorf("%v at the next start, want %v", got, test.want)
			}
		})
	}
}

// A start of the emulator alone loses every setting, and nobody has deleted one.
func TestARoleFindsTheSettingsThatTheEmulatorHasLost(t *testing.T) {
	const operator, role = "TCSIMOPERATOR", "ASIACALLER01"
	keep := map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "placeholder"}
	for name, test := range map[string]struct {
		caller, service, operation string
		input                      map[string]any
		status                     int
		want                       any // the value at the next start
		subscribed                 bool
		refuse                     string // an error code for the kept setting
	}{
		"a role that creates what is missing":    {role, "ssm", "PutParameter", keep, http.StatusBadRequest, "spring-tide", true, ""},
		"a role that replaces it":                {role, "ssm", "PutParameter", map[string]any{"Name": "/tide/key", "Value": "ebb-tide", "Overwrite": true}, http.StatusOK, "ebb-tide", true, ""},
		"a role that deletes several":            {role, "ssm", "DeleteParameters", map[string]any{"Names": []string{"/tide/none", "/tide/key"}}, http.StatusOK, nil, true, ""},
		"a role that deletes with an ARN":        {role, "ssm", "DeleteParameters", map[string]any{"Names": []string{"arn:aws:ssm:eu-west-1:000000000000:parameter/tide/key"}}, http.StatusOK, "spring-tide", true, ""},
		"a role that deletes others":             {role, "ssm", "DeleteParameters", map[string]any{"Names": []string{"/tide/none"}}, http.StatusOK, "spring-tide", true, ""},
		"a role that subscribes":                 {role, "shield", "CreateSubscription", nil, http.StatusBadRequest, "spring-tide", true, ""},
		"a role that ends the subscription":      {role, "shield", "DeleteSubscription", nil, http.StatusOK, "spring-tide", false, ""},
		"an operator who sets the value again":   {operator, "ssm", "PutParameter", keep, http.StatusOK, "placeholder", true, ""},
		"an operator who changes the tags of it": {operator, "ssm", "AddTagsToResource", map[string]any{"ResourceType": "Parameter", "ResourceId": "/tide/key"}, http.StatusOK, "spring-tide", true, ""},
		"a role that deletes what is refused":    {role, "ssm", "DeleteParameters", map[string]any{"Names": []string{"/tide/key"}}, http.StatusOK, "spring-tide", true, "ParameterLimitExceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), "support")
			account := newTideAccount(t)
			routes, call := account.start(directory)
			call(operator, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide"})
			call(operator, "shield", "us-east-1", "CreateSubscription", nil)
			account.mu.Lock()
			clear(account.parameters)
			account.subscribed = false
			if test.refuse != "" {
				account.refuse["PutParameter"] = test.refuse
			}
			account.mu.Unlock()
			if status := call(test.caller, test.service, "us-east-1", test.operation, test.input); status != test.status {
				t.Errorf("%s: HTTP %d", test.operation, status)
			}
			if test.operation == "AddTagsToResource" && account.parameters["us-east-1/tide/key"]["Value"] != "spring-tide" {
				t.Error("the emulator does not have the parameter again")
			}
			routes.Close()
			next := newTideAccount(t)
			routes, _ = next.start(directory)
			routes.settings.wait(t.Context())
			if got := next.parameters["us-east-1/tide/key"]["Value"]; got != test.want || next.subscribed != test.subscribed {
				t.Errorf("the next start has %v and the subscription %t, want %v and %t", got, next.subscribed, test.want, test.subscribed)
			}
		})
	}
}

// What a role creates in the place of a setting that the emulator refuses is not
// that setting.
func TestARoleDoesNotReplaceARefusedSetting(t *testing.T) {
	const operator, role = "TCSIMOPERATOR", "ASIACALLER01"
	directory := filepath.Join(t.TempDir(), "support")
	start := func(refuse string) (*tideAccount, *ServiceRoutes, func(caller, service, region, operation string, input any) int) {
		account := newTideAccount(t)
		if refuse != "" {
			account.refuse["PutParameter"] = refuse
		}
		routes, call := account.start(directory)
		routes.settings.wait(t.Context())
		delete(account.refuse, "PutParameter")
		return account, routes, call
	}
	create := map[string]any{"Name": "/tide/key", "Type": "String", "Value": "placeholder"}
	_, routes, call := start("")
	call(operator, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide"})
	routes.Close()

	_, routes, call = start("ParameterLimitExceeded")
	for _, change := range []struct {
		operation string
		input     map[string]any
	}{
		{"PutParameter", create},
		{"AddTagsToResource", map[string]any{"ResourceType": "Parameter", "ResourceId": "/tide/key"}},
		{"PutParameter", map[string]any{"Name": "/tide/key", "Value": "ebb-tide", "Overwrite": true}},
		{"DeleteParameters", map[string]any{"Names": []string{"/tide/key"}}},
	} {
		if status := call(role, "ssm", "us-east-1", change.operation, change.input); status != http.StatusOK {
			t.Errorf("%s: HTTP %d", change.operation, status)
		}
	}
	routes.Close()

	account, routes, call := start("ParameterLimitExceeded")
	if got := routes.settings.kept[setting{Service: "ssm", Region: "us-east-1", Name: "/tide/key"}.id()].Parameter["Value"]; got != "spring-tide" {
		t.Errorf("the copy is %v", got)
	}
	// The same while the simulator still tries to give the setting to an emulator
	// in which a program has created another one.
	id := setting{Service: "ssm", Region: "us-east-1", Name: "/tide/key"}.id()
	account.parameters["us-east-1/tide/key"] = map[string]any{"Name": "/tide/key", "Type": "String", "Value": "placeholder"}
	routes.settings.lacking[id] = lackOwed
	call(role, "ssm", "us-east-1", "AddTagsToResource", map[string]any{"ResourceType": "Parameter", "ResourceId": "/tide/key"})
	if got := routes.settings.kept[id].Parameter["Value"]; got != "spring-tide" || routes.settings.lacking[id] != lackRefused {
		t.Errorf("the copy is %v, state %d", got, routes.settings.lacking[id])
	}
	delete(account.parameters, "us-east-1/tide/key")
	// The operator decides, and a role can change the new value.
	call(role, "ssm", "us-east-1", "PutParameter", create)
	call(operator, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Value": "neap-tide", "Overwrite": true})
	call(role, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Value": "slack-tide", "Overwrite": true})
	routes.Close()
	if account.parameters["us-east-1/tide/key"]["Value"] != "slack-tide" {
		t.Errorf("parameters: %v", account.parameters)
	}
	account, _, _ = start("")
	if got := account.parameters["us-east-1/tide/key"]["Value"]; got != "slack-tide" {
		t.Errorf("the next start has %v", got)
	}
}

// The emulator loses a setting, and somebody creates another parameter with its
// name. No start of the simulator and no change by a role takes that for the
// operator's value.
func TestAnotherParameterDoesNotReplaceASetting(t *testing.T) {
	const operator, role = "TCSIMOPERATOR", "ASIACALLER01"
	tags := map[string]any{"ResourceType": "Parameter", "ResourceId": "/tide/key", "Tags": []any{map[string]string{"Key": "team", "Value": "harbor"}}}
	for name, test := range map[string]struct {
		refused bool // The emulator refuses the setting, and a role creates the other one.
		alone   bool // The simulator starts again.
	}{
		"a function creates it, and a role changes it":             {false, false},
		"a function creates it, and the simulator starts again":    {false, true},
		"a role creates what is refused":                           {true, false},
		"a role creates what is refused, and the simulator starts": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			output := captureLog(t)
			directory := filepath.Join(t.TempDir(), "support")
			account := newTideAccount(t)
			routes, call := account.start(directory)
			call(operator, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide"})
			create := map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "placeholder"}
			if test.refused {
				routes.Close()
				account = newTideAccount(t)
				account.refuse["PutParameter"] = "ParameterLimitExceeded"
				routes, call = account.start(directory)
				routes.settings.wait(t.Context())
				delete(account.refuse, "PutParameter")
				call(role, "ssm", "us-east-1", "PutParameter", create)
			} else {
				account.mu.Lock()
				account.parameters["us-east-1/tide/key"] = create
				account.mu.Unlock()
			}
			if test.alone {
				routes.Close()
				routes, call = account.start(directory)
				routes.settings.wait(t.Context())
			}
			if status := call(role, "ssm", "us-east-1", "AddTagsToResource", tags); status != http.StatusOK {
				t.Errorf("HTTP %d", status)
			}
			routes.Close()
			if got := account.parameters["us-east-1/tide/key"]["Value"]; got != "placeholder" {
				t.Errorf("the emulator has %v", got)
			}
			if text := output.String(); test.refused == !strings.Contains(text, "ParameterLimitExceeded") || (test.alone || !test.refused) == !strings.Contains(text, "the AWS Emulator has another one with this name") || strings.Contains(text, "spring-tide") || strings.Contains(text, "placeholder") {
				t.Errorf("log: %s", text)
			}
			next := newTideAccount(t)
			routes, _ = next.start(directory)
			routes.settings.wait(t.Context())
			if got := next.parameters["us-east-1/tide/key"]["Value"]; got != "spring-tide" {
				t.Errorf("the next start has %v", got)
			}
		})
	}
}

// The emulator takes a value, but the simulator cannot read it back. What went
// through the simulator is no parameter of somebody else.
func TestAValueThatCannotBeReadBack(t *testing.T) {
	const operator, role = "TCSIMOPERATOR", "ASIACALLER01"
	put := func(value string) map[string]any {
		return map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": value, "Overwrite": true}
	}
	for name, test := range map[string]struct {
		caller  string
		refused bool   // Before that, the emulator has another parameter with this name.
		lost    bool   // The answers to the changes are lost.
		undone  bool   // The emulator does not make the second change.
		foreign string // the value of a parameter that a function then creates
		then    string // what a role does in the end
		want    any    // at the next start
	}{
		"a role":                              {role, false, false, false, "", "PutParameter", "neap-tide"},
		"the operator without an answer":      {operator, false, true, false, "", "PutParameter", "neap-tide"},
		"the operator with half the changes":  {operator, false, true, true, "", "PutParameter", "neap-tide"},
		"the operator over a refused one":     {operator, true, true, false, "", "PutParameter", "neap-tide"},
		"the operator":                        {operator, false, false, false, "", "PutParameter", "neap-tide"},
		"the operator, and a role deletes it": {operator, false, false, false, "", "DeleteParameter", nil},
		"the operator over another parameter": {operator, true, false, false, "", "PutParameter", "neap-tide"},
		"a role, and then another parameter":  {role, false, false, false, "placeholder", "PutParameter", "spring-tide"},
		"a role, and then a replaced value":   {role, false, false, false, "ebb-tide", "PutParameter", "spring-tide"},
	} {
		t.Run(name, func(t *testing.T) {
			output := captureLog(t)
			directory := filepath.Join(t.TempDir(), "support")
			account := newTideAccount(t)
			routes, call := account.start(directory)
			set := func(edit func()) {
				account.mu.Lock()
				defer account.mu.Unlock()
				edit()
			}
			call(operator, "ssm", "us-east-1", "PutParameter", put("spring-tide"))
			create := func(value string) {
				set(func() {
					account.parameters["us-east-1/tide/key"] = map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": value}
				})
			}
			if test.refused {
				create("placeholder")
				call(role, "ssm", "us-east-1", "PutParameter", put("placeholder"))
			}
			want := http.StatusOK
			set(func() {
				if account.refuse["DescribeParameters"] = "ThrottlingException"; test.lost {
					account.lost, want = "PutParameter", http.StatusBadGateway
				}
			})
			for _, value := range []string{"ebb-tide", "high-tide"} {
				if test.undone && value == "high-tide" {
					set(func() { account.refuse["PutParameter"] = "InternalErrorException" })
				}
				if status := call(test.caller, "ssm", "us-east-1", "PutParameter", put(value)); status != want {
					t.Errorf("%s: HTTP %d", value, status)
				}
			}
			set(func() { clear(account.refuse); account.lost = "" })
			if test.foreign != "" {
				create(test.foreign)
			}
			for range 2 {
				call(role, "ssm", "us-east-1", test.then, put("neap-tide"))
			}
			routes.Close()
			if known := len(routes.settings.unread); known != map[bool]int{true: 1}[test.foreign != ""] {
				t.Errorf("%d settings with values that nobody has read", known)
			}
			if n := strings.Count(output.String(), "another one with this name"); n != map[bool]int{true: 1}[test.refused || test.foreign != ""] || strings.Contains(output.String(), "-tide") {
				t.Errorf("log: %s", output)
			}
			next := newTideAccount(t)
			routes, _ = next.start(directory)
			routes.settings.wait(t.Context())
			if got := next.parameters["us-east-1/tide/key"]["Value"]; got != test.want {
				t.Errorf("the next start has %v, want %v", got, test.want)
			}
		})
	}
}

// A request that creates a parameter only if it is missing. For a role, the kept
// setting is never missing, so its value stays the one of another parameter. The
// operator can create the setting again in an emulator that has lost it.
func TestAValueForAMissingParameter(t *testing.T) {
	for caller, want := range map[string]string{"ASIACALLER01": "spring-tide", "TCSIMOPERATOR": "neap-tide"} {
		t.Run(caller, func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), "support")
			account := newTideAccount(t)
			routes, call := account.start(directory)
			put := func(caller, value string, overwrite bool) int {
				return call(caller, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": value, "Overwrite": overwrite})
			}
			put("TCSIMOPERATOR", "spring-tide", false)
			account.mu.Lock()
			clear(account.parameters)
			account.refuse["DescribeParameters"] = "ThrottlingException"
			if caller == "ASIACALLER01" {
				// The simulator itself puts the setting first. The next answer is lost.
				account.before = func() {
					account.mu.Lock()
					defer account.mu.Unlock()
					account.lost = "PutParameter"
				}
			}
			account.mu.Unlock()
			if status := put(caller, "placeholder", false); status != map[string]int{"ASIACALLER01": http.StatusBadGateway, "TCSIMOPERATOR": http.StatusOK}[caller] {
				t.Errorf("HTTP %d", status)
			}
			account.mu.Lock()
			if n := len(slices.DeleteFunc(slices.Clone(account.calls), func(one string) bool { return one != "PutParameter" })); n != map[string]int{"ASIACALLER01": 3, "TCSIMOPERATOR": 2}[caller] {
				t.Errorf("%d requests: %v", n, account.calls)
			}
			// A role's emulator starts again, and a function creates its own parameter.
			account.before, account.lost = nil, ""
			account.parameters["us-east-1/tide/key"] = map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "placeholder"}
			clear(account.refuse)
			account.mu.Unlock()
			put("ASIACALLER01", "neap-tide", true)
			routes.Close()
			next := newTideAccount(t)
			routes, _ = next.start(directory)
			routes.settings.wait(t.Context())
			if got := next.parameters["us-east-1/tide/key"]["Value"]; got != want {
				t.Errorf("the next start has %v, want %s", got, want)
			}
		})
	}
}

// A deletion that succeeded needs no look at the emulator, which can fail or
// find another parameter with the name.
func TestADeletionNeedsNoReading(t *testing.T) {
	const operator, role = "TCSIMOPERATOR", "ASIACALLER01"
	for name, test := range map[string]struct {
		caller string
		reused bool
	}{
		"the emulator does not answer a role": {role, false}, "the emulator does not answer the operator": {operator, false},
		"a function reuses the name after a role": {role, true}, "a function reuses the name after the operator": {operator, true},
	} {
		t.Run(name, func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), "support")
			account := newTideAccount(t)
			routes, call := account.start(directory)
			input := map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide"}
			call(operator, "ssm", "us-east-1", "PutParameter", input)
			call(operator, "shield", "us-east-1", "CreateSubscription", nil)
			account.mu.Lock()
			account.refuse["GetSubscriptionState"] = "ThrottlingException"
			if test.reused {
				account.reused = map[string]any{"Name": "/tide/key", "Type": "String", "Value": "placeholder"}
			} else {
				account.before = func() {
					account.mu.Lock()
					defer account.mu.Unlock()
					if account.calls[len(account.calls)-1] == "DeleteParameter" {
						account.refuse["GetParameter"] = "ThrottlingException"
					}
				}
			}
			account.mu.Unlock()
			for service, operation := range map[string]string{"ssm": "DeleteParameter", "shield": "DeleteSubscription"} {
				if status := call(test.caller, service, "us-east-1", operation, map[string]any{"Name": "/tide/key"}); status != http.StatusOK {
					t.Errorf("%s: HTTP %d", operation, status)
				}
			}
			account.mu.Lock()
			account.before = nil
			clear(account.refuse)
			account.mu.Unlock()
			input["Value"] = "neap-tide"
			if status, want := call(role, "ssm", "us-east-1", "PutParameter", input), map[bool]int{false: http.StatusOK, true: http.StatusBadRequest}[test.reused]; status != want {
				t.Errorf("HTTP %d for a new parameter, want %d", status, want)
			}
			routes.Close()
			next := newTideAccount(t)
			routes, _ = next.start(directory)
			routes.settings.wait(t.Context())
			if len(next.parameters) != 0 || next.subscribed {
				t.Errorf("the next start has %v and the subscription %t", next.parameters, next.subscribed)
			}
		})
	}
}

// The emulator refuses to delete another parameter with the name of a setting.
func TestARefusedDeletionChangesNoCopy(t *testing.T) {
	for name, parameter := range map[string]map[string]any{
		"another value": {"Name": "/tide/key", "Type": "String", "Value": "placeholder"},
		"another key":   {"Name": "/tide/key", "Type": "SecureString", "Value": "placeholder", "KeyId": "alias/harbor"},
	} {
		t.Run(name, func(t *testing.T) {
			directory := filepath.Join(t.TempDir(), "support")
			account := newTideAccount(t)
			routes, call := account.start(directory)
			call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide"})
			account.mu.Lock()
			account.parameters["us-east-1/tide/key"] = parameter
			account.refuse["DeleteParameter"] = "ThrottlingException"
			account.mu.Unlock()
			if status := call("TCSIMOPERATOR", "ssm", "us-east-1", "DeleteParameter", map[string]any{"Name": "/tide/key"}); status != http.StatusBadRequest {
				t.Errorf("HTTP %d", status)
			}
			routes.Close()
			next := newTideAccount(t)
			routes, _ = next.start(directory)
			routes.settings.wait(t.Context())
			if got := next.parameters["us-east-1/tide/key"]["Value"]; got != "spring-tide" {
				t.Errorf("the next start has %v", got)
			}
		})
	}
}

// Only the simulator starts again, and the emulator is slow. It still has the
// setting, so the copy follows it.
func TestALateRestorationFindsTheSetting(t *testing.T) {
	shorten(t, &settingWait, 50*time.Millisecond)
	shorten(t, &settingRetry, 10*time.Millisecond)
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide"})
	routes.Close()
	account.refuse["PutParameter"] = "ThrottlingException"
	routes, call = account.start(directory)
	<-routes.settings.restored
	account.mu.Lock()
	delete(account.refuse, "PutParameter")
	account.mu.Unlock()
	eventually(t, "the end of the restoration", func() bool {
		_ = routes.settings.enter(t.Context())
		defer routes.settings.leave()
		return len(routes.settings.lacking) == 0
	})
	if status := call("ASIACALLER01", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Value": "ebb-tide", "Overwrite": true}); status != http.StatusOK {
		t.Errorf("HTTP %d", status)
	}
	routes.Close()
	for _, one := range routes.settings.kept {
		if one.Parameter["Value"] != "ebb-tide" {
			t.Errorf("the copy is %v", one.Parameter["Value"])
		}
	}
}

// A subscription has no value that could differ.
func TestASubscriptionThatIsThereIsTheKeptOne(t *testing.T) {
	output := captureLog(t)
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "shield", "us-east-1", "CreateSubscription", nil)
	routes.Close()
	routes, call = account.start(directory)
	routes.settings.wait(t.Context())
	if len(routes.settings.kept) != 1 {
		t.Fatalf("%d copies", len(routes.settings.kept))
	}
	if status := call("ASIACALLER01", "shield", "us-east-1", "DeleteSubscription", nil); status != http.StatusOK || account.subscribed {
		t.Errorf("HTTP %d, subscribed %t", status, account.subscribed)
	}
	routes.Close()
	if len(routes.settings.kept) != 0 || output.Len() != 0 {
		t.Errorf("%d copies, log: %s", len(routes.settings.kept), output)
	}
}

// An emulator that ends and starts again while requests wait gets all its time.
func TestTheWaitBeginsAgainWithTheEmulator(t *testing.T) {
	shorten(t, &settingWait, 1500*time.Millisecond)
	shorten(t, &settingRetry, 10*time.Millisecond)
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide"})
	routes.Close()
	account = newTideAccount(t)
	account.refuse["PutParameter"] = "InternalServerError"
	routes, _ = account.start(directory)
	attempts := func(n int) {
		n += account.count("PutParameter")
		eventually(t, "more attempts", func() bool { return account.count("PutParameter") >= n })
	}
	attempts(2)
	account.mu.Lock()
	account.lost = "PutParameter"
	account.mu.Unlock()
	attempts(5)
	account.mu.Lock()
	account.lost = ""
	begun := time.Now()
	account.mu.Unlock()
	<-routes.settings.restored
	if waited := time.Since(begun); waited < settingWait {
		t.Errorf("the requests waited only %v", waited)
	}
}

// Nobody knows what the emulator has while it answers with a fault of its own.
func TestARoleWaitsForAnEmulatorWithAFault(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "spring-tide"})
	remove := map[string]any{"Names": []string{"/tide/key"}}
	for _, code := range []string{"InternalServerError", "ThrottlingException", "TooManyUpdates", "SlowDown"} {
		account.refuse["PutParameter"] = code
		if status := call("ASIACALLER01", "ssm", "us-east-1", "DeleteParameters", remove); status != http.StatusBadGateway || account.count("DeleteParameters") != 0 {
			t.Errorf("%s: HTTP %d after %d deletions", code, status, account.count("DeleteParameters"))
		}
	}
	// It has a parameter with this name, but does not show the value.
	delete(account.refuse, "PutParameter")
	account.refuse["GetParameter"] = "InternalServerError"
	if status := call("ASIACALLER01", "ssm", "us-east-1", "DeleteParameters", remove); status != http.StatusBadGateway || account.count("DeleteParameters") != 0 {
		t.Errorf("an unknown value: HTTP %d after %d deletions", status, account.count("DeleteParameters"))
	}
	delete(account.refuse, "GetParameter")
	if status := call("ASIACALLER01", "ssm", "us-east-1", "DeleteParameters", remove); status != http.StatusOK || len(account.parameters) != 0 || len(routes.settings.kept) != 0 {
		t.Errorf("HTTP %d, parameters %v, %d copies", status, account.parameters, len(routes.settings.kept))
	}
}

func TestTheRestorationGoesOnAfterTheWait(t *testing.T) {
	for _, code := range []string{"InternalServerError", "ThrottlingException"} {
		t.Run(code, func(t *testing.T) {
			output := captureLog(t)
			shorten(t, &settingWait, 100*time.Millisecond)
			shorten(t, &settingRetry, 10*time.Millisecond)
			directory := filepath.Join(t.TempDir(), "support")
			account := newTideAccount(t)
			routes, call := account.start(directory)
			for _, name := range []string{"/tide/key", "/tide/other"} {
				call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": name, "Type": "SecureString", "Value": "spring-tide"})
			}
			routes.Close()
			next := newTideAccount(t)
			next.refuse["PutParameter"] = code
			routes, call = next.start(directory)
			select {
			case <-routes.settings.restored: // No request waits any longer.
			case <-time.After(10 * time.Second):
				t.Fatal("the requests still wait")
			}
			if next.count("PutParameter") < 4 {
				t.Errorf("%d attempts", next.count("PutParameter"))
			}
			// The operator's change does not reach the emulator, which still needs the setting.
			next.mu.Lock()
			next.lost = "PutParameter"
			next.mu.Unlock()
			if status := call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "SecureString", "Value": "ebb-tide", "Overwrite": true}); status != http.StatusBadGateway {
				t.Errorf("HTTP %d without an answer", status)
			}
			next.mu.Lock()
			next.lost = ""
			// A function has created it in the meantime.
			next.parameters["us-east-1/tide/other"] = map[string]any{"Name": "/tide/other", "Type": "String", "Value": "placeholder"}
			delete(next.refuse, "PutParameter")
			next.mu.Unlock()
			eventually(t, "the setting", func() bool {
				next.mu.Lock()
				defer next.mu.Unlock()
				return next.parameters["us-east-1/tide/key"] != nil
			})
			eventually(t, "the end of the restoration", func() bool {
				_ = routes.settings.enter(t.Context())
				defer routes.settings.leave()
				return routes.settings.lacking[setting{Service: "ssm", Region: "us-east-1", Name: "/tide/other"}.id()] == lackRefused
			})
			routes.Close()
			for _, one := range routes.settings.kept {
				if one.Parameter["Value"] != "spring-tide" {
					t.Errorf("the copy of %v has changed", one)
				}
			}
			for _, want := range []string{
				`does not take the parameter "/tide/key" in us-east-1 of an earlier start yet: the AWS Emulator answered PutParameter with ` + code + `. The simulator keeps trying`,
				`does not take the parameter "/tide/other" in us-east-1 of an earlier start: the AWS Emulator has another one with this name`,
			} {
				if strings.Count(output.String(), want) != 1 {
					t.Errorf("missing %q in %s", want, output)
				}
			}
		})
	}
}

func TestARequestWaitsForALimitedTime(t *testing.T) {
	shorten(t, &settingWait, 100*time.Millisecond)
	settings := &keptSettings{restored: make(chan struct{}), hurry: make(chan struct{}, 1), away: make(chan struct{})}
	waited := make(chan struct{})
	go func() { defer close(waited); settings.wait(t.Context()) }()
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		t.Fatal("the request still waits")
	}
	// A change outlives its caller, so it has a limit of its own.
	for operation, limit := range map[string]time.Duration{"PutParameter": settingChange, "GetParameter": time.Hour} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("X-Amz-Target", routeTargets["ssm"]+operation)
		began := time.Now()
		ctx, cancel := settings.lifetime(r, "ssm", time.Hour)
		cancel()
		if end, _ := ctx.Deadline(); end.Sub(began).Round(time.Second) != limit {
			t.Errorf("%s ends after %s", operation, end.Sub(began))
		}
	}
}

// The next start refuses such a file, and does not start without it.
func TestASettingThatIsTooLargeIsNotKept(t *testing.T) {
	output := captureLog(t)
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "String", "Value": "spring-tide"})
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Value": strings.Repeat("x", settingFileLimit), "Overwrite": true})
	routes.Close()
	next := newTideAccount(t)
	routes, _ = next.start(directory)
	routes.settings.wait(t.Context())
	if got := next.parameters["us-east-1/tide/key"]["Value"]; got != "spring-tide" || !strings.Contains(output.String(), `the next start will not have the change to the parameter "/tide/key" in us-east-1: it is larger than 1 MiB`) {
		t.Errorf("the next start has %v, log: %s", got, output)
	}
}

func TestADeletedSettingIsNotRestored(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	for _, parameter := range []string{"/tide/key", "/tide/old"} {
		call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": parameter, "Type": "String", "Value": "spring-tide"})
	}
	routes.Close()
	next := newTideAccount(t)
	next.refuse["PutParameter"] = "InternalErrorException" // The restoration takes long.
	routes, _ = next.start(directory)
	eventually(t, "a first attempt", func() bool { return next.count("PutParameter") != 0 })
	body := []byte(`{"Name":"/tide/old"}`)
	resp, err := routes.settings.change(t.Context(), sdkSignature{key: "TCSIMOPERATOR", service: "ssm", region: "us-east-1"}, routeTargets["ssm"]+"DeleteParameter", body, func() (*http.Response, error) {
		resp, err := routes.emulator.invoke(t.Context(), "us-east-1", "ssm", http.MethodPost, "/", cognitoMedia, routeTargets["ssm"]+"DeleteParameter", body)
		next.mu.Lock()
		delete(next.refuse, "PutParameter")
		next.mu.Unlock()
		time.Sleep(settingRetry + 500*time.Millisecond) // The answer takes long, too.
		return resp, err
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	routes.settings.wait(t.Context())
	next.mu.Lock()
	defer next.mu.Unlock()
	if len(next.parameters) != 1 || next.parameters["us-east-1/tide/key"] == nil {
		t.Errorf("parameters: %v", next.parameters)
	}
}

func TestTheEndDoesNotWaitForAChange(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "String", "Value": "spring-tide"})
	routes.Close()
	next := newTideAccount(t)
	next.refuse["PutParameter"] = "InternalErrorException"
	routes, _ = next.start(directory)
	eventually(t, "a first attempt", func() bool { return next.count("PutParameter") != 0 })
	sent, answered, changed, ended := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(changed)
		_, _ = routes.settings.change(t.Context(), sdkSignature{key: "TCSIMOPERATOR", service: "ssm", region: "us-east-1"}, routeTargets["ssm"]+"DeleteParameter", []byte(`{"Name":"/tide/old"}`), func() (*http.Response, error) {
			close(sent)
			<-answered
			return nil, io.ErrUnexpectedEOF
		})
	}()
	<-sent
	time.Sleep(settingRetry + 500*time.Millisecond) // The restoration waits, too.
	go func() { defer close(ended); routes.Close() }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Error("the end waits for the change")
	}
	close(answered)
	<-changed
	<-ended
}

func TestAChangeOutlivesItsCaller(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	routes.roles = &emulatorRoleGrants{}
	role := signer{"ASIACALLER01", rolesSecret, rolesToken}
	defer routes.roles.lend(role, "AROATIDEROLE0001:tide", time.Now().Add(time.Hour))()
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "String", "Value": "spring-tide"})
	for value, forward := range map[string]func(context.Context, string) bool{
		"neap-tide": func(ctx context.Context, body string) bool {
			return routes.Forward(httptest.NewRecorder(), operatorRequest(ctx, "ssm", "PutParameter", body))
		},
		"ebb-tide": func(ctx context.Context, body string) bool {
			return routes.ForwardEmulatorRole(httptest.NewRecorder(), roleRequest(ctx, role, "ssm", "PutParameter", body, time.Now()))
		},
	} {
		ctx, leave := context.WithCancel(t.Context())
		account.before = func() { leave(); time.Sleep(200 * time.Millisecond) }
		if !forward(ctx, `{"Name":"/tide/key","Type":"String","Value":"`+value+`","Overwrite":true}`) {
			t.Fatal("the request was not delegated")
		}
		account.before = nil
		if got := routes.settings.kept[setting{Service: "ssm", Region: "us-east-1", Name: "/tide/key"}.id()].Parameter["Value"]; got != value {
			t.Errorf("the copy is %v, want %s", got, value)
		}
	}
}

func TestAnImpatientCallerDoesNotReplaceASetting(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "String", "Value": "spring-tide"})
	routes.Close()
	next := newTideAccount(t)
	next.refuse["PutParameter"] = "InternalErrorException" // The restoration takes long.
	routes, _ = next.start(directory)
	eventually(t, "a first attempt", func() bool { return next.count("PutParameter") != 0 })
	next.mu.Lock()
	delete(next.refuse, "PutParameter")
	next.mu.Unlock()
	ctx, leave := context.WithCancel(t.Context())
	leave()
	w := httptest.NewRecorder()
	routes.Forward(w, operatorRequest(ctx, "ssm", "PutParameter", `{"Name":"/tide/key","Type":"String","Value":"neap-tide"}`))
	if got := routes.settings.kept[setting{Service: "ssm", Region: "us-east-1", Name: "/tide/key"}.id()].Parameter["Value"]; w.Code != http.StatusBadRequest || got != "spring-tide" {
		t.Errorf("%d, and the copy is %v", w.Code, got)
	}
}

// A program that sets up its own account knows nothing of an earlier start.
func TestAParameterOfAnEarlierStartGivesWay(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	put := func(call func(caller, service, region, operation string, input any) int, caller, value string) int {
		return call(caller, "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "String", "Value": value})
	}
	account := newTideAccount(t)
	routes, call := account.start(directory)
	put(call, "TCSIMOPERATOR", "spring-tide")
	routes.Close()

	account = newTideAccount(t)
	support, err := OpenSupport(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := support.Accompany(); err != nil {
		t.Fatal(err)
	}
	support.Close()
	routes, call = account.start(directory)
	routes.settings.wait(t.Context())
	if !account.subscribed {
		t.Error("the account has no Shield Advanced subscription")
	}
	if status := put(call, "TCSIMOPERATOR", "neap-tide"); status != http.StatusBadRequest {
		t.Errorf("without Accompany: %d", status)
	}
	routes.settings.yields = true
	if status := put(call, "AROASHIP", "neap-tide"); status != http.StatusBadRequest {
		t.Errorf("a role replaced the parameter: %d", status)
	}
	// A refusal leaves the parameter as it was, whichever request gets it.
	for _, operation := range []string{"DeleteParameter", "PutParameter"} {
		account.mu.Lock()
		account.refuse[operation] = "ThrottlingException"
		account.mu.Unlock()
		if status := call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "String", "Value": "neap-tide", "Overwrite": operation == "PutParameter"}); status != http.StatusBadRequest {
			t.Errorf("a refused %s: %d", operation, status)
		}
		account.mu.Lock()
		account.refuse[operation] = ""
		account.mu.Unlock()
	}
	// The answer to the first one gets lost, whether the emulator has done it or not.
	for _, refusal := range []string{"", "ThrottlingException"} {
		account.mu.Lock()
		account.lost, account.refuse["PutParameter"] = "PutParameter", refusal
		account.mu.Unlock()
		if status := put(call, "TCSIMOPERATOR", "neap-tide"); status != http.StatusBadGateway {
			t.Errorf("a lost answer: %d", status)
		}
	}
	account.mu.Lock()
	account.lost, account.refuse["PutParameter"] = "", ""
	account.mu.Unlock()
	if status := put(call, "TCSIMOPERATOR", "neap-tide"); status != http.StatusOK || account.parameters["us-east-1/tide/key"]["Value"] != "neap-tide" {
		t.Errorf("the first one of this start: %d", status)
	}
	if status := put(call, "TCSIMOPERATOR", "low-tide"); status != http.StatusBadRequest {
		t.Errorf("a second one: %d", status)
	}
	routes.Close()

	// The operator has deleted the parameter in this start, so a new one is theirs.
	account = newTideAccount(t)
	routes, call = account.start(directory)
	routes.settings.wait(t.Context())
	routes.settings.yields = true
	for n, want := range []int{http.StatusOK, http.StatusOK, http.StatusBadRequest} {
		status := 0
		if n == 0 {
			status = call("TCSIMOPERATOR", "ssm", "us-east-1", "DeleteParameter", map[string]any{"Name": "/tide/key"})
		} else {
			status = put(call, "TCSIMOPERATOR", fmt.Sprint("tide-", n))
		}
		if status != want {
			t.Errorf("request %d after a deletion: %d, want %d", n, status, want)
		}
	}
}

func TestARefusedEndKeepsNoSubscriptionOfARole(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	account.subscribed, account.refuse["DeleteSubscription"] = true, "LockedSubscriptionException"
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "shield", "us-east-1", "DeleteSubscription", nil)
	routes.Close()
	next := newTideAccount(t)
	routes, _ = next.start(directory)
	if routes.settings.wait(t.Context()); next.subscribed {
		t.Error("the next start subscribed")
	}
}

func TestAStackCreatesItsParameterAgain(t *testing.T) {
	output := captureLog(t)
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	account.stack, account.status = "/tide/former", "DELETE_COMPLETE"
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/former", "Type": "String", "Value": "spring-tide"})
	account.stack, account.status = "/tide/key", "CREATE_COMPLETE"
	account.parameters["us-east-1/tide/key"] = map[string]any{"Name": "/tide/key", "Type": "String", "Value": "later"}
	for _, parameter := range []string{"/tide/key", "/tide/other"} {
		call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": parameter, "Type": "String", "Value": "spring-tide", "Overwrite": true})
	}
	routes.Close()
	next := newTideAccount(t)
	routes, _ = next.start(directory)
	routes.settings.wait(t.Context())
	if len(next.parameters) != 2 || next.parameters["us-east-1/tide/other"] == nil || next.parameters["us-east-1/tide/former"] == nil {
		t.Errorf("parameters: %v", next.parameters)
	}
	if text := output.String(); strings.Count(text, "\n") != 1 || !strings.Contains(text, `the change to the parameter "/tide/key" in us-east-1: the stack "harbor" creates it again`) {
		t.Errorf("log: %s", text)
	}
}

func TestRequestsDoNotWaitForAnEmulatorThatIsAway(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "support")
	account := newTideAccount(t)
	routes, call := account.start(directory)
	call("TCSIMOPERATOR", "ssm", "us-east-1", "PutParameter", map[string]any{"Name": "/tide/key", "Type": "String", "Value": "spring-tide"})
	routes.Close()
	next := newTideAccount(t)
	next.refuse["PutParameter"] = "InternalErrorException" // while it starts
	address := next.server.Listener.Addr().String()
	next.server.Close()
	_, call = next.start(directory)
	began := time.Now()
	for range 5 {
		if code := call("TCSIMOPERATOR", "ssm", "us-east-1", "GetParameter", map[string]any{"Name": "/tide/key"}); code != http.StatusBadGateway {
			t.Errorf("HTTP %d without an emulator", code)
		}
	}
	if took := time.Since(began); took > 2*settingRetry {
		t.Errorf("five requests took %s", took)
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(next)
	_ = server.Listener.Close()
	server.Listener = listener
	server.StartTLS()
	t.Cleanup(server.Close)
	eventually(t, "the first answer", func() bool { return next.count("PutParameter") != 0 })
	next.mu.Lock()
	delete(next.refuse, "PutParameter")
	next.mu.Unlock()
	if code := call("TCSIMOPERATOR", "ssm", "us-east-1", "GetParameter", map[string]any{"Name": "/tide/key"}); code != http.StatusOK {
		t.Errorf("HTTP %d after the emulator has started", code)
	}
}

// The stack of a layer version that no archive covers asks the public layers.
func TestSupportSuppliesPublicLayers(t *testing.T) {
	support, err := OpenSupport(filepath.Join(t.TempDir(), "support"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(support.Close)
	f := newFakeEmulator(t)
	routes := &ServiceRoutes{external: map[string]bool{"cloudformation": true, "sts": true}, browser: true, roles: &emulatorRoleGrants{},
		emulator: &localEmulator{host: f.server.Listener.Addr().String(), key: "EmulatorOperator", secret: "operator-secret", transport: f.server.Client().Transport.(*http.Transport).Clone()}}
	if err := routes.UseSupport(support); err != nil {
		t.Fatal(err)
	}
	if err := routes.ConfigureProvisioning(provision.Types, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(routes.Close)
	for layer, want := range map[string]string{
		"017000801446:layer:AWSLambdaPowertoolsPythonV3-python313-x86_64:1": "the simulator cannot prepare this layer version, only ",
		"017000801446:layer:Tools:46":                                       "the simulator cannot prepare this layer version. Supply",
	} {
		w := operatorCall(t, routes, createStack(testTemplate(`"Fn":{"Type":"AWS::Lambda::Function","Properties":{"Layers":["arn:aws:lambda:us-east-1:`+layer+`"]}}`)))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) || f.called("CreateStack") != 0 {
			t.Errorf("%s: %d %s", layer, w.Code, w.Body)
		}
	}
}

func TestSupportDirectoryIsPrivateAndReadable(t *testing.T) {
	if _, err := OpenSupport("support"); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Error(err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSupport(file); err == nil {
		t.Error("a file was accepted")
	}
	open := t.TempDir()
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSupport(open); err == nil || !strings.Contains(err.Error(), "only its owner") {
		t.Error(err)
	}
	for name, damage := range map[string]func(directory, setting string) error{
		"a damaged settings.key": func(directory, _ string) error {
			return os.WriteFile(filepath.Join(directory, settingKeyFile), []byte("short"), 0o600)
		},
		"does not open":  func(directory, _ string) error { return os.Remove(filepath.Join(directory, settingKeyFile)) },
		"does not open:": func(_, setting string) error { return os.WriteFile(setting, []byte("text"), 0o600) },
		"or delete": func(_, setting string) error {
			return os.Rename(setting, filepath.Join(filepath.Dir(setting), strings.Repeat("0", 64)+settingSuffix))
		},
	} {
		directory := filepath.Join(t.TempDir(), "support")
		account := newTideAccount(t)
		routes, call := account.start(directory)
		call("TCSIMOPERATOR", "shield", "us-east-1", "CreateSubscription", nil)
		routes.Close()
		settings, err := filepath.Glob(filepath.Join(directory, "settings", "*"+settingSuffix))
		if err != nil || len(settings) != 1 {
			t.Fatal(settings, err)
		}
		if err := damage(directory, settings[0]); err != nil {
			t.Fatal(err)
		}
		support, err := OpenSupport(directory)
		if err == nil {
			err = (&ServiceRoutes{emulator: routes.emulator, others: true}).UseSupport(support)
			support.Close()
		}
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	support, err := OpenSupport(filepath.Join(t.TempDir(), "support"))
	if err != nil {
		t.Fatal(err)
	}
	defer support.Close()
	var none *ServiceRoutes
	if err := none.UseSupport(support); err == nil || !strings.Contains(err.Error(), "--aws-emulator-dir") {
		t.Error(err)
	}
}

func TestAnImageBuildEndsWithTheSimulator(t *testing.T) {
	engine := filepath.Join(t.TempDir(), "engine")
	// The program that the engine starts keeps the output open.
	if err := os.WriteFile(engine, []byte("#!/bin/sh\n[ \"$1\" = build ] || exit 1\nsleep 60 &\nwait\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer stop()
	began := time.Now()
	_, err := (&Support{}).BuildImages(ctx, io.Discard)(engine, buildImageTarget)
	if took := time.Since(began); !errors.Is(err, context.DeadlineExceeded) || took > 30*time.Second {
		t.Errorf("%v after %s", err, took)
	}
}

func TestAnImageIsReadyLater(t *testing.T) {
	engine := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(engine, []byte("#!/bin/sh\necho "+fakeImageID+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	results := make(chan error)
	image := prepareLater(engine, buildImageTarget, func(string, string) (string, error) { return "tide", <-results })
	ctx, leave := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer leave()
	if _, err := image.wait(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("before the end of the build: %v", err)
	}
	first := image.start()
	results <- errors.New("no space left")
	if <-first.done; first.err == nil {
		t.Error("a failed build is ready")
	}
	go func() { results <- nil }()
	for range 2 { // The next container builds again, and the one after it does not.
		if id, err := image.wait(t.Context()); err != nil || id != fakeImageID {
			t.Errorf("%s %v", id, err)
		}
	}
}

func TestSupportBuildsAnImageOnce(t *testing.T) {
	directory := t.TempDir()
	engine := filepath.Join(directory, "engine")
	script := `#!/bin/sh
cd '` + directory + `'
case "$1" in
image) [ -e "built-$(echo "$5" | tr / _)" ] && echo ` + fakeImageID + ` && exit; exit 1 ;;
build) echo "$*" >> calls; cat > dockerfile; [ -e broken ] && echo "no space left" >&2 && exit 1; : > "built-$(echo "$5" | tr / _)" ;;
esac
`
	if err := os.WriteFile(engine, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var support *Support
	var progress bytes.Buffer
	build := support.BuildImages(t.Context(), &progress)
	routed := &ServiceRoutes{external: map[string]bool{"codebuild": false, "ecr": true}, emulator: &localEmulator{}, roles: &emulatorRoleGrants{}, provisioner: &stackProvisioner{types: []string{"AWS::Lambda::Function"}}}
	broken := filepath.Join(directory, "broken")
	if err := os.WriteFile(broken, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewContainerBuilds(BuildOptions{Engine: engine, Build: build}, routed); err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("a failed build: %v", err)
	}
	if _, err := NewFunctionContainers(FunctionOptions{Engine: engine, Build: build}, routed); err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Errorf("a failed build: %v", err)
	}
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		builds, err := NewContainerBuilds(BuildOptions{Engine: engine, Build: build}, routed)
		if err != nil {
			t.Fatal(err)
		}
		known, _ := builds.image(t.Context(), "aws/codebuild/standard:7.0")
		linux, _ := builds.image(t.Context(), "aws/codebuild/amazonlinux2-x86_64-standard:5.0")
		if other, _ := builds.image(t.Context(), "other/image:1"); linux != fakeImageID || known != fakeImageID || other != "" {
			t.Errorf("images: %v", builds.images)
		}
	}
	calls, _ := os.ReadFile(filepath.Join(directory, "calls"))
	sent, _ := os.ReadFile(filepath.Join(directory, "dockerfile"))
	lines := strings.Split(strings.TrimSpace(string(calls)), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[2], "build --target build --tag tenkacloud-simulator/aws-build:") || !strings.HasPrefix(lines[3], "build --target build-amazonlinux --tag tenkacloud-simulator/aws-build-amazonlinux:") || !strings.HasSuffix(lines[2], " -") || !bytes.Equal(sent, supportImages) {
		t.Errorf("engine calls: %q", lines)
	}
	if strings.Count(progress.String(), "Building the container image") != 4 {
		t.Errorf("progress: %s", progress.String())
	}
	for _, target := range append(slices.Collect(maps.Values(buildImageTargets)), agentImageTarget) {
		if !bytes.Contains(supportImages, []byte(" AS "+target+"\n")) {
			t.Errorf("the Dockerfile has no target %s", target)
		}
	}
	stages := map[string]bool{} // an earlier stage has an image that cannot change
	for line := range strings.Lines(string(supportImages)) {
		words := strings.Fields(line)
		if len(words) < 2 || words[0] != "FROM" {
			continue
		}
		if !strings.Contains(words[1], "@sha256:") && !stages[words[1]] {
			t.Errorf("the image can change: %s", line)
		}
		stages[words[len(words)-1]] = true
	}
}

// entraRun writes what entra-graph serve writes.
func entraRun(t *testing.T, directory, answer string) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, answer+" "+r.Host+" "+r.URL.RequestURI())
	}))
	t.Cleanup(server.Close)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "endpoint"), []byte(server.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return server
}

func TestEntraDirectoryFollowsEachRun(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "entra")
	routes := provisioningRoutes(t, newFakeEmulator(t))
	routes.federation = true
	if err := routes.SelectFunctionHosts([]string{"login.microsoftonline.com=direct"}, ""); err != nil {
		t.Fatal(err)
	}
	if err := routes.UseEntraDirectory(directory, false); err != nil {
		t.Fatal(err)
	}
	if authorities := routes.entra.authorities(); !slices.Equal(authorities, []string{filepath.Join(directory, "ca.pem")}) {
		t.Errorf("metadata CAs: %v", authorities)
	}
	if host := routes.provisioner.hosts["login.microsoftonline.com"]; host.transport == hostTransport(routes.entra) {
		t.Error("the operator's host was replaced")
	}
	graph := routes.provisioner.hosts["graph.microsoft.com"]
	send := func() functionReply {
		request := functionRequest{Method: http.MethodGet, URL: "https://graph.microsoft.com/v1.0/users?$top=1"}
		target := httptest.NewRequest(http.MethodGet, request.URL, nil).URL
		return graph.send(t.Context(), request, target)
	}
	if reply := send(); reply.Status != 0 || !strings.Contains(reply.Detail, "the local Entra directory is not running") {
		t.Errorf("without Entra: %+v", reply)
	}
	builds := &ContainerBuilds{routes: routes, hosts: map[string]buildHostTarget{"graph.microsoft.com": {address: "graph.microsoft.com"}}}
	proxy, err := builds.hostProxy()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		server := entraRun(t, directory, name)
		want := name + " " + server.Listener.Addr().String() + " /v1.0/users?$top=1"
		if reply := send(); reply.Status != http.StatusOK || string(reply.Body) != want {
			t.Errorf("function: %+v, want %s", reply, want)
		}
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://graph.microsoft.com/v1.0/users?$top=1", nil))
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("build: %d %s, want %s", w.Code, w.Body, want)
		}
	}
	// The address must be on this machine.
	if err := os.WriteFile(filepath.Join(directory, "endpoint"), []byte("https://graph.microsoft.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if reply := send(); reply.Status != 0 || !strings.Contains(reply.Detail, "no address on 127.0.0.1") {
		t.Errorf("another address: %+v", reply)
	}
	graph.transport.CloseIdleConnections()
}

func TestABrowserLearnsOnlyAValidPinOfTheEntraDirectory(t *testing.T) {
	parent := t.TempDir()
	directory := filepath.Join(parent, "entra")
	routes := &ServiceRoutes{}
	if none := routes.EntraSignIn(); none != (EntraSignIn{}) {
		t.Errorf("without a directory: %+v", none)
	}
	routes.UseNeighbours(parent)
	entraRun(t, directory, "tide")
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(directory, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("graph-id", "tide")
	pin := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	ca, err := os.ReadFile(filepath.Join(directory, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if nobody := routes.EntraSignIn(); nobody != (EntraSignIn{}) {
		t.Errorf("a directory that signs nobody in: %+v", nobody)
	}
	for record, want := range map[string]EntraSignIn{
		`{"tlsPin":"` + pin + `"}`:                      {pin, string(ca)},
		`{"tlsPin":"` + pin[:9] + `\n` + pin[9:] + `"}`: {pin, string(ca)},
		`{"tlsPin":"` + pin + `,` + pin + `"}`:          {},
		`{"tlsPin":"dGlkZQ=="}`:                         {},
		`{"tlsPin":7}`:                                  {},
		`{}`:                                            {},
	} {
		if write("saml.json", record); routes.EntraSignIn() != want {
			t.Errorf("%s: %+v", record, routes.EntraSignIn())
		}
	}
	write("saml.json", `{"tlsPin":"`+pin+`"}`)
	write("ca.pem", "tide")
	if broken := routes.EntraSignIn(); broken != (EntraSignIn{}) {
		t.Errorf("a file that is no CA: %+v", broken)
	}
}

func TestEntraDirectoryOptions(t *testing.T) {
	routes := provisioningRoutes(t, newFakeEmulator(t))
	if err := routes.UseEntraDirectory("entra", true); err == nil || !strings.Contains(err.Error(), "absolute path") {
		t.Error(err)
	}
	var none *ServiceRoutes
	for _, builds := range []bool{false, true} {
		if err := none.UseEntraDirectory("/entra", builds); err == nil || !strings.Contains(err.Error(), "requires --aws-emulator-dir") {
			t.Error(err)
		}
	}
	if err := (&ServiceRoutes{}).UseEntraDirectory("/entra", false); err == nil || !strings.Contains(err.Error(), "requires container builds or a policy") {
		t.Error(err)
	}
	engine, _ := fakeEngine(t, "exit 1")
	routed := &ServiceRoutes{external: map[string]bool{"codebuild": false}, emulator: &localEmulator{}, roles: &emulatorRoleGrants{}}
	if err := routed.UseEntraDirectory("/entra", true); err != nil {
		t.Fatal(err)
	}
	builds, err := NewContainerBuilds(BuildOptions{Engine: engine, Images: []string{"a=weather:1"}, Hosts: []string{"graph.microsoft.com=https://127.0.0.1:9000,/ca.pem"}}, routed)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]buildHostTarget{"graph.microsoft.com": {"127.0.0.1:9000", "/ca.pem"}, "login.microsoftonline.com": {"login.microsoftonline.com", ""}}; !maps.Equal(builds.hosts, want) {
		t.Errorf("hosts: %v", builds.hosts)
	}
}
