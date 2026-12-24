package cognitoidp

import (
	"errors"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
)

const libraryToken = "TokenGeneration_HostedAuth"

func (d readingDesk) grantsClaims(answer string) {
	d.pool["LambdaConfig"].(map[string]any)["PreTokenGeneration"] = libraryTrigger + "claims"
	d.answers[libraryToken] = `{"response":{"claimsOverrideDetails":` + answer + `}}`
}

func (d readingDesk) signedIn() url.Values {
	d.t.Helper()
	return returned(d.t, d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid")))
}

func TestATokenTriggerSuppliesCustomAttributes(t *testing.T) {
	d := openReadingDesk(t)
	d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"north","custom:shelf":"7"},"claimsToSuppress":[],"groupOverrideDetails":null}`)
	if d.signedIn().Get("code") == "" || d.users[libraryReader]["custom:branch"] != "north" || d.users[libraryReader]["custom:shelf"] != "7" {
		t.Fatalf("user after the first sign-in: %v", d.users)
	}
	event := d.events[len(d.events)-1]
	request := event["request"].(map[string]any)
	groups := map[string]any{"groupsToOverride": []any{libraryPool + "_OperatorDirectory", "curators"}, "iamRolesToOverride": []any{"arn:aws:iam::000000000000:role/curator"}, "preferredRole": nil}
	if event["function"] != "claims" || event["triggerSource"] != libraryToken || event["version"] != "1" || event["userName"] != libraryReader ||
		event["callerContext"].(map[string]any)["clientId"] != libraryClient || !reflect.DeepEqual(request["groupConfiguration"], groups) {
		t.Fatalf("event: %v", event)
	}
	if attributes := request["userAttributes"].(map[string]any); attributes["cognito:user_status"] != "EXTERNAL_PROVIDER" || attributes["email"] != "one@example.invalid" {
		t.Fatalf("attributes in the event: %v", attributes)
	}
	// The attributes that a trigger supplied are not the user's own.
	d.events = nil
	d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"south"}}`)
	d.signedIn()
	for _, event := range d.events {
		if attributes := event["request"].(map[string]any)["userAttributes"].(map[string]any); attributes["custom:branch"] != nil || attributes["custom:shelf"] != nil || attributes["email"] == nil {
			t.Fatalf("%v got the attributes %v", event["triggerSource"], attributes)
		}
	}
	if user := d.users[libraryReader]; user["custom:branch"] != "south" || user["custom:shelf"] != "" {
		t.Fatalf("claims of an earlier sign-in stay: %v", user)
	}
	// Without the trigger, its claims go too.
	d.pool["LambdaConfig"].(map[string]any)["PreTokenGeneration"] = ""
	d.signedIn()
	if _, ok := d.users[libraryReader]["custom:branch"]; ok || d.users[libraryReader]["email"] == "" {
		t.Fatalf("user of a pool without the trigger: %v", d.users[libraryReader])
	}
}

func TestATokenTriggerGivesBackTheUsersOwnAttributes(t *testing.T) {
	d := openReadingDesk(t)
	d.provider.AttributeMapping["custom:branch"] = "urn:branch"
	d.client.WriteAttributes = []string{"email", "custom:branch"}
	branch := func(value string) url.Values {
		t.Helper()
		attribute := mailbox(value)
		attribute.Name = "urn:branch"
		return returned(t, d.answer(d.begin(libraryQuery()), nil, attribute))
	}
	overrides := `{"claimsToAddOrOverride":{"custom:branch":"south"}}`
	d.grantsClaims(overrides)
	branch("north")
	// The assertion now has the value that the claim had.
	d.events = nil
	branch("south")
	if got := d.events[0]["request"].(map[string]any)["userAttributes"].(map[string]any)["custom:branch"]; got != "south" {
		t.Fatalf("the trigger saw the branch %v", got)
	}
	branch("west")
	d.grantsClaims(`null`)
	d.signedIn()
	if got := d.users[libraryReader]["custom:branch"]; got != "west" {
		t.Fatalf("the user's own branch is %q", got)
	}
	// An attribute that somebody has changed since then belongs to them.
	d.grantsClaims(overrides)
	d.signedIn()
	d.users[libraryReader]["custom:branch"] = "east"
	d.grantsClaims(`{}`)
	d.signedIn()
	if got := d.users[libraryReader]["custom:branch"]; got != "east" {
		t.Fatalf("a changed branch became %q", got)
	}
	// So does one with the value of a claim that is over.
	for _, claims := range []string{`{"claimsToAddOrOverride":{"custom:branch":"north"}}`, overrides} {
		d.grantsClaims(claims)
		d.signedIn()
	}
	d.grantsClaims(`{}`)
	for _, own := range []string{"north", "south"} {
		d.users[libraryReader]["custom:branch"] = own
		d.signedIn()
		if got := d.users[libraryReader]["custom:branch"]; got != own {
			t.Fatalf("the own branch %s became %q", own, got)
		}
	}
}

