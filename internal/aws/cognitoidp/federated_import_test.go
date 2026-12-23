package cognitoidp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crewjam/saml"
)

func required(names ...string) []map[string]any {
	schema := []map[string]any{{"Name": "sub", "Required": true}, {"Name": "nickname", "Required": false}}
	for _, name := range names {
		schema = append(schema, map[string]any{"Name": name, "Required": true})
	}
	return schema
}

func TestOnlyTheSignUpTriggerOfAFederatedUserRuns(t *testing.T) {
	d := openReadingDesk(t)
	d.pool["SchemaAttributes"] = required("email")
	const address = `"One, Reader"@example.invalid`
	if returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox(address))).Get("code") == "" {
		t.Fatal("no code")
	}
	if user := d.users[libraryReader]; d.imports != 1 || user["email"] != address || user["identities"] == "" {
		t.Fatalf("%d imports, user %v", d.imports, user)
	}
	if want := []string{"guard PreSignUp_ExternalProvider", "welcome PostConfirmation_ConfirmSignUp"}; !slices.Equal(d.sources(), want) {
		t.Fatalf("first sign-in ran %v", d.sources())
	}
	// Without the trigger, the owner creates the user at once.
	d = openReadingDesk(t)
	d.pool["LambdaConfig"] = map[string]any{}
	if returned(t, d.answer(d.begin(libraryQuery()), nil)).Get("code") == "" || d.imports != 0 || len(d.users) != 1 {
		t.Fatalf("%d imports, users %v", d.imports, d.users)
	}
}

func TestAnImportedUserHasTheRequiredAttributes(t *testing.T) {
	for name, attributes := range map[string][]saml.Attribute{"missing": nil, "empty": {mailbox("")}} {
		d := openReadingDesk(t)
		d.pool["SchemaAttributes"] = required("email")
		w := d.answer(d.begin(libraryQuery()), nil, attributes...)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "required attributes") || d.imports != 0 {
			t.Errorf("%s: status %d, %d imports", name, w.Code, d.imports)
		}
	}
}

func TestAFailedImportLeavesTheUsersOfOthers(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"refused":                     {nil, http.StatusBadRequest},
		"failed without a job":        {errors.New("down"), http.StatusBadGateway},
		"skipped, because it existed": {OwnerFailure{"UsernameExistsException", "exists"}, http.StatusBadGateway},
	} {
		d := openReadingDesk(t)
		d.imported = func(user string) (bool, error) {
			d.users[user] = map[string]string{"sub": "other"}
			return false, tc.err
		}
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != tc.status || d.users[libraryReader]["sub"] != "other" || len(d.passwords) != 0 {
			t.Errorf("%s: status %d, users %v", name, w.Code, d.users)
		}
	}
	// A user without a sub, or none, is not what the import reported.
	for name, change := range map[string]func(users map[string]map[string]string, user string){
		"no sub":  func(users map[string]map[string]string, user string) { delete(users[user], "sub") },
		"no user": func(users map[string]map[string]string, user string) { delete(users, user) },
	} {
		d := openReadingDesk(t)
		d.imported = func(user string) (bool, error) {
			change(d.users, user)
			return true, nil
		}
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || len(d.groups) != 0 || len(d.passwords) != 0 {
			t.Errorf("%s: status %d, groups %v", name, w.Code, d.groups)
		}
	}
}

// The browser leaves and the import reports in time that it has made the user.
func TestAnAbandonedSignUpRemovesItsImportedUser(t *testing.T) {
	d := openReadingDesk(t)
	login := d.begin(libraryQuery())
	ctx, leave := context.WithCancel(t.Context())
	d.imported = func(string) (bool, error) {
		leave()
		return true, nil
	}
	r := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
	if w := d.serve(r.WithContext(ctx)); w.Code == http.StatusOK || len(d.users) != 0 || len(d.passwords) != 0 {
		t.Errorf("status %d, users %v", w.Code, d.users)
	}
}

func TestAnUncertainImportIsSettledBeforeTheNextSignIn(t *testing.T) {
	own := map[string]string{"sub": "own"}
	other := map[string]string{"sub": "other"}
	for name, tc := range map[string]struct {
		late  map[string]string // the user when the job has ended
		added bool
		err   error
		code  int   // of the next sign-in
		look  error // of the look at the user that follows
	}{
		"it made the user late":  {own, true, nil, http.StatusOK, nil},
		"it made no user":        {nil, false, nil, http.StatusOK, nil},
		"it was stopped":         {nil, false, errors.New("stopped"), http.StatusOK, nil},
		"it skipped the user":    {other, false, OwnerFailure{"UsernameExistsException", ""}, http.StatusBadRequest, nil},
		"it cannot name a user":  {other, false, errors.New("two users"), http.StatusBadRequest, nil},
		"somebody removed users": {nil, true, nil, http.StatusOK, nil},
		"nobody saw whose it is": {other, true, nil, http.StatusBadRequest, errors.New("down")},
	} {
		d := openReadingDesk(t)
		d.imported = func(user string) (bool, error) {
			delete(d.users, user)
			return false, errors.Join(errors.New("no answer"), UncertainImport{Job: "import-1", Err: context.DeadlineExceeded})
		}
		runs := true
		d.ended = func() (bool, error) {
			if runs {
				return false, UncertainImport{Job: "import-1", Err: context.DeadlineExceeded}
			}
			if tc.late != nil {
				d.users[libraryReader] = tc.late
			}
			return tc.added, tc.err
		}
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != http.StatusBadGateway || len(d.passwords) != 0 {
			t.Fatalf("%s: status %d", name, w.Code)
		}
		login := d.begin(libraryQuery())
		request := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- d.serve(request) }()
		select {
		case w := <-done:
			t.Fatalf("%s: the next sign-in did not wait for the job: %d %s", name, w.Code, w.Body)
		case <-time.After(50 * time.Millisecond):
		}
		d.mu.Lock()
		d.during = func(operation string) error {
			if operation != "AdminGetUser" {
				return nil
			}
			look := tc.look
			tc.look = nil
			return look
		}
		runs, d.imported = false, nil
		d.mu.Unlock()
		w := <-done
		if sub := d.users[libraryReader]["sub"]; w.Code != tc.code || (sub == "other") != (tc.code != http.StatusOK) || sub == "own" {
			t.Errorf("%s: status %d %s, users %v", name, w.Code, w.Body, d.users)
		}
	}
}
