package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cognitoidp"
)

// deskRole is what an emulator says about the import role.
type deskRole struct {
	trust   string   // its trust policy
	purpose string   // its description
	policy  string   // its permissions, if it has any
	inline  []string // its other inline policies
	managed string   // its attached policies, as XML
	extra   string   // more fields of the role, as XML
}

// importDesk is an emulator that runs one user import job.
type importDesk struct {
	pools emulatorPools
	mu    sync.Mutex // guards calls, which has a call as soon as it arrives
	calls []string
	turn  sync.Mutex // one answer at a time reads and changes the rest
	file  string
	// The answers of a test.
	exists  bool   // whether the role exists
	refuses string // another reason why IAM does not create it
	deskRole
	address func(host string) string        // where the file goes; empty for the emulator itself
	fails   string                          // operation that fails, or "gone" for a deleted pool
	created string                          // fields that differ in a new job
	start   func(attempt int) (int, string) // the answers to the starts; status 0 is no answer
	starts  int
	states  []string                                 // the fields that differ in the job's answers, in order; the last ones stay
	asked   func(operation string, seen *importDesk) // runs before an answer
	request *http.Request                            // the one that gets the answer
	edit    *strings.Replacer                        // changes the answers of IAM
}

func openImportDesk(t *testing.T) *importDesk {
	t.Helper()
	shorten(t, &importPause, 5*time.Millisecond)
	d := &importDesk{states: []string{`"Status":"Pending"`, `"Status":"InProgress"`, `"Status":"Succeeded","ImportedUsers":1`}}
	reply := func(w http.ResponseWriter, action, result string) {
		if d.edit != nil {
			result = d.edit.Replace(result)
		}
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
		d.mu.Lock()
		d.calls = append(d.calls, operation)
		d.mu.Unlock()
		// A caller who leaves can ask again before the first answer is complete.
		d.turn.Lock()
		defer d.turn.Unlock()
		if d.request = r; d.asked != nil {
			d.asked(operation, d)
		}
		if operation == "StartUserImportJob" && d.start != nil {
			d.starts++
			status, answer := d.start(d.starts)
			if status == 0 {
				panic(http.ErrAbortHandler)
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, answer)
			return
		}
		if d.fails == "gone" && strings.HasSuffix(operation, "UserImportJob") && operation != "CreateUserImportJob" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"ResourceNotFoundException"}`)
			return
		}
		if operation == d.fails {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"__type":"TooManyRequestsException"}`)
			return
		}
		switch operation {
		case "CreateRole":
			if form.Get("RoleName") != importRole || !strings.Contains(form.Get("AssumeRolePolicyDocument"), "cognito-idp.amazonaws.com") {
				t.Errorf("role %v", form)
			}
			if d.exists || d.refuses != "" {
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, "<ErrorResponse><Error><Code>"+cmp.Or(d.refuses, "EntityAlreadyExists")+"</Code></Error></ErrorResponse>")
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
			reply(w, operation, "<Role><RoleName>"+form.Get("RoleName")+"</RoleName><Arn>arn:aws:iam::000000000000:role/"+form.Get("RoleName")+"</Arn><AssumeRolePolicyDocument>"+url.PathEscape(d.trust)+"</AssumeRolePolicyDocument><Description>"+d.purpose+"</Description>"+d.extra+"</Role>")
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
			reply(w, operation, "<RoleName>"+form.Get("RoleName")+"</RoleName><PolicyName>"+form.Get("PolicyName")+"</PolicyName><PolicyDocument>"+url.PathEscape(d.policy)+"</PolicyDocument>")
		case "CreateUserImportJob":
			if !strings.Contains(body, `"UserPoolId":"us-east-1_Archive"`) || !strings.Contains(body, `role/`+importRole+`"`) {
				t.Errorf("job %s", body)
			}
			address := "https://" + emulator.host
			if d.address != nil {
				address = d.address(emulator.host)
			}
			writeJob(t, w, map[string]any{"PreSignedUrl": address + "/imports/import-1.csv?X-Amz-Signature=s"}, d.created)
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
			writeJob(t, w, map[string]any{"ImportedUsers": 0, "SkippedUsers": 0, "FailedUsers": 0}, state)
		default:
			t.Errorf("unexpected operation %s", operation)
		}
	})
	d.pools = emulatorPools{emulator}
	return d
}