// A function of the pool can change the user whose claims a sign-in replaces.
func TestAChangeDuringATriggerIsNoClaim(t *testing.T) {
	const north, south, none = `{"claimsToAddOrOverride":{"custom:branch":"north"}}`, `{"claimsToAddOrOverride":{"custom:branch":"south"}}`, `null`
	for _, during := range []string{"PostAuthentication_Authentication", libraryToken} {
		for name, tc := range map[string]struct {
			before, answer string // of the token trigger, at the earlier sign-in and at this one
			own            string // that the function sets
			with, without  string // the attribute after this sign-in, and after one without claims
		}{
			"an earlier claim is over":        {north, none, "east", "east", "east"},
			"an earlier claim is replaced":    {north, south, "east", "south", "east"},
			"an earlier claim stays":          {north, north, "east", "north", "east"},
			"there is no earlier claim":       {none, south, "east", "south", "east"},
			"an earlier claim is taken away":  {north, none, "", "", ""},
			"an earlier claim is given again": {north, north, "", "north", ""},
		} {
			d := openReadingDesk(t)
			d.grantsClaims(tc.before)
			d.signedIn()
			d.grantsClaims(tc.answer)
			d.triggered = func(source string) {
				if source != during {
					return
				}
				if d.users[libraryReader]["custom:branch"] = tc.own; tc.own == "" {
					delete(d.users[libraryReader], "custom:branch")
				}
			}
			d.signedIn()
			with := d.users[libraryReader]["custom:branch"]
			d.triggered = nil
			d.grantsClaims(none)
			d.signedIn()
			if without := d.users[libraryReader]["custom:branch"]; with != tc.with || without != tc.without {
				t.Errorf("%s during %s: the branch is %q, then %q", name, during, with, without)
			}
		}
	}
}

func TestAVersionedTokenTriggerIsTheSameFunction(t *testing.T) {
	d := openReadingDesk(t)
	d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"north"}}`)
	config := d.pool["LambdaConfig"].(map[string]any)
	config["PreTokenGenerationConfig"] = map[string]string{"LambdaArn": libraryTrigger + "claims", "LambdaVersion": "V1_0"}
	for _, single := range []any{libraryTrigger + "claims", nil} {
		config["PreTokenGeneration"] = single
		delete(d.users, libraryReader)
		if d.signedIn(); d.users[libraryReader]["custom:branch"] != "north" {
			t.Fatalf("user: %v", d.users[libraryReader])
		}
	}
}

// The pool takes the new values before it removes the ones that go.
func TestClaimsOfAFailedChangeAreNotTheUsersOwn(t *testing.T) {
	for _, failing := range []string{"AdminUpdateUserAttributes", "AdminDeleteUserAttributes"} {
		d := openReadingDesk(t)
		d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"north","custom:shelf":"7"}}`)
		d.signedIn()
		d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"south"}}`)
		d.broken[failing] = OwnerFailure{"InternalErrorException", ""}
		for range 2 {
			if w := d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid")); w.Code == http.StatusOK || w.Code == http.StatusFound {
				t.Fatalf("%s: status %d", failing, w.Code)
			}
		}
		delete(d.broken, failing)
		d.events = nil
		d.grantsClaims(`{}`)
		d.signedIn()
		for _, event := range d.events {
			if attributes := event["request"].(map[string]any)["userAttributes"].(map[string]any); attributes["custom:branch"] != nil || attributes["custom:shelf"] != nil {
				t.Errorf("%s: %v got the attributes %v", failing, event["triggerSource"], attributes)
			}
		}
		if user := d.users[libraryReader]; user["custom:branch"] != "" || user["custom:shelf"] != "" {
			t.Errorf("%s: the claims stay: %v", failing, user)
		}
	}
}

func TestARecreatedUserHasNoClaimsOfTheFormerOne(t *testing.T) {
	d := openReadingDesk(t)
	d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"north"}}`)
	d.signedIn()
	delete(d.users, libraryReader)
	d.grantsClaims(`null`)
	d.signedIn()
	d.users[libraryReader]["custom:branch"] = "north"
	d.signedIn()
	if d.users[libraryReader]["custom:branch"] != "north" {
		t.Fatal("the new user lost an attribute of their own")
	}
}

