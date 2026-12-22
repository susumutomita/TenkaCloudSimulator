package aws

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

// importDesk is an emulator that runs one user import job.
type importDesk struct {
	pools emulatorPools
	calls []string
	file  string
	// The answers of a test.
	exists  bool                                     // whether the role exists
	trust   string                                   // its trust policy
	purpose string                                   // its description
	policy  string                                   // its permissions, if it has any
	inline  []string                                 // its other inline policies
	managed string                                   // its attached policies, as XML
	extra   string                                   // more fields of the role, as XML
	address func(host string) string                 // where the file goes; empty for the emulator itself
	fails   string                                   // operation that fails, or "gone" for a deleted pool
	lost    string                                   // operation that gets no answer
	states  []string                                 // the job's answers in order; the last one stays
	asked   func(operation string, seen *importDesk) // runs before an answer
}

func openImportDesk(t *testing.T) *importDesk {
	t.Helper()
	d := &importDesk{states: []string{`"Status":"Pending"`, `"Status":"InProgress"`, `"Status":"Succeeded","ImportedUsers":1`}}
	reply := func(w http.ResponseWriter, action, result string) {
		_, _ = io.WriteString(w, "<"+action+"Response><"+action+"Result>"+result+"</"+action+"Result></"+action+"Response>")
	}
	var emulator *localEmulator
	emulator = signInEmulator(t, func(w http.ResponseWriter, r *http.Request, target, body string) {
		form, _ := url.ParseQuery(body)
		operation := target
		if r.Method == http.MethodPut {
			operation = "upload"
		} else if operation == "" {
			operation = form.Get("Action")
		}
		d.calls = append(d.calls, operation)
		if d.asked != nil {
			d.asked(operation, d)
		}
		if operation == d.lost {
			panic(http.ErrAbortHandler)
		}
		if d.fails == "gone" && strings.HasSuffix(operation, "UserImportJob") && operation != "CreateUserImportJob" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"ResourceNotFoundException"}`)
			return
		}
		if operation == d.fails {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"LimitExceededException"}`)
			return
		}
		switch operation {
		case "CreateRole":
			if form.Get("RoleName") != importRole || !strings.Contains(form.Get("AssumeRolePolicyDocument"), "cognito-idp.amazonaws.com") {
				t.Errorf("role %v", form)
			}
			if d.exists {
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, "<ErrorResponse><Error><Code>EntityAlreadyExists</Code></Error></ErrorResponse>")
				return
			}
			d.trust, d.purpose = form.Get("AssumeRolePolicyDocument"), form.Get("Description")
			reply(w, operation, "")
		case "PutRolePolicy":
			if form.Get("RoleName") != importRole || !json.Valid([]byte(form.Get("PolicyDocument"))) {
				t.Errorf("policy %v", form)
			}
			d.policy = form.Get("PolicyDocument")
			reply(w, operation, "")
		case "GetRole":
			reply(w, operation, "<Role><Arn>arn:aws:iam::000000000000:role/"+form.Get("RoleName")+"</Arn><AssumeRolePolicyDocument>"+url.PathEscape(d.trust)+"</AssumeRolePolicyDocument><Description>"+d.purpose+"</Description>"+d.extra+"</Role>")
		case "ListRolePolicies":
			names := slices.Clone(d.inline)
			if d.policy != "" {
				names = append(names, importRights)
				slices.Sort(names)
			}
			list := "<PolicyNames/>"
			if len(names) != 0 {
				list = "<PolicyNames><member>" + strings.Join(names, "</member><member>") + "</member></PolicyNames>"
			}
			reply(w, operation, list+"<IsTruncated>false</IsTruncated>")
		case "ListAttachedRolePolicies":
			reply(w, operation, "<AttachedPolicies>"+d.managed+"</AttachedPolicies><IsTruncated>false</IsTruncated>")
		case "GetRolePolicy":
			reply(w, operation, "<PolicyDocument>"+url.PathEscape(d.policy)+"</PolicyDocument>")
		case "CreateUserImportJob":
			if !strings.Contains(body, `"UserPoolId":"us-east-1_Archive"`) || !strings.Contains(body, `role/`+importRole+`"`) {
				t.Errorf("job %s", body)
			}
			address := "https://" + emulator.host
			if d.address != nil {
				address = d.address(emulator.host)
			}
			_, _ = io.WriteString(w, `{"UserImportJob":{"JobId":"import-1","PreSignedUrl":"`+address+`/imports/import-1.csv?X-Amz-Signature=s"}}`)
		case "upload":
			if r.URL.RequestURI() != "/imports/import-1.csv?X-Amz-Signature=s" || r.Header.Get("X-Amz-Server-Side-Encryption") != "aws:kms" || r.Header.Get("Authorization") != "" {
				t.Errorf("upload %s %v", r.URL, r.Header)
			}
			d.file = body
		case "StartUserImportJob", "StopUserImportJob", "DescribeUserImportJob":
			if !strings.Contains(body, `"JobId":"import-1"`) || !strings.Contains(body, `"UserPoolId":"us-east-1_Archive"`) {
				t.Errorf("%s %s", operation, body)
			}
			state := d.states[0]
			if operation == "DescribeUserImportJob" && len(d.states) > 1 {
				d.states = d.states[1:]
			}
			_, _ = io.WriteString(w, `{"UserImportJob":{`+state+`}}`)
		default:
			t.Errorf("unexpected operation %s", operation)
		}
	})
	d.pools = emulatorPools{emulator}
	return d
}