// writeJob describes the import job. The fields of differs replace others.
func writeJob(t *testing.T, w io.Writer, job map[string]any, differs string) {
	job["JobId"], job["UserPoolId"] = "import-1", "us-east-1_Archive"
	if err := json.Unmarshal([]byte("{"+differs+"}"), &job); err != nil {
		t.Errorf("fields %s: %v", differs, err)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"UserImportJob": job})
}

func shorten(t *testing.T, wait *time.Duration, to time.Duration) {
	before := *wait
	*wait = to
	t.Cleanup(func() { *wait = before })
}

// importPatience ends an import whose job never ends.
const importPatience = 10 * time.Second

func (d *importDesk) add(ctx context.Context) (bool, error) {
	ctx, stop := context.WithTimeout(ctx, importPatience)
	defer stop()
	return d.pools.Import(ctx, "us-east-1_Archive", []byte("cognito:username\nreader\n"))
}

func (d *importDesk) end(ctx context.Context) (bool, error) {
	ctx, stop := context.WithTimeout(ctx, importPatience)
	defer stop()
	return d.pools.EndImport(ctx, "us-east-1_Archive", "import-1")
}

func TestAnImportWaitsForItsJob(t *testing.T) {
	d := openImportDesk(t)
	if accepted, err := d.add(t.Context()); err != nil || !accepted || d.file != "cognito:username\nreader\n" {
		t.Fatalf("%v %v, file %q", accepted, err, d.file)
	}
	want := []string{"CreateRole", "GetRole", "ListRolePolicies", "ListAttachedRolePolicies", "PutRolePolicy", "CreateUserImportJob", "upload", "StartUserImportJob", "DescribeUserImportJob", "DescribeUserImportJob", "DescribeUserImportJob"}
	if !slices.Equal(d.calls, want) {
		t.Fatalf("calls %v", d.calls)
	}
}

