package entraidp

import (
	"encoding/base32"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The values of RFC 6238, appendix B, for SHA-1. Six digits are the last six of eight.
func TestOneTimePasswords(t *testing.T) {
	for at, want := range map[int64]string{59: "94287082", 1111111109: "07081804", 1111111111: "14050471", 1234567890: "89005924", 2000000000: "69279037", 20000000000: "65353130"} {
		if got := oneTimePassword([]byte("12345678901234567890"), at/totpPeriod); got != want[2:] {
			t.Error(at, got, want)
		}
	}
}

func (x *tenantTest) oneTime(offset int64) string {
	x.Helper()
	secret, err := base32.StdEncoding.DecodeString(x.tenant.Member().TOTPSecret)
	if err != nil {
		x.Fatal(err)
	}
	return oneTimePassword(secret, time.Now().Unix()/totpPeriod+offset)
}

func TestMemberSignIn(t *testing.T) {
	x := newTenantTest(t)
	member, code := x.tenant.Member(), x.code
	if other := newTenantTest(t).tenant.Member(); other.Password == member.Password || other.TOTPSecret == member.TOTPSecret || len(member.Password) != 43 {
		t.Fatal("the secrets of two directories")
	}
	f := x.open(plainRequest, "&RelayState=here")
	page := body(t, x.answer(f, "loginfmt", strings.ToUpper(member.Email)), 200)
	if flow, _ := hiddenField(page, "flow"); flow != f.flow || !strings.Contains(page, `name="passwd"`) || strings.Contains(page, `name="code"`) {
		t.Fatal("no form for the password", page)
	}
	if page = body(t, x.answer(f, "passwd", member.Password), 200); !strings.Contains(page, `name="otc"`) || strings.Contains(page, `name="passwd"`) {
		t.Fatal("no form for the authenticator", page)
	}
	page = body(t, x.answer(f, "otc", x.oneTime(0)), 200)
	if relay, _ := hiddenField(page, "RelayState"); relay != "here" || x.assertion(page) == nil {
		t.Fatal("no assertion", page)
	}
	body(t, x.answer(f, "otc", x.oneTime(0)), 400) // A form is used once.
	if x.code != code {
		t.Fatal("a sign-in without the login code replaced it")
	}

	// Without the assignment the member gets the same refusal as with a code.
	x.bakery.assigned = false
	f = x.open(plainRequest, "")
	body(t, x.answer(f, "loginfmt", member.Email), 200)
	body(t, x.answer(f, "passwd", member.Password), 200)
	body(t, x.answer(f, "otc", x.oneTime(0)), 403)
}

func TestMemberSignInRefuses(t *testing.T) {
	x := newTenantTest(t)
	member := x.tenant.Member()
	right := map[string]string{"loginfmt": member.Email, "passwd": member.Password}
	for name, tc := range map[string]struct {
		before       []string
		field, value string
		alert        bool
	}{
		"another address":                 {nil, "loginfmt", "other@fixture.invalid", true},
		"a password without the address":  {nil, "passwd", member.Password, false},
		"a one-time code first":           {nil, "otc", x.oneTime(0), false},
		"another password":                {[]string{"loginfmt"}, "passwd", member.Password[1:], true},
		"no password":                     {[]string{"loginfmt"}, "passwd", "", true},
		"a one-time code without it":      {[]string{"loginfmt"}, "otc", x.oneTime(0), false},
		"the login code as a second step": {[]string{"loginfmt"}, "code", x.code, false},
		"an old one-time code":            {[]string{"loginfmt", "passwd"}, "otc", x.oneTime(-20), true},
		"a later one-time code":           {[]string{"loginfmt", "passwd"}, "otc", x.oneTime(20), true},
	} {
		t.Run(name, func(t *testing.T) {
			f := x.open(plainRequest, "")
			for _, field := range tc.before {
				body(t, x.answer(f, field, right[field]), 200)
			}
			page := body(t, x.answer(f, tc.field, tc.value), http.StatusBadRequest)
			if strings.Contains(page, `role="alert"`) != true && tc.alert || !strings.Contains(page, f.flow) {
				t.Fatal("no second try", page)
			}
			// The form still waits for the field that it asked for.
			want := map[int]string{0: "loginfmt", 1: "passwd", 2: "otc"}[len(tc.before)]
			if !strings.Contains(page, `name="`+want+`"`) {
				t.Fatal("the form asks for something else", page)
			}
		})
	}
	// All fields of a form share the number of attempts.
	f := x.open(plainRequest, "")
	for range 3 {
		body(t, x.answer(f, "loginfmt", "other@fixture.invalid"), 400)
	}
	body(t, x.answer(f, "loginfmt", member.Email), 200)
	for range 3 {
		body(t, x.answer(f, "passwd", "wrong"), 400)
	}
	body(t, x.answer(f, "passwd", member.Password), 400)
}