func shorten(t *testing.T, wait *time.Duration, to time.Duration) {
	before := *wait
	*wait = to
	t.Cleanup(func() { *wait = before })
}

func (d *importDesk) add(ctx context.Context) (bool, error) {
	return d.pools.Import(ctx, "us-east-1_Archive", []byte("cognito:username\nreader\n"))
}

func TestAnImportWaitsForItsJob(t *testing.T) {
	d := openImportDesk(t)
	if accepted, err := d.add(t.Context()); err != nil || !accepted || d.file != "cognito:username\nreader\n" {
		t.Fatalf("%v %v, file %q", accepted, err, d.file)
	}
	want := []string{"CreateRole", "GetRole", "PutRolePolicy", "CreateUserImportJob", "upload", "StartUserImportJob", "DescribeUserImportJob", "DescribeUserImportJob", "DescribeUserImportJob"}
	if !slices.Equal(d.calls, want) {
		t.Fatalf("calls %v", d.calls)
	}
}

func TestAnImportUsesOnlyItsOwnRole(t *testing.T) {
	const other = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`
	const attached = "<member><PolicyName>Audit</PolicyName><PolicyArn>arn:aws:iam::000000000000:policy/Audit</PolicyArn></member>"
	const boundary = "<PermissionsBoundary><PermissionsBoundaryArn>arn:aws:iam::000000000000:policy/Audit</PermissionsBoundaryArn></PermissionsBoundary>"
	for name, tc := range map[string]struct {
		role             importDesk
		accepted, writes bool
	}{
		"as Tenka made it":                {importDesk{trust: importTrust, purpose: importPurpose, policy: importPolicy}, true, false},
		"in another notation":             {importDesk{trust: strings.NewReplacer("[{", "{", "}]", "}").Replace(importTrust), policy: importPolicy}, true, false},
		"without its rights":              {importDesk{trust: importTrust, purpose: importPurpose}, true, true},
		"of somebody else, without any":   {importDesk{trust: importTrust, purpose: "Imports the staff"}, false, false},
		"without rights or a description": {importDesk{trust: importTrust}, false, false},
		"with other rights":               {importDesk{trust: importTrust, purpose: importPurpose, policy: other}, false, false},
		"with one other policy":           {importDesk{trust: importTrust, purpose: importPurpose, inline: []string{"audit"}}, false, false},
		"with one policy more":            {importDesk{trust: importTrust, purpose: importPurpose, policy: importPolicy, inline: []string{"audit"}}, false, false},
		"with one later policy more":      {importDesk{trust: importTrust, purpose: importPurpose, policy: importPolicy, inline: []string{"network"}}, false, false},
		"with an attached policy":         {importDesk{trust: importTrust, purpose: importPurpose, policy: importPolicy, managed: attached}, false, false},
		"with only an attached policy":    {importDesk{trust: importTrust, purpose: importPurpose, managed: attached}, false, false},
		"with a boundary":                 {importDesk{trust: importTrust, purpose: importPurpose, policy: importPolicy, extra: boundary}, false, false},
		"with another trust":              {importDesk{trust: other, purpose: importPurpose, policy: importPolicy}, false, false},
		"with a damaged trust":            {importDesk{trust: "%zz", purpose: importPurpose, policy: importPolicy}, false, false},
	} {
		d := openImportDesk(t)
		d.exists, d.trust, d.purpose, d.policy, d.inline, d.managed, d.extra = true, tc.role.trust, tc.role.purpose, tc.role.policy, tc.role.inline, tc.role.managed, tc.role.extra
		added, err := d.add(t.Context())
		if added != tc.accepted || (err == nil) != tc.accepted || slices.Contains(d.calls, "PutRolePolicy") != tc.writes || slices.Contains(d.calls, "CreateUserImportJob") != tc.accepted {
			t.Errorf("%s: %v %v, calls %v", name, added, err, d.calls)
		}
		if err != nil && (!strings.Contains(err.Error(), importRole) || strings.Contains(err.Error(), "elete")) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Whatever ends the wait, the last state of the job says what became of the
// user.
func TestAnImportReportsWhatBecameOfTheUser(t *testing.T) {
	outcome := func(added bool, err error) string {
		var failure cognitoidp.OwnerFailure
		var uncertain cognitoidp.UncertainImport
		switch {
		case added && err == nil:
			return "added"
		case added || errors.As(err, &uncertain):
			return "uncertain"
		case errors.As(err, &failure):
			return failure.Code
		case err != nil:
			return "failed"
		}
		return "refused"
	}
	for state, want := range map[string]string{
		`"Status":"Succeeded","FailedUsers":1`:                    "refused",
		`"Status":"Failed","FailedUsers":1`:                       "refused",
		`"Status":"Succeeded"`:                                    "refused",
		`"Status":"Succeeded","SkippedUsers":1`:                   "UsernameExistsException",
		`"Status":"Stopped","SkippedUsers":1`:                     "UsernameExistsException",
		`"Status":"Succeeded","ImportedUsers":1`:                  "added",
		`"Status":"Failed","ImportedUsers":1`:                     "added",
		`"Status":"Stopped","ImportedUsers":1`:                    "added",
		`"Status":"Succeeded","ImportedUsers":2`:                  "failed",
		`"Status":"Succeeded","ImportedUsers":1,"FailedUsers":1`:  "failed",
		`"Status":"Succeeded","ImportedUsers":1,"SkippedUsers":1`: "failed",
		`"Status":"Expired"`:                                      "failed",
		`"Status":"Stopped"`:                                      "failed",
	} {
		// A state that is not terminal precedes each one.
		before := []string{`"Status":"Created"`, `"Status":"Pending"`, `"Status":"InProgress","ImportedUsers":1`, `"Status":"Stopping"`}
		d := openImportDesk(t)
		d.states = append(slices.Clone(before), state)
		if got := outcome(d.add(t.Context())); got != want || len(d.states) != 1 {
			t.Errorf("%s: %s", state, got)
		}
		d = openImportDesk(t)
		d.states = append(slices.Clone(before[1:]), state)
		if got := outcome(d.pools.EndImport(t.Context(), "us-east-1_Archive", "import-1")); got != want || len(d.states) != 1 || d.calls[0] != "StopUserImportJob" {
			t.Errorf("after a stop, %s: %s", state, got)
		}
		// The browser leaves during the wait.
		d = openImportDesk(t)
		ctx, leave := context.WithCancel(t.Context())
		d.states = []string{`"Status":"InProgress"`}
		d.asked = func(operation string, seen *importDesk) {
			switch operation {
			case "DescribeUserImportJob":
				leave()
			case "StopUserImportJob":
				seen.states = []string{state}
			}
		}
		if got := outcome(d.add(ctx)); got != want {
			t.Errorf("after the browser left, %s: %s", state, got)
		}
	}
}

func TestAnImportEndsWithItsFailure(t *testing.T) {
	for operation, stopped := range map[string]bool{
		"CreateRole": false, "PutRolePolicy": false, "GetRole": false, "CreateUserImportJob": false, "upload": false,
		"StartUserImportJob": false, "DescribeUserImportJob": true,
	} {
		d := openImportDesk(t)
		d.fails = operation
		accepted, err := d.add(t.Context())
		var uncertain cognitoidp.UncertainImport
		if err == nil || accepted || slices.Contains(d.calls, "StopUserImportJob") != stopped || errors.As(err, &uncertain) != stopped {
			t.Errorf("%s: %v %v, calls %v", operation, accepted, err, d.calls)
		}
		if last := len(d.calls) - 1; !stopped && d.calls[last] != operation {
			t.Errorf("%s: went on with %v", operation, d.calls)
		}
	}
	for _, unreadable := range []string{"ListRolePolicies", "ListAttachedRolePolicies", "GetRolePolicy"} {
		d := openImportDesk(t)
		d.exists, d.trust, d.purpose, d.policy, d.fails = true, importTrust, importPurpose, importPolicy, unreadable
		if _, err := d.add(t.Context()); err == nil || slices.Contains(d.calls, "PutRolePolicy") || slices.Contains(d.calls, "CreateUserImportJob") {
			t.Errorf("%s: used a role that it cannot read: %v", unreadable, d.calls)
		}
	}
}

// Without an answer to the start, only the state of the job says whether it runs.
func TestAnImportWithoutAnAnswerIsEnded(t *testing.T) {
	for name, tc := range map[string]struct {
		state, fails string
		want         string
	}{
		"it never started":              {`"Status":"Created"`, "", "ended as Created"},
		"it never started or stopped":   {`"Status":"Created"`, "StopUserImportJob", "ended as Created"},
		"it ran":                        {`"Status":"Succeeded","ImportedUsers":1`, "StopUserImportJob", ""},
		"its pool is gone with the job": {"", "gone", "ResourceNotFoundException"},
	} {
		d := openImportDesk(t)
		d.states, d.lost, d.fails = []string{tc.state}, "StartUserImportJob", tc.fails
		added, err := d.add(t.Context())
		var uncertain cognitoidp.UncertainImport
		if added != (tc.want == "") || errors.As(err, &uncertain) || err != nil && !strings.Contains(err.Error(), tc.want) || err == nil && tc.want != "" {
			t.Errorf("%s: %v %v, calls %v", name, added, err, d.calls)
		}
	}
	// A start that waits for another sign-in was never sent.
	shorten(t, &importWait, 100*time.Millisecond)
	d := openImportDesk(t)
	var release func()
	d.asked = func(operation string, _ *importDesk) {
		if operation == "upload" {
			var err error
			if _, release, err = d.pools.Reserve(t.Context()); err != nil {
				t.Error(err)
			}
		}
	}
	added, err := d.add(t.Context())
	release()
	if added || !errors.Is(err, cognitoidp.ErrPoolsReserved) || slices.Contains(d.calls, "StopUserImportJob") {
		t.Errorf("%v %v, calls %v", added, err, d.calls)
	}
}

// A start whose answer nobody awaits could run the job after its stop.
func TestAnImportAwaitsTheAnswerToItsStart(t *testing.T) {
	d := openImportDesk(t)
	d.states = []string{`"Status":"Succeeded","ImportedUsers":1`}
	ctx, leave := context.WithCancel(t.Context())
	d.asked = func(operation string, seen *importDesk) {
		if operation == "StartUserImportJob" {
			leave()
			time.Sleep(100 * time.Millisecond)
			if last := seen.calls[len(seen.calls)-1]; last != operation {
				t.Errorf("%s was sent before the start had its answer", last)
			}
		}
	}
	if added, err := d.add(ctx); !added || err != nil {
		t.Errorf("%v %v, calls %v", added, err, d.calls)
	}
}

func TestAnImportStopsWhenNobodyWaits(t *testing.T) {
	d := openImportDesk(t)
	d.states = []string{`"Status":"InProgress"`}
	ctx, leave := context.WithTimeout(t.Context(), 20*time.Second)
	defer leave()
	d.asked = func(operation string, seen *importDesk) {
		switch operation {
		case "DescribeUserImportJob":
			leave()
		case "StopUserImportJob":
			seen.states = []string{`"Status":"Stopping"`, `"Status":"Stopped"`}
		}
	}
	accepted, err := d.add(ctx)
	var uncertain cognitoidp.UncertainImport
	if errors.As(err, &uncertain) || !errors.Is(err, context.Canceled) || accepted {
		t.Fatalf("%v %v", accepted, err)
	}
	// The job has ended before the caller looks for its user.
	if tail := d.calls[len(d.calls)-3:]; !slices.Equal(tail, []string{"StopUserImportJob", "DescribeUserImportJob", "DescribeUserImportJob"}) {
		t.Fatalf("calls %v", d.calls)
	}
}

func TestAnImportSendsUsersOnlyToTheEmulator(t *testing.T) {
	others := 0
	other := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { others++ })
	secure, plain := httptest.NewTLSServer(other), httptest.NewServer(other)
	defer secure.Close()
	defer plain.Close()
	for name, address := range map[string]func(host string) string{
		"another host":     func(string) string { return secure.URL },
		"another protocol": func(string) string { return plain.URL },
		"credentials":      func(host string) string { return "https://a:b@" + host },
		"no address":       func(string) string { return "%zz" },
	} {
		d := openImportDesk(t)
		d.address = address
		if accepted, err := d.add(t.Context()); err == nil || accepted || slices.Contains(d.calls, "upload") {
			t.Errorf("%s: %v %v, calls %v", name, accepted, err, d.calls)
		}
	}
	if others != 0 {
		t.Error("another server received the file")
	}
	// The same address without TLS is not the emulator either.
	d := openImportDesk(t)
	d.pools.emulator.host = plain.Listener.Addr().String()
	if err := d.pools.upload(t.Context(), plain.URL, nil); err == nil || others != 0 {
		t.Errorf("sent a file without TLS: %v", err)
	}
}
