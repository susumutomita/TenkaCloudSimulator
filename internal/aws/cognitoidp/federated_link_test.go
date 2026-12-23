package cognitoidp

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crewjam/saml"
)

// invite adds the user that an administrator has created for an address.
func (d readingDesk) invite(name, address string, changes ...string) map[string]string {
	user := d.newUser()
	maps.Copy(user, map[string]string{"email": address, "email_verified": "true", "custom:shelf": name, "test:status": "FORCE_CHANGE_PASSWORD", "test:created": "10"})
	for i := 0; i < len(changes); i += 2 {
		user[changes[i]] = changes[i+1]
	}
	d.users[name] = user
	return user
}

func TestALinkedIdentitySignsInItsUser(t *testing.T) {
	for _, resolves := range []bool{false, true} {
		testLinkedIdentity(t, resolves)
	}
}

func testLinkedIdentity(t *testing.T, resolves bool) {
	d := openReadingDesk(t)
	d.resolves = resolves
	user := d.invite("curator", "one@example.invalid", "identities", readerIdentity)
	d.invite("visitor", "one@example.invalid")
	if code := returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox("two@example.invalid"))).Get("code"); code != "code-for-curator" {
		t.Fatalf("the code belongs to somebody else: %s", code)
	}
	if len(d.users) != 2 || user["email"] != "two@example.invalid" || user["test:group"] != "" {
		t.Errorf("users %v", d.users)
	}
	if want := []string{"guard PreAuthentication_Authentication", "log PostAuthentication_Authentication"}; !slices.Equal(d.sources(), want) || d.events[0]["userName"] != "curator" {
		t.Errorf("the sign-in ran %v", d.events)
	}
}

func TestOnlyAnInvitedUserGetsAnIdentity(t *testing.T) {
	const address = "one@example.invalid"
	for name, tc := range map[string]struct {
		prepare func(readingDesk)
		user    string
	}{
		"nobody":                {func(readingDesk) {}, libraryReader},
		"invited":               {func(d readingDesk) { d.invite("curator", "One@example.invalid") }, "curator"},
		"the last of two":       {func(d readingDesk) { d.invite("curator", address, "test:created", "11"); d.invite("visitor", address) }, "curator"},
		"another address":       {func(d readingDesk) { d.invite("curator", "other@example.invalid") }, libraryReader},
		"not verified":          {func(d readingDesk) { d.invite("curator", address, "email_verified", "false") }, libraryReader},
		"with an own password":  {func(d readingDesk) { d.invite("curator", address, "test:status", "CONFIRMED") }, libraryReader},
		"with another identity": {func(d readingDesk) { d.invite("curator", address, "identities", "[]") }, libraryReader},
		"another provider":      {func(d readingDesk) { d.invite("curator", address); d.neighbour = "Harbour" }, libraryReader},
		"its own domain": {func(d readingDesk) {
			d.invite("curator", address)
			d.neighbour, d.provider.IdpIdentifiers = "Harbour", []string{"Example.invalid"}
		}, "curator"},
		"disabled": {func(d readingDesk) { d.invite("curator", address); d.disabled["curator"] = true }, libraryReader},
	} {
		for _, automatic := range []bool{true, false} {
			d := openReadingDesk(t)
			d.resolves = true
			var links []Link
			if automatic {
				d.signIn.LinkInvited(func(l Link) { links = append(links, l) })
			}
			tc.prepare(d)
			before := len(d.users)
			want := tc.user
			if !automatic {
				want = libraryReader
			}
			code := returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox(address))).Get("code")
			if code != "code-for-"+want || d.users[want]["identities"] != readerIdentity || d.sources()[0] != "guard PreSignUp_ExternalProvider" {
				t.Errorf("%s, automatic %v: %s, users %v, triggers %v", name, automatic, code, d.users, d.sources())
			}
			if want == libraryReader {
				if len(links) != 0 || len(d.users) != before+1 {
					t.Errorf("%s: links %v, users %v", name, links, d.users)
				}
				continue
			}
			if len(d.users) != before || !slices.Equal(links, []Link{{libraryPool, want, "OperatorDirectory"}}) {
				t.Errorf("%s: links %v, users %v", name, links, d.users)
			}
			// The next sign-in finds the link.
			if again := returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox(address))).Get("code"); again != code || len(links) != 1 {
				t.Errorf("%s: later sign-in %s, links %v", name, again, links)
			}
		}
	}
}

