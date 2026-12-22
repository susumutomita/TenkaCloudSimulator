package cognitoidp

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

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

func TestAFailedImportLeavesOnlyUsersOfOthers(t *testing.T) {
	for name, tc := range map[string]struct {
		err          error
		removed      bool // whether the owner has no user when it answers
		status, kept int
	}{
		"refused":                    {status: http.StatusBadRequest, removed: true},
		"failed before the user":     {err: errors.New("down"), removed: true, status: http.StatusBadGateway},
		"failed after the user":      {err: UncertainImport{errors.New("down")}, status: http.StatusBadGateway},
		"nothing ran":                {err: errors.New("down"), status: http.StatusBadGateway, kept: 1},
		"created by another sign-in": {err: OwnerFailure{"UsernameExistsException", "exists"}, status: http.StatusBadGateway, kept: 1},
	} {
		d := openReadingDesk(t)
		d.imported = func(user string) (bool, error) {
			if tc.removed {
				delete(d.users, user)
			}
			return false, tc.err
		}
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code != tc.status || len(d.users) != tc.kept || len(d.passwords) != 0 {
			t.Errorf("%s: status %d, users %v", name, w.Code, d.users)
		}
	}
	// The browser leaves while the import runs.
	d := openReadingDesk(t)
	login := d.begin(libraryQuery())
	ctx, leave := context.WithCancel(t.Context())
	d.imported = func(string) (bool, error) {
		leave()
		return false, UncertainImport{ctx.Err()}
	}
	r := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: "reader-1"}, nil))
	if w := d.serve(r.WithContext(ctx)); w.Code != http.StatusBadGateway || len(d.users) != 0 {
		t.Errorf("status %d, users %v", w.Code, d.users)
	}
}
