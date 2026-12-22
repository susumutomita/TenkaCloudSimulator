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
	role    int                                      // status of CreateRole
	address func(host string) string                 // where the file goes; empty for the emulator itself
	fails   string                                   // operation that fails
	states  []string                                 // the job's answers in order; the last one stays
	asked   func(operation string, seen *importDesk) // runs before an answer
}

func openImportDesk(t *testing.T) *importDesk {
	t.Helper()
	d := &importDesk{role: http.StatusOK, states: []string{`"Status":"Pending"`, `"Status":"InProgress"`, `"Status":"Succeeded","ImportedUsers":1`}}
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
			w.WriteHeader(d.role)
			reply(w, operation, "")
		case "PutRolePolicy":
			if form.Get("RoleName") != importRole || !json.Valid([]byte(form.Get("PolicyDocument"))) {
				t.Errorf("policy %v", form)
			}
			reply(w, operation, "")
		case "GetRole":
			reply(w, operation, "<Role><Arn>arn:aws:iam::000000000000:role/"+form.Get("RoleName")+"</Arn></Role>")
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
	for _, status := range []int{http.StatusOK, http.StatusConflict} {
		d := openImportDesk(t)
		d.role = status
		if accepted, err := d.add(t.Context()); err != nil || !accepted || d.file != "cognito:username\nreader\n" {
			t.Fatalf("role status %d: %v %v, file %q", status, accepted, err, d.file)
		}
		want := []string{"CreateRole", "PutRolePolicy", "GetRole", "CreateUserImportJob", "upload", "StartUserImportJob", "DescribeUserImportJob", "DescribeUserImportJob", "DescribeUserImportJob"}
		if !slices.Equal(d.calls, want) {
			t.Fatalf("calls %v", d.calls)
		}
	}
}

func TestAnImportReportsWhatBecameOfTheUser(t *testing.T) {
	for state, exists := range map[string]bool{
		`"Status":"Succeeded","FailedUsers":1`:  false,
		`"Status":"Failed","FailedUsers":1`:     false,
		`"Status":"Expired"`:                    false,
		`"Status":"Succeeded","SkippedUsers":1`: true,
	} {
		d := openImportDesk(t)
		d.states = []string{state}
		accepted, err := d.add(t.Context())
		var failure cognitoidp.OwnerFailure
		if accepted || exists != (errors.As(err, &failure) && failure.Code == "UsernameExistsException") || !exists && err != nil {
			t.Errorf("%s: %v %v", state, accepted, err)
		}
	}
}

func TestAnImportEndsWithItsFailure(t *testing.T) {
	for operation, stopped := range map[string]bool{
		"CreateRole": false, "PutRolePolicy": false, "GetRole": false, "CreateUserImportJob": false, "upload": false,
		"StartUserImportJob": true, "DescribeUserImportJob": true,
	} {
		d := openImportDesk(t)
		d.fails = operation
		accepted, err := d.add(t.Context())
		if err == nil || accepted || slices.Contains(d.calls, "StopUserImportJob") != stopped {
			t.Errorf("%s: %v %v, calls %v", operation, accepted, err, d.calls)
		}
		if last := len(d.calls) - 1; !stopped && d.calls[last] != operation {
			t.Errorf("%s: went on with %v", operation, d.calls)
		}
	}
}

func TestAnImportStopsWhenNobodyWaits(t *testing.T) {
	d := openImportDesk(t)
	d.states = []string{`"Status":"InProgress"`}
	ctx, leave := context.WithTimeout(t.Context(), 20*time.Second)
	defer leave()
	d.asked = func(operation string, seen *importDesk) {
		if operation == "DescribeUserImportJob" && len(seen.calls) > 7 {
			leave()
		}
	}
	if accepted, err := d.add(ctx); !errors.Is(err, context.Canceled) && err == nil || accepted || d.calls[len(d.calls)-1] != "StopUserImportJob" {
		t.Fatalf("%v %v, calls %v", accepted, err, d.calls)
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