func TestAnImportUsesOnlyItsOwnRole(t *testing.T) {
	const other = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`
	const attached = "<member><PolicyName>Audit</PolicyName><PolicyArn>arn:aws:iam::000000000000:policy/Audit</PolicyArn></member>"
	const boundary = "<PermissionsBoundary><PermissionsBoundaryArn>arn:aws:iam::000000000000:policy/Audit</PermissionsBoundaryArn></PermissionsBoundary>"
	for name, tc := range map[string]struct {
		role             deskRole
		accepted, writes bool
	}{
		"as Tenka made it":                {deskRole{trust: importTrust, purpose: importPurpose, policy: importPolicy}, true, false},
		"in another notation":             {deskRole{trust: strings.NewReplacer("[{", "{", "}]", "}").Replace(importTrust), policy: importPolicy}, true, false},
		"without its rights":              {deskRole{trust: importTrust, purpose: importPurpose}, true, true},
		"of somebody else, without any":   {deskRole{trust: importTrust, purpose: "Imports the staff"}, false, false},
		"without rights or a description": {deskRole{trust: importTrust}, false, false},
		"with other rights":               {deskRole{trust: importTrust, purpose: importPurpose, policy: other}, false, false},
		"with one other policy":           {deskRole{trust: importTrust, purpose: importPurpose, inline: []string{"audit"}}, false, false},
		"with one policy more":            {deskRole{trust: importTrust, purpose: importPurpose, policy: importPolicy, inline: []string{"audit"}}, false, false},
		"with one later policy more":      {deskRole{trust: importTrust, purpose: importPurpose, policy: importPolicy, inline: []string{"network"}}, false, false},
		"with an attached policy":         {deskRole{trust: importTrust, purpose: importPurpose, policy: importPolicy, managed: attached}, false, false},
		"with only an attached policy":    {deskRole{trust: importTrust, purpose: importPurpose, managed: attached}, false, false},
		"with a boundary":                 {deskRole{trust: importTrust, purpose: importPurpose, policy: importPolicy, extra: boundary}, false, false},
		"with another trust":              {deskRole{trust: other, purpose: importPurpose, policy: importPolicy}, false, false},
		"with a damaged trust":            {deskRole{trust: "%zz", purpose: importPurpose, policy: importPolicy}, false, false},
	} {
		// Somebody can also change the role right after Tenka has created it.
		for _, exists := range []bool{true, false} {
			d := openImportDesk(t)
			d.exists = exists
			d.asked = func(operation string, seen *importDesk) {
				if operation == "GetRole" {
					seen.deskRole = tc.role
				}
			}
			added, err := d.add(t.Context())
			if added != tc.accepted || (err == nil) != tc.accepted || slices.Contains(d.calls, "PutRolePolicy") != tc.writes || slices.Contains(d.calls, "CreateUserImportJob") != tc.accepted {
				t.Errorf("%s, existed %v: %v %v, calls %v", name, exists, added, err, d.calls)
			}
			if err != nil && (!strings.Contains(err.Error(), importRole) || strings.Contains(err.Error(), "elete")) {
				t.Errorf("%s, existed %v: %v", name, exists, err)
			}
		}
	}
}

// An answer that leaves something out can hide a policy of somebody else.
func TestAnImportNeedsACompleteLookAtItsRole(t *testing.T) {
	const more = "<IsTruncated>false</IsTruncated>"
	for name, test := range map[string]struct {
		rights bool // the role has them already
		edit   []string
	}{
		"no role name":               {true, []string{"<Role><RoleName>" + importRole + "</RoleName>", "<Role>"}},
		"another role":               {true, []string{"<Role><RoleName>" + importRole, "<Role><RoleName>x"}},
		"no ARN":                     {true, []string{"<Arn>arn:aws:iam::000000000000:role/" + importRole + "</Arn>", ""}},
		"no trust":                   {false, []string{"<AssumeRolePolicyDocument>" + url.PathEscape(importTrust) + "</AssumeRolePolicyDocument>", ""}},
		"no inline list":             {false, []string{"<PolicyNames/>", ""}},
		"no end of the inline list":  {false, []string{"<PolicyNames/>" + more, "<PolicyNames/>"}},
		"an empty name":              {false, []string{"<PolicyNames/>", "<PolicyNames><member/></PolicyNames>"}},
		"no attached list":           {false, []string{"<AttachedPolicies></AttachedPolicies>", ""}},
		"no end of the other list":   {false, []string{"</AttachedPolicies>" + more, "</AttachedPolicies>"}},
		"an attached one, no ARN":    {false, []string{"<AttachedPolicies>", "<AttachedPolicies><member/>"}},
		"another policy":             {true, []string{"<PolicyName>" + importRights, "<PolicyName>x"}},
		"the policy of another role": {true, []string{"<RoleName>" + importRole + "</RoleName><PolicyName>", "<RoleName>x</RoleName><PolicyName>"}},
		"no document":                {true, []string{"<PolicyDocument>" + url.PathEscape(importPolicy) + "</PolicyDocument>", ""}},
	} {
		d := openImportDesk(t)
		d.exists, d.trust, d.purpose, d.edit = true, importTrust, importPurpose, strings.NewReplacer(test.edit...)
		if test.rights {
			d.policy = importPolicy
		}
		_, err := d.add(t.Context())
		if err == nil || !strings.Contains(err.Error(), "completely") || !strings.Contains(err.Error(), importRole) || slices.Contains(d.calls, "PutRolePolicy") || slices.Contains(d.calls, "CreateUserImportJob") {
			t.Errorf("%s: %v, calls %v", name, err, d.calls)
		}
	}
	// A list that is complete, but longer than this answer.
	for _, list := range []string{"<PolicyNames/>", "</AttachedPolicies>"} {
		d := openImportDesk(t)
		d.exists, d.trust, d.purpose, d.edit = true, importTrust, importPurpose, strings.NewReplacer(list+more, list+"<IsTruncated>true</IsTruncated>")
		if _, err := d.add(t.Context()); err == nil || !strings.Contains(err.Error(), "not as Tenka creates it") || slices.Contains(d.calls, "PutRolePolicy") {
			t.Errorf("more after %s: %v, calls %v", list, err, d.calls)
		}
	}
}

// outcome names what an import reports.
func outcome(added bool, err error) string {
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

// Whatever ends the wait, the last state of the job says what became of the
// user.
func TestAnImportReportsWhatBecameOfTheUser(t *testing.T) {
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
		d.states = append(slices.Clone(before), state)
		if got := outcome(d.end(t.Context())); got != want || len(d.states) != 1 || d.calls[1] != "StopUserImportJob" {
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
	d := openImportDesk(t)
	d.refuses = "LimitExceeded"
	if _, err := d.add(t.Context()); err == nil || !slices.Equal(d.calls, []string{"CreateRole"}) {
		t.Errorf("went on without a role: %v, calls %v", err, d.calls)
	}
	for _, unreadable := range []string{"ListRolePolicies", "ListAttachedRolePolicies", "GetRolePolicy"} {
		d := openImportDesk(t)
		d.exists, d.trust, d.purpose, d.policy, d.fails = true, importTrust, importPurpose, importPolicy, unreadable
		if _, err := d.add(t.Context()); err == nil || slices.Contains(d.calls, "PutRolePolicy") || slices.Contains(d.calls, "CreateUserImportJob") {
			t.Errorf("%s: used a role that it cannot read: %v", unreadable, d.calls)
		}
	}
}

// Only a complete description of the job itself says what became of the user.
// Every other one is read again.
func TestAnImportTrustsOnlyTheDescriptionOfItsJob(t *testing.T) {
	for name, other := range map[string]string{
		"another job":             `"Status":"Succeeded","ImportedUsers":1,"JobId":"import-2"`,
		"a failure of another":    `"Status":"Failed","FailedUsers":1,"JobId":"import-2"`,
		"a job of another pool":   `"Status":"Succeeded","ImportedUsers":1,"UserPoolId":"us-east-1_Other"`,
		"a job without a name":    `"Status":"Failed","JobId":""`,
		"no number of new users":  `"Status":"Succeeded","ImportedUsers":null`,
		"no number of old users":  `"Status":"Succeeded","ImportedUsers":1,"SkippedUsers":null`,
		"no number of bad users":  `"Status":"Succeeded","ImportedUsers":1,"FailedUsers":null`,
		"no state":                `"ImportedUsers":1`,
		"a state without meaning": `"Status":"Done","ImportedUsers":1`,
	} {
		for way, call := range map[string]func(d *importDesk) (bool, error){
			"import": func(d *importDesk) (bool, error) { return d.add(t.Context()) },
			"end":    func(d *importDesk) (bool, error) { return d.end(t.Context()) },
		} {
			d := openImportDesk(t)
			d.states = []string{other, `"Status":"InProgress"`, `"Status":"Succeeded","SkippedUsers":1`}
			if got := outcome(call(d)); got != "UsernameExistsException" || len(d.states) != 1 {
				t.Errorf("%s, %s: %s with the states %q left", way, name, got, d.states)
			}
		}
	}
	for name, created := range map[string]string{"no job": `"JobId":""`, "a job of another pool": `"UserPoolId":"us-east-1_Other"`} {
		d := openImportDesk(t)
		d.created = created
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if got := outcome(d.add(ctx)); got != "failed" || slices.Contains(d.calls, "upload") {
			t.Errorf("%s: %s, calls %v", name, got, d.calls)
		}
	}
}

// Only a refusal that Cognito documents for a start says that the job never
// ran. That treats some safe answers as unclear on purpose.
func TestAnUnclearStartIsSettledByAnotherOne(t *testing.T) {
	for _, code := range []string{"InvalidParameterException", "NotAuthorizedException", "PreconditionNotMetException", "ResourceNotFoundException", "TooManyRequestsException"} {
		d := openImportDesk(t)
		d.start = func(int) (int, string) { return http.StatusBadRequest, `{"__type":"` + code + `"}` }
		if got := outcome(d.add(t.Context())); got != code || d.starts != 1 || d.calls[len(d.calls)-1] != "StartUserImportJob" {
			t.Errorf("%s: %s, calls %v", code, got, d.calls)
		}
	}
	const running = `{"__type":"PreconditionNotMetException"}`
	unclear := map[string]func() (int, string){
		"no answer":         func() (int, string) { return 0, "" },
		"no name":           func() (int, string) { return http.StatusServiceUnavailable, "" },
		"an internal error": func() (int, string) { return http.StatusInternalServerError, `{"__type":"InternalErrorException"}` },
		"another refusal":   func() (int, string) { return http.StatusBadRequest, `{"__type":"LimitExceededException"}` },
	}
	for name, first := range unclear {
		// The first start arrives late: the job has not started when it is read.
		d := openImportDesk(t)
		d.states = []string{`"Status":"Created"`, `"Status":"Created"`, `"Status":"InProgress"`, `"Status":"Succeeded","ImportedUsers":1`}
		d.start = func(attempt int) (int, string) {
			if attempt == 1 {
				return first()
			}
			return http.StatusBadRequest, running
		}
		if got := outcome(d.add(t.Context())); got != "added" || d.starts != 2 || len(d.states) != 1 {
			t.Errorf("%s, then a job that runs: %s after %d starts", name, got, d.starts)
		}
		// The first start got lost: the second one gives the job an end.
		d = openImportDesk(t)
		d.states = []string{`"Status":"Created"`}
		d.start = func(attempt int) (int, string) {
			if attempt == 1 {
				return first()
			}
			d.states = []string{`"Status":"Stopped"`}
			return http.StatusOK, `{}`
		}
		if added, err := d.add(t.Context()); outcome(added, err) == "uncertain" || err == nil || !strings.Contains(err.Error(), "ended as Stopped") || d.starts != 2 {
			t.Errorf("%s, then a start: %v %v after %d starts", name, added, err, d.starts)
		}
	}
	// A pool that is gone has no job any more.
	d := openImportDesk(t)
	d.fails = "gone"
	if got := outcome(d.end(t.Context())); got != "ResourceNotFoundException" {
		t.Errorf("without its pool: %s", got)
	}
	// A job that has not started has no end, whatever the stop answers.
	shorten(t, &importWait, time.Second)
	for name, tc := range map[string]struct {
		start func() (int, string)
		stop  string
	}{
		"no start has an answer": {unclear["no answer"], ""},
		"nor has the stop":       {unclear["no name"], "StopUserImportJob"},
	} {
		d := openImportDesk(t)
		d.states, d.fails = []string{`"Status":"Created"`}, tc.stop
		d.start = func(int) (int, string) { return tc.start() }
		if got := outcome(d.add(t.Context())); got != "uncertain" || d.starts != 2 {
			t.Errorf("%s: %s after %d starts", name, got, d.starts)
		}
	}
}

// A start that waits for another sign-in was never sent.
func TestAnImportThatWaitsForASignInIsNotSent(t *testing.T) {
	shorten(t, &importWait, 100*time.Millisecond)
	d := openImportDesk(t)
	release := func() {}
	d.asked = func(operation string, _ *importDesk) {
		if operation == "upload" {
			_, done, err := d.pools.Reserve(briefly(t))
			if err != nil {
				t.Error(err)
				return
			}
			release = done
		}
	}
	added, err := d.add(t.Context())
	release()
	if outcome(added, err) != "failed" || !errors.Is(err, cognitoidp.ErrPoolsReserved) || slices.Contains(d.calls, "StopUserImportJob") {
		t.Errorf("%v %v, calls %v", added, err, d.calls)
	}
}

// A start whose answer nobody awaits could run the job after its stop.
func TestAnImportAwaitsTheAnswerToItsStart(t *testing.T) {
	d := openImportDesk(t)
	d.states = []string{`"Status":"Succeeded","ImportedUsers":1`}
	ctx, leave := context.WithCancel(t.Context())
	starts := func() int {
		d.mu.Lock()
		defer d.mu.Unlock()
		return count(d.calls, "StartUserImportJob")
	}
	d.asked = func(operation string, seen *importDesk) {
		if operation != "StartUserImportJob" || starts() != 1 {
			return // Another start settles the job once the first one has its answer.
		}
		leave()
		select {
		case <-seen.request.Context().Done():
			t.Error("the start ended together with the browser")
		case <-time.After(100 * time.Millisecond):
		}
		if n := starts(); n != 1 {
			t.Errorf("%d starts before the first one had its answer", n)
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
	if tail := d.calls[len(d.calls)-4:]; !slices.Equal(tail, []string{"StartUserImportJob", "StopUserImportJob", "DescribeUserImportJob", "DescribeUserImportJob"}) {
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
