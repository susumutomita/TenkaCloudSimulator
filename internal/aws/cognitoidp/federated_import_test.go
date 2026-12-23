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

// schema describes the attributes of a pool as its owner does.
func schema(required ...string) []map[string]any {
	list := []map[string]any{{"Name": "sub", "Required": true, "Mutable": false}, {"Name": "nickname", "Required": false, "Mutable": true}, {"Name": "zoneinfo", "Required": false, "Mutable": true}}
	for _, name := range required {
		list = append(list, map[string]any{"Name": name, "Required": true, "Mutable": true})
	}
	return list
}

func TestOnlyTheSignUpTriggerOfAFederatedUserRuns(t *testing.T) {
	d := openReadingDesk(t)
	d.pool["SchemaAttributes"] = schema("email")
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
	d.pool["LambdaConfig"], d.pool["SchemaAttributes"] = map[string]any{}, nil
	if returned(t, d.answer(d.begin(libraryQuery()), nil)).Get("code") == "" || d.imports != 0 || len(d.users) != 1 {
		t.Fatalf("%d imports, users %v", d.imports, d.users)
	}
}

func TestAnImportedUserHasTheRequiredAttributes(t *testing.T) {
	for name, attributes := range map[string][]saml.Attribute{"missing": nil, "empty": {mailbox("")}} {
		d := openReadingDesk(t)
		d.pool["SchemaAttributes"] = schema("email")
		w := d.answer(d.begin(libraryQuery()), nil, attributes...)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "required attributes") || d.imports != 0 {
			t.Errorf("%s: status %d, %d imports", name, w.Code, d.imports)
		}
	}
}

// The mark says which user an import made. The user loses it before anybody can
// sign in, and no trigger sees it.
func TestAnImportMarksItsUserUntilTheUserIsKnown(t *testing.T) {
	marks := map[string]bool{}
	for _, zone := range []string{"", "Asia/Tokyo"} {
		open := func() readingDesk {
			d := openReadingDesk(t)
			d.provider.AttributeMapping["zoneinfo"] = "urn:zone"
			d.imported = func(name string) (bool, error) {
				marks[d.users[name]["zoneinfo"]] = true
				return true, nil
			}
			return d
		}
		attributes := []saml.Attribute{{Name: "urn:zone", Values: []saml.AttributeValue{{Value: zone}}}}
		d := open()
		returned(t, d.answer(d.begin(libraryQuery()), nil, attributes...))
		if got := d.users[libraryReader]["zoneinfo"]; got != zone {
			t.Errorf("the user has the zone %q, not %q", got, zone)
		}
		for _, event := range d.events {
			if got, _ := event["request"].(map[string]any)["userAttributes"].(map[string]any)["zoneinfo"].(string); got != zone {
				t.Errorf("%s saw the zone %q, not %q", event["triggerSource"], got, zone)
			}
		}
		// A user who cannot lose the mark does not stay.
		d = open()
		d.broken[map[string]string{"": "AdminDeleteUserAttributes", "Asia/Tokyo": "AdminUpdateUserAttributes"}[zone]] = OwnerFailure{"InvalidParameterException", ""}
		if w := d.answer(d.begin(libraryQuery()), nil, attributes...); w.Code != http.StatusBadRequest || len(d.users) != 0 || len(d.passwords) != 0 {
			t.Errorf("with the zone %q and its mark: status %d, users %v", zone, w.Code, d.users)
		}
	}
	for mark := range marks {
		if len(marks) != 4 || len(mark) < 40 {
			t.Errorf("four imports had the marks %v", marks)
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
	for name, tc := range map[string]struct {
		change func(users map[string]map[string]string, user string)
		status int
	}{
		"no sub":  {func(users map[string]map[string]string, user string) { delete(users[user], "sub") }, http.StatusBadGateway},
		"no user": {func(users map[string]map[string]string, user string) { delete(users, user) }, http.StatusConflict},
	} {
		d := openReadingDesk(t)
		d.imported = func(user string) (bool, error) {
			tc.change(d.users, user)
			return true, nil
		}
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != tc.status || len(d.groups) != 0 || len(d.passwords) != 0 {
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

// Until the job has ended, its user can still appear. The mark then tells this
// user from another one with the same name, whatever the job reports.
func TestAnUncertainImportIsSettledBeforeTheNextSignIn(t *testing.T) {
	const own, other, none = "own", "other", "none"
	for name, tc := range map[string]struct {
		late  string // whose user is there when the job has ended
		added bool
		err   error
		code  int   // of the next sign-in
		look  error // of the first look at the user that follows
	}{
		"it made the user late":  {own, true, nil, http.StatusOK, nil},
		"it made no user":        {none, false, nil, http.StatusOK, nil},
		"it was stopped":         {none, false, errors.New("stopped"), http.StatusOK, nil},
		"it skipped the user":    {other, false, OwnerFailure{"UsernameExistsException", ""}, http.StatusBadRequest, nil},
		"it cannot name a user":  {other, false, errors.New("two users"), http.StatusBadRequest, nil},
		"somebody removed users": {none, true, nil, http.StatusOK, nil},
		"somebody replaced it":   {other, true, nil, http.StatusBadRequest, nil},
		"a look at it failed":    {own, true, nil, http.StatusOK, errors.New("down")},
		"a look at another one":  {other, true, nil, http.StatusBadRequest, errors.New("down")},
	} {
		d := openReadingDesk(t)
		var made map[string]string
		d.imported = func(user string) (bool, error) {
			made = d.users[user]
			delete(d.users, user)
			return false, errors.Join(errors.New("no answer"), UncertainImport{Job: "import-1", Err: context.DeadlineExceeded})
		}
		runs := true
		d.ended = func() (bool, error) {
			if runs {
				return false, UncertainImport{Job: "import-1", Err: context.DeadlineExceeded}
			}
			if user := map[string]map[string]string{own: made, other: {"sub": other}}[tc.late]; user != nil {
				d.users[libraryReader] = user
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
		w := soon(t, name, done)
		if sub := d.users[libraryReader]["sub"]; w.Code != tc.code || (sub == other) != (tc.late == other) || sub == made["sub"] {
			t.Errorf("%s: status %d %s, users %v", name, w.Code, w.Body, d.users)
		}
	}
}