// A trigger that refuses the sign-up of an identity also refuses its link.
func TestTheSignUpTriggerDecidesAboutAnInvitedUser(t *testing.T) {
	d := openReadingDesk(t)
	d.signIn.LinkInvited(func(l Link) { t.Errorf("linked %v", l) })
	user := d.invite("curator", "one@example.invalid")
	d.answers["PreSignUp_ExternalProvider"] = `{"errorMessage":"not on the list"}`
	w := d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid"))
	if !strings.Contains(returned(t, w).Get("error_description"), "not on the list") || user["identities"] != "" || len(d.passwords) != 0 {
		t.Errorf("status %d %s, user %v", w.Code, w.Body, user)
	}
}

// Somebody who signed in before their invitation has a user without its rights.
func TestAnInvitationReplacesAnEarlierSignIn(t *testing.T) {
	const address = "one@example.invalid"
	d := openReadingDesk(t)
	links := 0
	d.signIn.LinkInvited(func(Link) { links++ })
	d.client.WriteAttributes = []string{"email"}
	returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox(address)))
	d.users[libraryReader]["test:created"] = "20"
	d.invite("early", address)
	if code := returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox(address))).Get("code"); code != "code-for-"+libraryReader || links != 0 {
		t.Errorf("an older invitation replaced the user: %s, %d links", code, links)
	}
	d.invite("curator", address, "test:created", "30")
	if code := returned(t, d.answer(d.begin(libraryQuery()), nil, mailbox(address))).Get("code"); code != "code-for-curator" || links != 1 || d.users[libraryReader] != nil {
		t.Errorf("after the invitation: %s, %d links, users %v", code, links, d.users)
	}
}

// The one who comes second keeps their own user.
func TestTwoIdentitiesForOneInvitation(t *testing.T) {
	const address, late = "one@example.invalid", "OperatorDirectory_reader-2"
	d := openReadingDesk(t)
	links := make(chan Link, 2)
	d.signIn.LinkInvited(func(l Link) { links <- l })
	own := maps.Clone(d.invite(late, address, "identities", `[{"providerName":"OperatorDirectory","userId":"reader-2"}]`, "test:status", "EXTERNAL_PROVIDER", "test:created", "20"))
	d.invite("curator", address, "test:created", "30")
	reached, held := make(chan struct{}, 9), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	d.asks = func() {
		d.mu.Lock()
		first := len(d.sources()) == 1 // PreSignUp has run, and the link comes next.
		d.mu.Unlock()
		if first {
			reached <- struct{}{}
			<-held
		}
	}
	begin := func(subject string) chan *httptest.ResponseRecorder {
		login := d.begin(libraryQuery())
		request := hostedACSRequest(login, d.idp.signedAssertionForm(t, login, "", saml.NameID{Value: subject}, nil, mailbox(address)))
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- d.serve(request) }()
		return done
	}
	first := begin("reader-1")
	soon(t, "the first sign-in", reached)
	second := begin("reader-2")
	time.Sleep(200 * time.Millisecond) // It reads the list of the users and waits.
	release()
	for name, done := range map[string]chan *httptest.ResponseRecorder{"curator": first, late: second} {
		if code := returned(t, soon(t, name, done)).Get("code"); code != "code-for-"+name {
			t.Errorf("%s: %s", name, code)
		}
	}
	if len(links) != 1 || len(d.users) != 2 || d.users[late]["sub"] != own["sub"] {
		t.Errorf("%d links, users %v", len(links), d.users)
	}
}

func TestAnUncertainListOfUsersStopsTheSignIn(t *testing.T) {
	for name, edit := range map[string]func(string, map[string]any){
		"repeated page": func(operation string, answer map[string]any) {
			if operation == "ListUsers" {
				answer["PaginationToken"] = "1"
			}
		},
	} {
		d := openReadingDesk(t)
		d.invite("curator", "one@example.invalid")
		d.edits = edit
		if w := d.answer(d.begin(libraryQuery()), nil); w.Code < http.StatusInternalServerError || len(d.users) != 1 {
			t.Errorf("%s: status %d, users %v", name, w.Code, d.users)
		}
	}
	d := openReadingDesk(t)
	d.signIn.LinkInvited(func(l Link) { t.Errorf("linked %v", l) })
	user := d.invite("curator", "one@example.invalid")
	d.forgets = map[string]bool{"AdminLinkProviderForUser": true}
	if w := d.answer(d.begin(libraryQuery()), nil, mailbox("one@example.invalid")); w.Code < http.StatusInternalServerError || user["identities"] != "" || len(d.passwords) != 0 {
		t.Errorf("a lost link: status %d, users %v", w.Code, d.users)
	}
}
