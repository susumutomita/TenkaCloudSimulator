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
	policy  string                                   // its permissions, if it has any
	address func(host string) string                 // where the file goes; empty for the emulator itself
	fails   string                                   // operation that fails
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
			d.trust = form.Get("AssumeRolePolicyDocument")
			reply(w, operation, "")
		case "PutRolePolicy":
			if form.Get("RoleName") != importRole || !json.Valid([]byte(form.Get("PolicyDocument"))) {
				t.Errorf("policy %v", form)
			}
			d.policy = form.Get("PolicyDocument")
			reply(w, operation, "")
		case "GetRole":
			reply(w, operation, "<Role><Arn>arn:aws:iam::000000000000:role/"+form.Get("RoleName")+"</Arn><AssumeRolePolicyDocument>"+url.PathEscape(d.trust)+"</AssumeRolePolicyDocument></Role>")
		case "GetRolePolicy":
			if d.policy == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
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
	for name, tc := range map[string]struct {
		trust, policy    string
		accepted, writes bool
	}{
		"as Tenka made it":     {importTrust, importPolicy, true, false},
		"in another notation":  {strings.NewReplacer("[{", "{", "}]", "}").Replace(importTrust), importPolicy, true, false},
		"unfinished":           {importTrust, "", true, true},
		"with other rights":    {importTrust, other, false, false},
		"with another trust":   {other, importPolicy, false, false},
		"with a damaged trust": {"%zz", importPolicy, false, false},
	} {
		d := openImportDesk(t)
		d.exists, d.trust, d.policy = true, tc.trust, tc.policy
		accepted, err := d.add(t.Context())
		if accepted != tc.accepted || (err == nil) != tc.accepted || slices.Contains(d.calls, "PutRolePolicy") != tc.writes || slices.Contains(d.calls, "CreateUserImportJob") != tc.accepted {
			t.Errorf("%s: %v %v, calls %v", name, accepted, err, d.calls)
		}
	}
}

func TestAnImportReportsWhatBecameOfTheUser(t *testing.T) {
	for state, want := range map[string]string{
		`"Status":"Succeeded","FailedUsers":1`:                    "refused",
		`"Status":"Failed","FailedUsers":1`:                       "refused",
		`"Status":"Succeeded"`:                                    "refused",
		`"Status":"Succeeded","SkippedUsers":1`:                   "exists",
		`"Status":"Succeeded","ImportedUsers":1`:                  "accepted",
		`"Status":"Failed","ImportedUsers":1`:                     "uncertain",
		`"Status":"Succeeded","ImportedUsers":2`:                  "uncertain",
		`"Status":"Succeeded","ImportedUsers":1,"FailedUsers":1`:  "uncertain",
		`"Status":"Succeeded","ImportedUsers":1,"SkippedUsers":1`: "uncertain",
		`"Status":"Expired"`:                                      "uncertain",
		`"Status":"Stopped"`:                                      "uncertain",
	} {
		d := openImportDesk(t)
		// A state that is not terminal precedes each one.
		d.states = []string{`"Status":"Created"`, `"Status":"Pending"`, `"Status":"InProgress","ImportedUsers":1`, `"Status":"Stopping"`, state}
		accepted, err := d.add(t.Context())
		got := "refused"
		var failure cognitoidp.OwnerFailure
		var uncertain cognitoidp.UncertainImport
		switch {
		case accepted:
			got = "accepted"
		case errors.As(err, &uncertain):
			got = "uncertain"
		case errors.As(err, &failure):
			got = "exists"
		case err != nil:
			got = err.Error()
		}
		if got != want || len(d.states) != 1 {
			t.Errorf("%s: %s", state, got)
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
	d := openImportDesk(t)
	d.exists, d.trust, d.fails = true, importTrust, "GetRolePolicy"
	if _, err := d.add(t.Context()); err == nil || slices.Contains(d.calls, "PutRolePolicy") {
		t.Errorf("an unreadable policy was replaced: %v", d.calls)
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
	if !errors.As(err, &uncertain) || !errors.Is(err, context.Canceled) || accepted {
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