// Somebody can replace a user between two sign-ins, also by one with the same
// identity.
func TestAReplacedUserHasNoClaimsOfTheFormerOne(t *testing.T) {
	d := openReadingDesk(t)
	d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"north"}}`)
	d.signedIn()
	d.users[libraryReader]["sub"] = "other"
	d.grantsClaims(`null`)
	if d.signedIn(); d.users[libraryReader]["custom:branch"] != "north" {
		t.Fatal("the new user lost an attribute of their own")
	}
}

func TestAnAnswerThatAttributesCannotCarryIsRefused(t *testing.T) {
	const failed = "PreTokenGeneration failed with error "
	for name, tc := range map[string]struct {
		answer, page, callback string
		change                 func(readingDesk)
	}{
		"suppressed claim":   {answer: `{"claimsToAddOrOverride":{"custom:branch":"south"},"claimsToSuppress":["email"]}`, page: "removes claims or overrides groups"},
		"overridden groups":  {answer: `{"groupOverrideDetails":{"groupsToOverride":["staff"]}}`, page: "removes claims or overrides groups"},
		"standard attribute": {answer: `{"claimsToAddOrOverride":{"email":"two@example.invalid"}}`, page: "not a custom attribute"},
		"new claim":          {answer: `{"claimsToAddOrOverride":{"branch":"south"}}`, page: "not a custom attribute"},
		"empty value":        {answer: `{"claimsToAddOrOverride":{"custom:branch":""}}`, page: "not a custom attribute"},
		"long value":         {answer: `{"claimsToAddOrOverride":{"custom:branch":"` + strings.Repeat("s", 2049) + `"}}`, page: "not a custom attribute"},
		"unreadable attribute": {answer: `{"claimsToAddOrOverride":{"custom:branch":"south"}}`, page: "the client cannot read",
			change: func(d readingDesk) { d.client.ReadAttributes = []string{"email"} }},
		"unknown attribute": {answer: `{"claimsToAddOrOverride":{"custom:branch":"south"}}`, page: "must be a mutable custom attribute",
			change: func(d readingDesk) {
				d.broken["AdminUpdateUserAttributes"] = OwnerFailure{"InvalidParameterException", "no schema"}
			}},
		"owner unavailable": {answer: `{"claimsToAddOrOverride":{"custom:branch":"south"}}`, page: "did not complete the request",
			change: func(d readingDesk) { d.broken["AdminUpdateUserAttributes"] = errors.New("secret detail") }},
		"groups unavailable": {answer: `null`, page: "did not complete the request",
			change: func(d readingDesk) { d.broken["AdminListGroupsForUser"] = errors.New("secret detail") }},
		"number":          {answer: `{"claimsToAddOrOverride":{"custom:branch":7}}`, callback: failed + unrecognizable + "."},
		"null":            {answer: `{"claimsToAddOrOverride":{"custom:branch":null}}`, callback: failed + unrecognizable + "."},
		"list of details": {answer: `[]`, callback: failed + unrecognizable + "."},
		"failure": {callback: failed + "no branch.", change: func(d readingDesk) {
			d.answers[libraryToken] = `{"errorMessage":"no branch"}`
		}},
	} {
		t.Run(name, func(t *testing.T) {
			d := openReadingDesk(t)
			d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"north"}}`)
			d.signedIn()
			before, password := maps.Clone(d.users[libraryReader]), d.passwords[libraryReader]
			d.grantsClaims(tc.answer)
			if tc.change != nil {
				tc.change(d)
			}
			w := d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid"))
			if !maps.Equal(d.users[libraryReader], before) || d.passwords[libraryReader] != password {
				t.Fatalf("a refused sign-in changed the user: %v", d.users[libraryReader])
			}
			if tc.callback != "" {
				if q := returned(t, w); q.Get("error_description") != tc.callback || q.Has("code") {
					t.Fatalf("callback: %v", q)
				}
			} else if w.Code == http.StatusOK || !strings.Contains(w.Body.String(), tc.page) || strings.Contains(w.Body.String(), "secret") {
				t.Fatalf("answered %d %s", w.Code, w.Body)
			}
		})
	}
	// The client may read the attribute by name.
	d := openReadingDesk(t)
	d.client.ReadAttributes = []string{"email", "custom:branch"}
	d.grantsClaims(`{"claimsToAddOrOverride":{"custom:branch":"south"},"groupOverrideDetails":{}}`)
	if d.signedIn(); d.users[libraryReader]["custom:branch"] != "south" {
		t.Fatal("a readable attribute was refused")
	}
}
