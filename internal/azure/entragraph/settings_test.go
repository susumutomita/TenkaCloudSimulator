package entragraph

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const instantiatePath = "/v1.0/applicationTemplates/" + nonGalleryTemplate + "/instantiate"

type enterpriseApp struct{ object, client, principal, role string }

func (c operator) enterprise(token, name string) enterpriseApp {
	c.t.Helper()
	pair := c.call(token, "POST", instantiatePath, map[string]string{"displayName": name}, 201)
	app, sp := pair["application"].(map[string]any), pair["servicePrincipal"].(map[string]any)
	return enterpriseApp{app["id"].(string), app["appId"].(string), sp["id"].(string), sp["appRoles"].([]any)[0].(map[string]any)["id"].(string)}
}

// failure returns the code and the message of a refused request.
func (c operator) failure(token, method, path string, body any, status int) (string, string) {
	c.t.Helper()
	e := c.call(token, method, path, body, status)["error"].(map[string]any)
	return e["code"].(string), e["message"].(string)
}

func TestApplicationSignOnSettings(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	registration, reader := c.newClient(readApplications)
	_, writer := c.newClient(writeApplications)
	ro, rw := reader(), writer()
	app := c.enterprise(rw, "Tide tables")
	object, principal := "/v1.0/applications/"+app.object, "/v1.0/servicePrincipals/"+app.principal
	const all = "?$select=displayName,identifierUris,groupMembershipClaims,api,web"
	const addresses = "?$select=replyUrls,loginUrl,servicePrincipalNames"
	unset := map[string]any{"displayName": "Tide tables", "identifierUris": []any{}, "groupMembershipClaims": nil,
		"api": map[string]any{"requestedAccessTokenVersion": nil}, "web": map[string]any{"homePageUrl": nil, "redirectUris": []any{}}}
	expect := func(path string, want map[string]any) {
		t.Helper()
		if got := c.call(ro, "GET", path, nil, 200); !reflect.DeepEqual(got, want) {
			t.Fatalf("GET %s\n got %v\nwant %v", path, got, want)
		}
	}
	expect(object+all, unset)
	expect(principal+addresses, map[string]any{"replyUrls": []any{}, "loginUrl": nil, "servicePrincipalNames": []any{app.client}})
	expect("/v1.0/servicePrincipals/"+registration+"?$select=replyUrls,loginUrl", map[string]any{"replyUrls": []any{}, "loginUrl": nil})
	for _, a := range d.apps {
		if a.principal == registration {
			expect("/v1.0/applications/"+a.ID+"?$select=identifierUris,groupMembershipClaims", map[string]any{"identifierUris": []any{}, "groupMembershipClaims": nil})
		}
	}
	if plain := c.call(ro, "GET", "/v1.0/servicePrincipals/"+registration, nil, 200); plain["replyUrls"] != nil || plain["servicePrincipalNames"] != nil {
		t.Fatal("a plain registration shows sign-on settings", plain)
	}

	c.call(ro, "PATCH", object, `{"identifierUris":["urn:tides:one"]}`, 403)
	for name, body := range map[string]string{
		"empty":                `{}`,
		"not an object":        `[]`,
		"unknown member":       `{"tags":["x"]}`,
		"unknown beside known": `{"displayName":"Other","signInAudience":"AzureADMyOrg"}`,
		"unknown in web":       `{"web":{"redirectUris":[],"logoutUrl":"https://tides.example/out"}}`,
		"unknown in api":       `{"api":{"acceptMappedClaims":true}}`,
		"null name":            `{"displayName":null}`,
		"null identifiers":     `{"identifierUris":null}`,
		"null redirects":       `{"web":{"redirectUris":null}}`,
		"null web":             `{"web":null}`,
		"null api":             `{"api":null}`,
		"relative identifier":  `{"identifierUris":["tides"]}`,
		"empty identifier":     `{"identifierUris":["urn:"]}`,
		"null identifier":      `{"identifierUris":[null]}`,
		"spaced identifier":    `{"identifierUris":["urn:tides one"]}`,
		"long identifier":      `{"identifierUris":["urn:` + strings.Repeat("t", 253) + `"]}`,
		"repeated identifier":  `{"identifierUris":["urn:tides:one","urn:tides:one"]}`,
		"token version":        `{"api":{"requestedAccessTokenVersion":3}}`,
		"token version text":   `{"api":{"requestedAccessTokenVersion":"2"}}`,
		"claims":               `{"groupMembershipClaims":"Everyone"}`,
		"claims type":          `{"groupMembershipClaims":7}`,
		"plain HTTP redirect":  `{"web":{"redirectUris":["http://tides.example/acs"]}}`,
		"wildcard redirect":    `{"web":{"redirectUris":["https://*.tides.example/acs"]}}`,
		"fragment":             `{"web":{"redirectUris":["https://tides.example/acs#x"]}}`,
		"redirect scheme":      `{"web":{"redirectUris":["javascript:alert"]}}`,
		"redirect user":        `{"web":{"redirectUris":["https://user@tides.example/acs"]}}`,
		"repeated redirect":    `{"web":{"redirectUris":["https://tides.example/acs","https://tides.example/acs"]}}`,
		"identifier, no host":  `{"identifierUris":["https://:9443/acs"]}`,
		"identifier port":      `{"identifierUris":["https://tides.example:65536/acs"]}`,
		"identifier escape":    `{"identifierUris":["urn:tides:%zz"]}`,
		"short escape":         `{"identifierUris":["urn:tides:%4"]}`,
		"redirect escape":      `{"web":{"redirectUris":["https://tides.example/acs?x=%zz"]}}`,
		"raw bar":              `{"web":{"redirectUris":["https://tides.example/a|b"]}}`,
		"raw angle":            `{"identifierUris":["urn:tides:<a>"]}`,
		"raw brackets":         `{"web":{"homePageUrl":"https://tides.example/[a]"}}`,
		"two fragments":        `{"identifierUris":["urn:tides#a#b"]}`,
		"private character":    `{"identifierUris":["urn:tides:\ue000"]}`,
		"identifier label":     `{"identifierUris":["https://a..b/acs"]}`,
		"home page label":      `{"web":{"homePageUrl":"https://-tides.example/"}}`,
		"long label":           `{"web":{"redirectUris":["https://` + strings.Repeat("a", 64) + `.example/acs"]}}`,
		"other space":          `{"identifierUris":["urn:tides:\u00a0"]}`,
		"home page zone":       `{"web":{"homePageUrl":"https://[fe80::1%25en0]/"}}`,
		"wrong IPv4 address":   `{"web":{"homePageUrl":"https://1.2.3/"}}`,
		"IPv4 in brackets":     `{"web":{"homePageUrl":"https://[127.0.0.1]/"}}`,
		"redirect IPv6":        `{"web":{"redirectUris":["https://[::1]/acs"]}}`,
		"empty label":          `{"web":{"redirectUris":["https://tides..example/acs"]}}`,
		"last label":           `{"web":{"redirectUris":["https://tides.example./acs"]}}`,
		"home page escape":     `{"web":{"homePageUrl":"https://tides.example/?x=%"}}`,
		"redirect port":        `{"web":{"redirectUris":["https://tides.example:65536/acs"]}}`,
		"redirect port zero":   `{"web":{"redirectUris":["https://tides.example:0/acs"]}}`,
		"redirect, no port":    `{"web":{"redirectUris":["https://tides.example:/acs"]}}`,
		"international name":   `{"web":{"redirectUris":["https://潮.example/acs"]}}`,
		"escaped name":         `{"web":{"redirectUris":["https://%E6%BD%AE.example/acs"]}}`,
		"IPv6 loopback":        `{"web":{"redirectUris":["https://[::1]:9443/acs"]}}`,
		"home page port":       `{"web":{"homePageUrl":"https://[2001:db8::1]:65536/"}}`,
		"home page scheme":     `{"web":{"homePageUrl":"ftp://tides.example/"}}`,
		"empty home page":      `{"web":{"homePageUrl":""}}`,
	} {
		code, message := c.failure(rw, "PATCH", object, body, 400)
		if code != "Request_BadRequest" || message == "" {
			t.Fatalf("%s: %q %q", name, code, message)
		}
		if strings.HasPrefix(name, "unknown") && !strings.Contains(message, "not supported") {
			t.Fatalf("%s does not name the unsupported member: %q", name, message)
		}
	}
	expect(object+all, unset)

	// Members change on their own, also inside web and api.
	c.call(rw, "PATCH", object, `{"identifierUris":["urn:tides:one","https://tides.example/saml"],"groupMembershipClaims":"ApplicationGroup",
		"api":{"requestedAccessTokenVersion":2},"web":{"redirectUris":["https://tides.example/acs","https://127.0.0.1:9443/acs"],"homePageUrl":"https://tides.example/"}}`, 204)
	web := c.call(rw, "GET", object+"?$select=web", nil, 200)["web"].(map[string]any)
	if web["homePageUrl"] != "https://tides.example/" {
		t.Fatal("home page", web)
	}
	c.call(rw, "PATCH", object, `{"displayName":"High tide","web":{"homePageUrl":null}}`, 204)
	c.call(rw, "PATCH", object, `{"api":{}}`, 204)
	expect(object+all, map[string]any{"displayName": "High tide", "identifierUris": []any{"urn:tides:one", "https://tides.example/saml"},
		"groupMembershipClaims": "ApplicationGroup", "api": map[string]any{"requestedAccessTokenVersion": 2.0},
		"web": map[string]any{"homePageUrl": nil, "redirectUris": []any{"https://tides.example/acs", "https://127.0.0.1:9443/acs"}}})
	replies := []any{"https://tides.example/acs", "https://127.0.0.1:9443/acs"}
	names := []any{app.client, "urn:tides:one", "https://tides.example/saml"}
	expect(principal+addresses, map[string]any{"replyUrls": replies, "loginUrl": nil, "servicePrincipalNames": names})

	// The service principal repeats the redirect URIs of its application.
	const login = `"loginUrl":"https://tides.example/login"`
	c.call(ro, "PATCH", principal, `{`+login+`}`, 403)
	for _, body := range []string{
		`{` + login + `,"replyUrls":["https://tides.example/acs"]}`,
		`{` + login + `,"replyUrls":["https://tides.example/acs","https://127.0.0.1:9443/other"]}`,
		`{` + login + `,"replyUrls":[]}`,
	} {
		if code, message := c.failure(rw, "PATCH", principal, body, 400); code != "Request_BadRequest" || !strings.Contains(message, "does not match the application object") {
			t.Fatal(code, message)
		}
	}
	for _, body := range []string{`{"replyUrls":null}`, `{` + login + `,"logoutUrl":"https://tides.example/out"}`, `{"loginUrl":"tides"}`, `{"loginUrl":"https://tides.example:65536/"}`, `{"loginUrl":"https://tides.example/?x=%zz"}`,
		`{"loginUrl":"https://tides.example/a|b"}`, `{"loginUrl":"https://-tides.example/"}`} {
		c.call(rw, "PATCH", principal, body, 400)
	}
	expect(principal+addresses, map[string]any{"replyUrls": replies, "loginUrl": nil, "servicePrincipalNames": names})
	c.call(rw, "PATCH", principal, `{`+login+`,"replyUrls":["https://127.0.0.1:9443/acs","https://tides.example/acs"],"preferredSingleSignOnMode":"saml","appRoleAssignmentRequired":true}`, 204)
	expect(principal+addresses+",preferredSingleSignOnMode,appRoleAssignmentRequired", map[string]any{"replyUrls": replies, "servicePrincipalNames": names,
		"loginUrl": "https://tides.example/login", "preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true})
	many := make([]string, 256+1)
	for i := range many {
		many[i] = "https://tides.example/" + strconv.Itoa(i)
	}
	set := func(list []string) map[string]any { return map[string]any{"web": map[string]any{"redirectUris": list}} }
	kept := c.call(ro, "GET", object+all, nil, 200)
	c.call(rw, "PATCH", object, set(many), 400)
	expect(object+all, kept)
	c.call(rw, "PATCH", object, set(many[1:]), 204)
	c.call(rw, "PATCH", object, map[string]any{"web": map[string]any{"redirectUris": kept["web"].(map[string]any)["redirectUris"]}}, 204)
	c.call(rw, "PATCH", principal, `{"loginUrl":"https://[2001:db8::1]:65535/潮?x=%e6%BD%ae"}`, 204)
	c.call(rw, "PATCH", principal, `{"loginUrl":null}`, 204)
	expect(principal+"?$select=loginUrl", map[string]any{"loginUrl": nil})
	for _, claims := range []any{"None", "SecurityGroup", "DirectoryRole", "All", "ApplicationGroup", nil} {
		c.call(rw, "PATCH", object, map[string]any{"groupMembershipClaims": claims}, 204)
		expect(object+"?$select=groupMembershipClaims", map[string]any{"groupMembershipClaims": claims})
	}
	for _, version := range []any{1.0, 2.0, nil} {
		c.call(rw, "PATCH", object, map[string]any{"api": map[string]any{"requestedAccessTokenVersion": version}}, 204)
		expect(object+"?$select=api", map[string]any{"api": map[string]any{"requestedAccessTokenVersion": version}})
	}
	// A message repeats a name only if it has at most 64 ASCII letters and dots.
	letters := strings.Repeat("a", 64)
	for name, shown := range map[string]bool{"tags": true, "Tags.Of": true, letters: true, letters + "a": false, "tag1": false, "9tags": false, "tag s": false, "tag<": false, "tag\u00e9": false} {
		want := "The request has a property that this directory does not support."
		if shown {
			want = "Property '" + name + "' is not supported by this directory."
		}
		if _, message := c.failure(rw, "PATCH", object, map[string]any{name: 1}, 400); message != want {
			t.Fatalf("%q: %q", name, message)
		}
	}
	for body, name := range map[string]string{`{"api":{"requestedAccessTokenVersion":3}}`: "api.requestedAccessTokenVersion", `{"web":{"homePageUrl":"x"}}`: "web.homePageUrl", `{"web":{"redirectUris":["x"]}}`: "web.redirectUris",
		`{"identifierUris":["x"]}`: "identifierUris", `{"groupMembershipClaims":"x"}`: "groupMembershipClaims", `{"displayName":""}`: "displayName", `{"api":1}`: "api", `{"web":1}`: "web"} {
		if _, message := c.failure(rw, "PATCH", object, body, 400); message != "Invalid value specified for property '"+name+"' of resource." {
			t.Fatal(body, message)
		}
	}
	for body, name := range map[string]string{`{"replyUrls":["x"]}`: "replyUrls", `{"loginUrl":"x"}`: "loginUrl", `{"preferredSingleSignOnMode":"oidc"}`: "preferredSingleSignOnMode"} {
		if _, message := c.failure(rw, "PATCH", principal, body, 400); message != "Invalid value specified for property '"+name+"' of resource." {
			t.Fatal(body, message)
		}
	}
	for body, name := range map[string]string{`{"api":{"x":1}}`: "api.x", `{"web":{"x":1}}`: "web.x"} {
		if _, message := c.failure(rw, "PATCH", object, body, 400); message != "Property '"+name+"' is not supported by this directory." {
			t.Fatal(body, message)
		}
	}

	// An identifier names one application.
	other := c.enterprise(rw, "Moon phases")
	const second = "https://tides.example/saml"
	if found, ok := d.SAMLApplicationByIdentifier(second); !ok || found.AppID != app.client {
		t.Fatal("the second identifier does not name the application", found)
	}
	c.call(rw, "PATCH", "/v1.0/applications/"+other.object, `{"identifierUris":["urn:moon:one","`+second+`"]}`, 400)
	expect("/v1.0/applications/"+other.object+"?$select=identifierUris", map[string]any{"identifierUris": []any{}})
	if _, message := c.failure(rw, "PATCH", "/v1.0/applications/"+other.object, `{"identifierUris":["urn:tides:one"]}`, 400); !strings.Contains(message, "already exists") {
		t.Fatal(message)
	}
	c.call(rw, "PATCH", object, `{"identifierUris":["urn:tides:one"]}`, 204)
	c.call(rw, "PATCH", object, `{"identifierUris":[]}`, 204)
	c.call(rw, "PATCH", "/v1.0/applications/"+other.object, `{"identifierUris":["urn:tides:one"]}`, 204)

	// A filter finds the application by its client ID, with any projection.
	list := c.call(ro, "GET", "/v1.0/applications?"+url.Values{"$filter": {"appId eq '" + other.client + "'"}, "$select": {"id,identifierUris"}}.Encode(), nil, 200)["value"]
	if !reflect.DeepEqual(list, []any{map[string]any{"id": other.object, "identifierUris": []any{"urn:tides:one"}}}) {
		t.Fatal("application list", list)
	}
	for _, query := range []string{object + "?$select=replyUrls", principal + "?$select=identifierUris", object + "?$select=keyCredentials", object + "?$select=appRoleAssignmentRequired"} {
		c.call(ro, "GET", query, nil, 400)
	}
}

// The ranges are those of RFC 3987, without private characters, tags and
// characters that Unicode never assigns. This directory refuses spaces too.
func TestInternationalCharacters(t *testing.T) {
	for r, permitted := range map[rune]bool{0x9F: false, 0xA0: false, 0xA1: true, 0xD7FB: true, 0xD7FF: true, 0xE000: false, 0xF8FF: false, 0xF900: true, 0xFDCF: true, 0xFDD0: false, 0xFDEF: false, 0xFDF0: true,
		0xFFEF: true, 0xFFF0: false, 0xFFFD: false, 0x10000: true, 0x1FFFD: true, 0x1FFFE: false, 0x1FFFF: false, 0x20000: true, 0xDFFFD: true, 0xDFFFE: false, 0xE0000: false, 0xE0FFF: false, 0xE1000: true,
		0xEFFFD: true, 0xEFFFE: false, 0xF0000: false, 0x10FFFD: false} {
		if identifierURI("urn:"+string(r)) != permitted {
			t.Errorf("%U: want %v", r, permitted)
		}
	}
}

// Every address goes through every member, by a request and by the check of
// stored settings.
func TestSignOnAddresses(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "directory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	d, admin, err := Open(store.Database())
	if err != nil {
		t.Fatal(err)
	}
	c := operator{t, d, admin}
	app := c.enterprise(admin, "Lagoon")
	object, principal := "/v1.0/applications/"+app.object, "/v1.0/servicePrincipals/"+app.principal
	const none, identifier, page, redirect = 0, 1, 2, 3 // Each one includes those before it.
	for address, use := range map[string]int{
		"urn:tides:one": identifier, "api://client/v1": identifier, "api://host:8080/a:b@c//d%C3?e/f?g#h/?": identifier, "api://\u6f6e/v1": identifier, "api://[2001:db8::1]:1/": identifier,
		"api:///v1": identifier, "app:/orders//a": identifier, "a+b-c.d:x": identifier, "urn:\u6f6e": identifier, "ftp://tides.example/": identifier,
		"https://xn--bcher-kva.example/acs": page, "https://a.XN--BCHER-KVA/acs": page, "http://tides.example/acs": page, "https://[2001:db8::1]:65535/": page,
		"https://tides.example/a!b": page, "https://tides.example/a$b": page, "https://tides.example/a'b": page, "https://tides.example/a(b": page, "https://tides.example/a)b": page, "https://tides.example/a,b": page, "https://tides.example/a;b": page,
		"https://tides.example/a*b": page, "https://tides.example/#a": page, "https://192.0.2.1/": redirect, "http://127.0.0.1/acs": redirect,
		"https://tides.example": redirect, "HTTPS://Tides.example:1/a?b=%c3%89&c": redirect, "http://localhost:9000/in": redirect, "http://LocalHost:9000/in": redirect,
		"urn:" + strings.Repeat("\u6f6e", 252): identifier, "urn:" + strings.Repeat("\u6f6e", 253): none,
		"https://a.example/" + strings.Repeat("a", 238): redirect, "https://a.example/" + strings.Repeat("a", 239): none,
		"https://a.example/\u6f6e\u200d\U0001F600\U000EFFFD": redirect, "https://a.example/\U0001FFFD\U00020000": redirect, "https://axn--b.example/acs": redirect,

		"api://a@b@c/v1": none, "api://a@b/v1": none, "api://%FF.example/v1": none, "api://%41.example/v1": none, "api://a:1:2/v1": none, "api://a:b/v1": none, "api://[::1]a/v1": none, "api://[::1/v1": none, "api://[127.0.0.1]/v1": none, "api://[1::2::3]/": none,
		"api://": none, "urn:": none, "urn": none, "//tides.example/": none, "1a:b": none, "urn:a b": none, "urn:a%4": none, "urn:a#b#c": none, "urn:[a]": none, `urn:a\b`: none, "urn:a\"b": none,
		"https://tides.example/a~b": redirect, "http://a..b/": none, "http://tides.example:0/": none,
		"https://a@tides.example/": none, "https://:1/": none, "https:///acs": none, "https:acs": none, "https://tides.example:/": none, "https://tides.example:0/": none, "https://a.123/acs": none,
		"https://b.\u212a.example/": none, "https://a.example/\U0001FFFE": none, "https://a.example/\U000AFFFF": none, "https://a.example/\U000E0001": none, "https://a.example/\U000E0100": none, "https://a.example/\U000F0000": none,
		"https://a.example/\ue000": none, "https://a.example/\ufdd0": none, "https://a.example/\ufff0": none, "https://a.example/\u0085": none, "https://a.example/\u0081": none, "https://a.example/\u2028": none, "https://a.example/\u200e": none, "https://a.example/\u202e": none,
	} {
		for _, member := range []struct {
			path, name string
			needs      int
			list       bool
		}{{object, "identifierUris", identifier, true}, {object, "web.homePageUrl", page, false}, {principal, "loginUrl", page, false}, {object, "web.redirectUris", redirect, true}, {principal, "replyUrls", redirect, true}} {
			var value any = address
			if member.list {
				value = []string{address}
			}
			name, status := strings.TrimPrefix(member.name, "web."), 400
			body := map[string]any{name: value}
			if name != member.name {
				body = map[string]any{"web": body}
			}
			if use >= member.needs {
				status = 204
			}
			before := c.call(admin, "GET", member.path, nil, 200)
			c.call(admin, "PATCH", member.path, body, status)
			if status == 400 && !reflect.DeepEqual(c.call(admin, "GET", member.path, nil, 200), before) {
				t.Fatalf("a refusal of %q changed %s", address, member.name)
			}
			var stored settings
			switch name {
			case "identifierUris":
				stored.Identifiers = []string{address}
			case "homePageUrl":
				stored.HomePage = address
			case "loginUrl":
				stored.LoginURL = address
			default:
				stored.RedirectURIs = []string{address}
			}
			text, _ := json.Marshal(stored)
			if err := new(settings).load(string(text)); (err == nil) != (status == 204) {
				t.Fatalf("stored %s %q: %v", member.name, address, err)
			}
		}
		c.call(admin, "PATCH", object, `{"web":{"redirectUris":[]}}`, 204)
	}
}

func TestSignOnSettingsStorage(t *testing.T) {
	file := filepath.Join(t.TempDir(), "directory.db")
	open := func() (*core.Store, operator) {
		t.Helper()
		store, err := core.New(file)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		d, admin, err := Open(store.Database())
		if err != nil {
			t.Fatal(err)
		}
		return store, operator{t, d, admin}
	}
	store, c := open()
	app := c.enterprise(c.admin, "Orchard")
	object := "/v1.0/applications/" + app.object
	// The table of a database that an earlier release created.
	if _, err := store.Database().Exec(`ALTER TABLE entra_saml DROP COLUMN settings`); err != nil {
		t.Fatal(err)
	}
	c.call(c.admin, "PATCH", object, `{"identifierUris":["urn:orchard"]}`, 503)
	if got := c.call(c.admin, "GET", object+"?$select=identifierUris", nil, 200)["identifierUris"].([]any); len(got) != 0 {
		t.Fatal("a change that was not stored became visible")
	}
	_, c = open()
	if c.call(c.admin, "GET", object, nil, 200)["displayName"] != "Orchard" {
		t.Fatal("lost application of the earlier release")
	}
	c.call(c.admin, "PATCH", object, `{"identifierUris":["urn:orchard"],"groupMembershipClaims":"None","api":{"requestedAccessTokenVersion":1},"web":{"redirectUris":["https://orchard.example/acs"],"homePageUrl":"https://orchard.example/"}}`, 204)
	c.call(c.admin, "PATCH", "/v1.0/servicePrincipals/"+app.principal, `{"loginUrl":"https://orchard.example/in"}`, 204)
	read := func() []map[string]any {
		return []map[string]any{c.call(c.admin, "GET", object, nil, 200), c.call(c.admin, "GET", "/v1.0/servicePrincipals/"+app.principal, nil, 200)}
	}
	c.call(c.admin, "PATCH", object, `{"api":{"requestedAccessTokenVersion":2}}`, 204)
	want := read()
	if want[1]["loginUrl"] != "https://orchard.example/in" || want[0]["groupMembershipClaims"] != "None" {
		t.Fatal("settings", want)
	}
	store, c = open()
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reopened\n got %v\nwant %v", got, want)
	}
	if found, ok := c.d.SAMLApplicationByIdentifier("urn:orchard"); !ok || found.AppID != app.client {
		t.Fatal("identifier lost")
	}
	for _, damaged := range []string{`[]`, `{"requestedAccessTokenVersion":3}`, `{"requestedAccessTokenVersion":-1}`, `{"identifierUris":["orchard"]}`, `{"redirectUris":["http://orchard.example/"]}`,
		`{"groupMembershipClaims":"Everyone"}`, `{"homePageUrl":"orchard"}`, `{"loginUrl":"orchard"}`,
		// The next change would silently drop or rewrite these.
		`null`, `{"tags":["x"]}`, `{"IdentifierUris":["urn:orchard"]}`, `{"requestedAccessTokenVersion":0}`, `{"identifierUris":[]}`, `{"loginUrl":"https://a.example/","loginUrl":"https://b.example/"}`,
		`{"identifierUris":["urn:orchard","urn:orchard"]}`, `{"redirectUris":["https://潮.example/acs"]}`,
		`{"identifierUris":["https://:9443/acs"]}`, `{"identifierUris":["urn:orchard:%zz"]}`, `{"identifierUris":["urn:orchard:<a>"]}`, `{"loginUrl":"https://-orchard.example/"}`, `{"redirectUris":["https://orchard.example/acs?x=%zz"]}`} {
		if _, err := store.Database().Exec(`UPDATE entra_saml SET settings=?`, damaged); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Open(store.Database()); err == nil {
			t.Fatal("opened damaged settings", damaged)
		}
	}
}

func TestOpenRefusesDuplicateIdentifiers(t *testing.T) {
	store, err := core.New(filepath.Join(t.TempDir(), "directory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	db := store.Database()
	d, admin, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	c := operator{t, d, admin}
	one := c.enterprise(admin, "One")
	two := c.enterprise(admin, "Two")
	// A generated ID can have digits only, which have no case.
	one.client = "0a1b2c3d-0000-4000-8000-00000000abcd"
	if _, err := db.Exec(`UPDATE entra_saml SET client=? WHERE object=?`, one.client, one.object); err != nil {
		t.Fatal(err)
	}
	// A lookup would find both of them, because it ignores the case.
	for _, client := range []string{strings.ToUpper(one.client), "", "two"} {
		if _, err := db.Exec(`UPDATE entra_saml SET client=? WHERE object=?`, client, two.object); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Open(db); err == nil {
			t.Fatal("stored client ID", client)
		}
	}
	if _, err := db.Exec(`UPDATE entra_saml SET client=? WHERE object=?`, two.client, two.object); err != nil {
		t.Fatal(err)
	}
	// SQLite keeps the same characters as text and as bytes next to each other.
	for _, column := range []string{"object", "client", "name", "principal", "role", "assignment", "settings"} {
		var before string
		if err := db.QueryRow(`SELECT ` + column + ` FROM entra_saml WHERE rowid=2`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE entra_saml SET ` + column + `=CAST((SELECT ` + column + ` FROM entra_saml WHERE rowid=1) AS BLOB) WHERE rowid=2`); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Open(db); err == nil {
			t.Fatal("bytes in the column", column)
		}
		if _, err := db.Exec(`UPDATE entra_saml SET `+column+`=? WHERE rowid=2`, before); err != nil {
			t.Fatal(err)
		}
	}
	current, admin, err := Open(db)
	if err != nil {
		t.Fatal(err)
	}
	c = operator{t, current, admin}
	policy := func(name string) string {
		return c.call(admin, "POST", "/v1.0/policies/claimsMappingPolicies", map[string]any{"displayName": name, "isOrganizationDefault": false, "definition": []string{
			`{"ClaimsMappingPolicy":{"Version":1,"IncludeBasicClaimSet":"true","ClaimsSchema":[{"Source":"user","ID":"objectid","SamlClaimType":"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/nameidentifier"}]}}`}}, 201)["id"].(string)
	}
	first, second := policy("First"), policy("Second")
	if _, err := db.Exec(`UPDATE entra_claims SET id=CAST(? AS BLOB) WHERE id=?`, first, second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Open(db); err == nil {
		t.Fatal("bytes as a policy ID")
	}
	if _, err := db.Exec(`UPDATE entra_claims SET id=? WHERE typeof(id)='blob'`, second); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"name", "definition"} {
		if _, err := db.Exec(`UPDATE entra_claims SET `+column+`=CAST(`+column+` AS BLOB) WHERE id=?`, first); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Open(db); err == nil {
			t.Fatal("bytes in a policy", column)
		}
		if _, err := db.Exec(`UPDATE entra_claims SET `+column+`=CAST(`+column+` AS TEXT) WHERE id=?`, first); err != nil {
			t.Fatal(err)
		}
	}
	// The last of two references would win. An earlier writer without foreign
	// keys could leave them.
	if _, err := db.Exec(`PRAGMA foreign_keys=OFF`); err != nil {
		t.Fatal(err)
	}
	for _, rows := range []string{`(?1,?2),(CAST(?1 AS BLOB),?3),(?4,?3)`, `(CAST(?1 AS BLOB),?3),(?1,?2),(?4,?3)`, `(?1,CAST(?2 AS BLOB)),(?4,?3)`} {
		if _, err := db.Exec(`INSERT INTO entra_claim_refs VALUES`+rows, one.object, first, second, two.object); err != nil {
			t.Fatal(rows, err)
		}
		if _, _, err := Open(db); err == nil {
			t.Fatal("bytes in a reference", rows)
		}
		if _, err := db.Exec(`DELETE FROM entra_claim_refs`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO entra_claim_refs VALUES(?,?)`, one.object, first); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		t.Fatal(err)
	}
	if again, _, err := Open(db); err != nil || again.apps[one.object].policy != first {
		t.Fatal(err)
	}
	for settings, valid := range map[string]bool{`'{"identifierUris":["urn:same"]}'`: false, `'{"identifierUris":["urn:'||rowid||'","urn:same"]}'`: false, `'{"identifierUris":["urn:'||rowid||'","urn:same:'||rowid||'"]}'`: true} {
		if _, err := db.Exec(`UPDATE entra_saml SET settings=` + settings); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Open(db); (err == nil) != valid {
			t.Fatal("identifiers of two applications", settings, err)
		}
	}
}

func TestUserAssignmentBothWays(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	sp, writer := c.newClient(writeApplications)
	plain := writer()
	c.consent(sp, AppRoleAssignmentReadWriteAll, 201)
	assigner := writer()
	app, other := c.enterprise(plain, "Harbour"), c.enterprise(plain, "Lighthouse")
	path := "/v1.0/servicePrincipals/" + app.principal
	user := "/v1.0/users/" + d.user
	body := func() map[string]any {
		return map[string]any{"principalId": d.user, "principalType": "User", "resourceId": app.principal, "appRoleId": app.role}
	}
	row := func(created map[string]any) map[string]any {
		return map[string]any{"id": created["id"], "principalId": d.user, "principalType": "User", "principalDisplayName": "Synthetic user",
			"resourceId": app.principal, "resourceDisplayName": "Harbour", "appRoleId": app.role}
	}
	for _, collection := range []string{"/appRoleAssignments", "/appRoleAssignedTo"} {
		t.Run(collection, func(t *testing.T) {
			c := operator{t, d, admin}
			c.call(plain, "POST", path+collection, body(), 403)
			for member, value := range map[string]any{"principalId": id(), "principalType": "Group", "resourceId": other.principal, "appRoleId": other.role} {
				wrong := body()
				wrong[member] = value
				status := 400
				if member == "principalType" && collection == "/appRoleAssignments" {
					wrong["principalId"] = id() // Neither the user nor a permission of the service principal.
					status = 403
				}
				c.call(assigner, "POST", path+collection, wrong, status)
			}
			extra := body()
			extra["note"] = "x"
			c.call(assigner, "POST", path+collection, extra, 400)
			c.call(assigner, "POST", path+collection+"/"+id(), body(), 403)
			c.call(assigner, "POST", path+"/memberOf", body(), 403)
			c.call(assigner, "PUT", path+collection, body(), 403)
			if rows := c.call(assigner, "GET", user+"/appRoleAssignments", nil, 200)["value"].([]any); len(rows) != 0 {
				t.Fatal("refused assignment appeared")
			}
			created := c.call(assigner, "POST", path+collection, body(), 201)
			if !reflect.DeepEqual(created, row(created)) {
				t.Fatal("assignment", created)
			}
			for _, repeat := range []string{"/appRoleAssignments", "/appRoleAssignedTo"} {
				if code, message := c.failure(assigner, "POST", path+repeat, body(), 400); code != "Request_BadRequest" || !strings.Contains(message, "Permission being assigned already exists") {
					t.Fatal(code, message)
				}
			}
			for _, list := range []string{path + "/appRoleAssignedTo", user + "/appRoleAssignments"} {
				if rows := c.call(assigner, "GET", list, nil, 200)["value"]; !reflect.DeepEqual(rows, []any{row(created)}) {
					t.Fatal(list, rows)
				}
			}
			// The service principal is the resource of this assignment, not
			// its principal.
			if rows := c.call(assigner, "GET", path+"/appRoleAssignments", nil, 200)["value"].([]any); len(rows) != 0 {
				t.Fatal("outgoing assignments", rows)
			}
			c.call(plain, "DELETE", path+"/appRoleAssignedTo/"+created["id"].(string), nil, 403)
			c.call(assigner, "DELETE", path+"/appRoleAssignedTo/"+created["id"].(string), nil, 204)
			c.call(assigner, "DELETE", path+"/appRoleAssignedTo/"+created["id"].(string), nil, 404)
			short := body()
			delete(short, "principalType")
			again := c.call(assigner, "POST", path+collection, short, 201)
			c.call(assigner, "DELETE", path+"/appRoleAssignedTo/"+again["id"].(string), nil, 204)
		})
	}
	// Assigning users never lets a client extend its own permissions.
	c.call(assigner, "POST", "/v1.0/servicePrincipals/"+sp+"/appRoleAssignments", map[string]string{"principalId": sp, "resourceId": d.GraphID, "appRoleId": UserReadAll}, 403)
}

func TestTenantReads(t *testing.T) {
	const organizationRead = "498476ce-e0fe-48b0-b801-37ba7e2685c6" // From the permission reference of Graph.
	d, admin := New()
	c := operator{t, d, admin}
	client := func(consents ...string) (string, string) {
		sp, reader := c.newClient(readApplications)
		for _, consent := range consents {
			c.consent(sp, consent, 201)
			c.consent(sp, consent, 409)
		}
		return sp, reader()
	}
	const domains = "/v1.0/organization?$select=verifiedDomains"
	user := "/v1.0/users/" + d.user
	// Each read needs its own consent, and no other consent stands in for it.
	reads := map[string][]string{organizationRead: {domains, "/v1.0/organization/" + d.TenantID}, UserReadAll: {user, "/v1.0/users"}, AppRoleAssignmentReadWriteAll: {user + "/appRoleAssignments"}}
	tokens := map[string]string{}
	for consent := range reads {
		_, tokens[consent] = client(consent)
	}
	_, bare := client()
	for consent, paths := range reads {
		for _, path := range paths {
			c.call(bare, "GET", path, nil, 403)
			for held, token := range tokens {
				status := 403
				if held == consent {
					status = 200
				}
				c.call(token, "GET", path, nil, status)
			}
		}
	}
	// A token keeps the consents of the moment when it was issued.
	growing, reader := c.newClient(readApplications)
	for consent, paths := range reads {
		before := reader()
		c.consent(growing, consent, 201)
		after := reader()
		for _, path := range paths {
			c.call(before, "GET", path, nil, 403)
			c.call(after, "GET", path, nil, 200)
		}
	}
	sp, all := client(organizationRead, UserReadAll, AppRoleAssignmentReadWriteAll)
	organization, users, assigner := tokens[organizationRead], tokens[UserReadAll], tokens[AppRoleAssignmentReadWriteAll]
	for _, tc := range []struct {
		token, path string
		status      int
	}{
		{admin, domains, 404}, {"", domains, 401}, {organization, "/v1.0/organization/" + id(), 404},
		{organization, "/v1.0/organization/" + d.TenantID + "/branding", 404},
		{organization, "/v1.0/organization?$select=verifiedDomains,verifiedDomains", 400},
		{organization, "/v1.0/organization?$select=technicalNotificationMails", 400},
		{organization, "/v1.0/organization?$filter=id", 400}, {organization, domains + "&$select=id", 400}, {organization, domains + "&$top=1", 400},
		{admin, user, 404}, {users, "/v1.0/users/" + id(), 404}, {users, "/v1.0/users/" + d.TenantID, 404}, {all, "/v1.0/organization/" + d.user, 404},
		{users, user + "/memberOf", 404}, {users, user + "?$select=id,userType", 200}, {users, user + "?$select=passwordProfile", 400},
		{assigner, user + "/appRoleAssignments?$top=1", 400}, {assigner, "/v1.0/users/" + id() + "/appRoleAssignments", 404},
	} {
		c.call(tc.token, "GET", tc.path, nil, tc.status)
	}
	mail := c.call(users, "GET", user, nil, 200)["userPrincipalName"].(string)
	if got := c.call(users, "GET", "/v1.0/users/"+strings.ToUpper(mail)+"?$select=id,userType", nil, 200); !reflect.DeepEqual(got, map[string]any{"id": d.user, "userType": "Member"}) {
		t.Fatal("user by principal name", got)
	}
	// Clients may escape the @ of a principal name, and nothing else.
	escaped := "/v1.0/users/" + strings.Replace(mail, "@", "%40", 1)
	if got := c.call(users, "GET", escaped, nil, 200); got["id"] != d.user {
		t.Fatal("user by escaped principal name", got)
	}
	c.call(assigner, "GET", escaped+"/appRoleAssignments", nil, 200)
	for path, status := range map[string]int{"/v1.0/users/" + strings.Replace(mail, "@", "%2540", 1): 404, escaped + "%2FappRoleAssignments": 400, "/v1.0/organization%40": 400} {
		c.call(users, "GET", path, nil, status)
	}
	c.call(users, "DELETE", escaped, nil, 400)
	got := c.call(organization, "GET", domains, nil, 200)["value"]
	_, domain, _ := strings.Cut(mail, "@")
	if !reflect.DeepEqual(got, []any{map[string]any{"verifiedDomains": []any{map[string]any{"capabilities": "Email", "isDefault": true, "isInitial": true, "name": domain, "type": "Managed"}}}}) {
		t.Fatal("verified domains", got)
	}
	if got := c.call(organization, "GET", "/v1.0/organization/"+d.TenantID+"?$select=id,displayName", nil, 200); !reflect.DeepEqual(got, map[string]any{"id": d.TenantID, "displayName": "Synthetic directory"}) {
		t.Fatal("organization", got)
	}
	seen, ids := map[any]bool{}, map[any]bool{}
	for _, item := range c.call(all, "GET", "/v1.0/servicePrincipals/"+sp+"/appRoleAssignments", nil, 200)["value"].([]any) {
		g := item.(map[string]any)
		seen[g["appRoleId"]], ids[g["id"]] = true, true
		if g["resourceId"] != d.GraphID || g["principalId"] != sp {
			t.Fatal("permission", g)
		}
	}
	if len(seen) != 4 || !seen[organizationRead] || len(ids) != 4 || ids[nil] {
		t.Fatal("permission readback", seen, ids)
	}
	// The assignments of the user are in the order of their IDs.
	for i := range 8 {
		app := c.enterprise(admin, fmt.Sprint("Shelf ", i))
		c.call(admin, "POST", "/v1.0/servicePrincipals/"+app.principal+"/appRoleAssignedTo", map[string]string{"principalId": d.user, "resourceId": app.principal, "appRoleId": app.role}, 201)
	}
	var order []string
	for _, item := range c.call(assigner, "GET", user+"/appRoleAssignments", nil, 200)["value"].([]any) {
		order = append(order, item.(map[string]any)["id"].(string))
	}
	if len(order) != 8 || !slices.IsSorted(order) {
		t.Fatal("order of the assignments", order)
	}
}

func TestClientDeletesEnterpriseApplications(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	_, reader := c.newClient(readApplications)
	_, writer := c.newClient(writeApplications)
	ro, rw := reader(), writer()
	app := c.enterprise(rw, "Greenhouse")
	path := "/v1.0/applications/" + app.object
	c.call(ro, "DELETE", path, nil, 403)
	c.call(rw, "DELETE", path+"?$select=id", nil, 400)
	for method, status := range map[string]int{"POST": 404, "PUT": 400} {
		c.call(rw, method, path, nil, 403)
		c.call(admin, method, path, nil, status)
	}
	for _, a := range d.apps {
		if a.TemplateID == "" {
			c.call(rw, "DELETE", "/v1.0/applications/"+a.ID, nil, 403)
		}
	}
	// A registration without credentials and permissions belongs to the operator too.
	plain := "/v1.0/applications/" + c.call(admin, "POST", "/v1.0/applications", `{"displayName":"Plain"}`, 201)["id"].(string)
	c.call(rw, "DELETE", plain, nil, 403)
	c.call(rw, "GET", plain, nil, 200)
	c.call(admin, "DELETE", plain, nil, 204)
	c.call(rw, "DELETE", path, nil, 204)
	c.call(rw, "DELETE", path, nil, 404)
	c.call(rw, "GET", "/v1.0/servicePrincipals/"+app.principal, nil, 404)
	if len(d.apps) != 2 {
		t.Fatal("registrations changed")
	}
	// The template does not matter once the operator trusts the application.
	for name, trust := range map[string]func(enterpriseApp){
		"credentials": func(a enterpriseApp) {
			c.call(admin, "POST", "/v1.0/applications/"+a.object+"/addPassword", `{"passwordCredential":{"displayName":"x"}}`, 200)
		},
		"permission": func(a enterpriseApp) { c.consent(a.principal, readApplications, 201) },
	} {
		trusted := c.enterprise(rw, name)
		trust(trusted)
		c.call(admin, "DELETE", "/v1.0/applications/"+trusted.object, `{}`, 400)
		c.call(rw, "DELETE", "/v1.0/applications/"+trusted.object, nil, 403)
		c.call(admin, "DELETE", "/v1.0/applications/"+trusted.object, nil, 204)
	}
}

// The first permission of an application is one for applications. It marks the
// application as trusted, so no other permission can come before it.
func TestFirstPermissionIsForApplications(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	_, writer := c.newClient(writeApplications)
	for _, role := range []string{OrganizationReadAll, UserReadAll, UserInviteAll, AppRoleAssignmentReadWriteAll, PolicyReadAll, PolicyReadWriteApplicationConfiguration} {
		app := c.enterprise(admin, "Orchard")
		c.consent(app.principal, role, 409)
		first := c.consent(app.principal, readApplications, 201)
		for _, wrong := range []map[string]string{{"principalId": id()}, {"principalId": d.user}, {"resourceId": app.principal}, {"appRoleId": id()}} {
			body := map[string]string{"principalId": app.principal, "resourceId": d.GraphID, "appRoleId": role}
			maps.Copy(body, wrong)
			c.call(admin, "POST", "/v1.0/servicePrincipals/"+app.principal+"/appRoleAssignments", body, 400)
		}
		second := c.consent(app.principal, role, 201)
		c.consent(app.principal, role, 409)
		// The list has the IDs that the client got at creation.
		rows := c.call(admin, "GET", "/v1.0/servicePrincipals/"+app.principal+"/appRoleAssignments", nil, 200)["value"]
		if !reflect.DeepEqual(rows, []any{first, second}) || first["appRoleId"] != readApplications || second["appRoleId"] != role || second["id"] == nil || second["id"] == first["id"] {
			t.Fatal("listed permissions", rows, "created", first, second)
		}
		c.call(writer(), "DELETE", "/v1.0/applications/"+app.object, nil, 403)
	}
}

// A binding of a deleted application, another tenant or another user is empty.
func TestSAMLAccessEndsWithTheApplication(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	app := c.enterprise(admin, "Ferry")
	path := "/v1.0/servicePrincipals/" + app.principal
	created := c.call(admin, "POST", path+"/addTokenSigningCertificate", map[string]any{"displayName": "CN=Ferry"}, 200)
	c.call(admin, "PATCH", path, map[string]any{"preferredTokenSigningKeyThumbprint": created["thumbprint"], "preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true}, 204)
	c.call(admin, "POST", path+"/appRoleAssignedTo", map[string]string{"principalId": d.user, "resourceId": app.principal, "appRoleId": app.role}, 201)
	bound, err := d.BindSAML(app.principal)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := bound.SigningCertificate(); err != nil || !bound.Allows(d.TenantID, d.user) || bound.Allows(d.user, d.user) || bound.Allows(d.TenantID, d.TenantID) {
		t.Fatal("access", err)
	}
	c.call(admin, "DELETE", "/v1.0/applications/"+app.object, nil, 204)
	if _, _, err := bound.SigningCertificate(); err == nil || bound.Allows(d.TenantID, d.user) {
		t.Fatal("a deleted application still signs in")
	}
}

func TestSAMLApplicationLookup(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	app := c.enterprise(admin, "Ferry")
	app.client = "0a1b2c3d-0000-4000-8000-00000000abcd" // A generated ID can have digits only.
	d.apps[app.object].AppID = app.client
	c.call(admin, "PATCH", "/v1.0/applications/"+app.object, `{"identifierUris":["urn:ferry"],"web":{"redirectUris":["https://127.0.0.1:9443/acs"]}}`, 204)
	registration := c.call(admin, "POST", "/v1.0/applications", `{"displayName":"Client"}`, 201)["appId"].(string)
	for name, find := range map[string]func() (SAMLApplication, bool){
		"client":     func() (SAMLApplication, bool) { return d.SAMLApplication(app.client) },
		"upper case": func() (SAMLApplication, bool) { return d.SAMLApplication(strings.ToUpper(app.client)) },
		"identifier": func() (SAMLApplication, bool) { return d.SAMLApplicationByIdentifier("urn:ferry") },
	} {
		found, ok := find()
		if !ok || found.AppID != app.client || found.Name != "Ferry" || !reflect.DeepEqual(found.ReplyURLs, []string{"https://127.0.0.1:9443/acs"}) || found.Assigned || found.Signer != nil || found.Certificate != nil {
			t.Fatal(name, found, ok)
		}
		found.ReplyURLs[0] = "https://changed.example/"
		if again, _ := find(); again.ReplyURLs[0] != "https://127.0.0.1:9443/acs" {
			t.Fatal("a snapshot changed the directory")
		}
	}
	if _, ok := d.SAMLApplication(registration); ok {
		t.Fatal("a plain registration is not a SAML application")
	}
	for _, uri := range []string{"", "urn:Ferry", "urn:ferry/", app.client} {
		if _, ok := d.SAMLApplicationByIdentifier(uri); ok {
			t.Fatal("identifier", uri)
		}
	}

	// One lookup holds one state. Only the signer asks the directory again.
	path := "/v1.0/servicePrincipals/" + app.principal
	issue := func() {
		t.Helper()
		created := c.call(admin, "POST", path+"/addTokenSigningCertificate", map[string]any{"displayName": "CN=Ferry"}, 200)
		c.call(admin, "PATCH", path, map[string]any{"preferredTokenSigningKeyThumbprint": created["thumbprint"], "preferredSingleSignOnMode": "saml", "appRoleAssignmentRequired": true}, 204)
	}
	sign := func(a SAMLApplication) error {
		_, err := a.Signer.Sign(rand.Reader, make([]byte, 32), crypto.SHA256)
		return err
	}
	issue()
	assignment := c.call(admin, "POST", path+"/appRoleAssignedTo", map[string]string{"principalId": d.user, "resourceId": app.principal, "appRoleId": app.role}, 201)["id"].(string)
	policy := c.call(admin, "POST", "/v1.0/policies/claimsMappingPolicies", map[string]any{"displayName": "ID", "isOrganizationDefault": false, "definition": []string{
		`{"ClaimsMappingPolicy":{"Version":1,"IncludeBasicClaimSet":"true","ClaimsSchema":[{"Source":"user","ID":"objectid","SamlClaimType":"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/nameidentifier"}]}}`}}, 201)["id"].(string)
	c.call(admin, "POST", path+"/claimsMappingPolicies/$ref", map[string]string{"@odata.id": "https://graph.microsoft.com/v1.0/policies/claimsMappingPolicies/" + policy}, 204)
	found, _ := d.SAMLApplicationByIdentifier("urn:ferry")
	if !found.Assigned || !found.Mapping.ObjectIDAsSubject || len(found.Certificate) == 0 || sign(found) != nil {
		t.Fatal("complete application", found.Assigned, found.Mapping)
	}
	issue()
	if next, _ := d.SAMLApplicationByIdentifier("urn:ferry"); bytes.Equal(next.Certificate, found.Certificate) || sign(next) != nil {
		t.Fatal("the lookup does not follow the certificate")
	}
	if sign(found) == nil {
		t.Fatal("an earlier lookup still signs with the replaced certificate")
	}
	// Nobody signs in with the claims of a policy that does not exist.
	attached := d.apps[app.object].policy
	d.apps[app.object].policy = "missing"
	bound, err := d.BindSAML(app.principal)
	if next, _ := d.SAMLApplicationByIdentifier("urn:ferry"); err != nil || next.Assigned || bound.Allows(d.TenantID, d.user) {
		t.Fatal("signs in without the attached policy", err)
	}
	d.apps[app.object].policy = attached
	if !bound.Allows(d.TenantID, d.user) {
		t.Fatal("does not sign in with the attached policy")
	}
	c.call(admin, "DELETE", path+"/appRoleAssignedTo/"+assignment, nil, 204)
	// The policy stays attached to the application without the assignment.
	if next, _ := d.SAMLApplicationByIdentifier("urn:ferry"); next.Assigned || !next.Mapping.ObjectIDAsSubject || next.Signer == nil {
		t.Fatal("the lookup does not follow the assignment")
	}
}

func TestCertificateClockSkew(t *testing.T) {
	d, admin := New()
	now := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)
	d.now = func() time.Time { return now }
	c := operator{t, d, admin}
	path := "/v1.0/servicePrincipals/" + c.enterprise(admin, "Bridge").principal + "/addTokenSigningCertificate"
	for _, tc := range []struct {
		ahead  time.Duration
		status int
	}{{5 * time.Minute, 200}, {5*time.Minute + time.Second, 400}} {
		c.call(admin, "POST", path, map[string]any{"displayName": "CN=Bridge", "endDateTime": now.AddDate(3, 0, 0).Add(tc.ahead)}, tc.status)
	}
}

// lockProbe is a client. It looks whether the directory is free while it
// receives an answer.
type lockProbe struct {
	*httptest.ResponseRecorder
	d    *Directory
	busy bool
}

func (p *lockProbe) look() {
	if p.d.mu.TryLock() {
		p.d.mu.Unlock()
	} else {
		p.busy = true
	}
}
func (p *lockProbe) WriteHeader(status int) { p.look(); p.ResponseRecorder.WriteHeader(status) }
func (p *lockProbe) Write(b []byte) (int, error) {
	p.look()
	return p.ResponseRecorder.Write(b)
}

func TestSlowClientsLeaveTheDirectoryFree(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	app := c.enterprise(admin, "Ford")
	for _, tc := range []struct {
		token, method, path, media, body string
		status                           int
	}{
		{admin, "GET", "/v1.0/applications", "", "", 200}, {admin, "GET", "/v1.0/servicePrincipals", "", "", 200},
		{admin, "GET", "/v1.0/policies/claimsMappingPolicies", "", "", 200}, {admin, "GET", "/v1.0/applications/none", "", "", 404},
		{admin, "PATCH", "/v1.0/applications/" + app.object, "application/json", `{"displayName":"Ferry"}`, 204},
		{admin, "PATCH", "/v1.0/servicePrincipals/" + app.principal, "application/json", `{"tags":[]}`, 400},
		{admin, "POST", "/v1.0/applications", "application/json", `{"displayName":"Weir"}`, 201},
		{"wrong", "GET", "/v1.0/applications", "", "", 401},
		{"", "POST", "/" + d.TenantID + "/oauth2/v2.0/token", "application/x-www-form-urlencoded", "client_id=x", 400},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		r.Header.Set("Content-Type", tc.media)
		p := &lockProbe{ResponseRecorder: httptest.NewRecorder(), d: d}
		d.ServeHTTP(p, r)
		if p.busy || p.Code != tc.status || (p.Body.Len() == 0) != (tc.status == 204) {
			t.Fatal(tc.method, tc.path, p.Code, p.Body, "directory busy:", p.busy)
		}
		media := "application/json"
		if tc.status == 204 {
			media = ""
		}
		if h := p.Result().Header; h.Get("Content-Type") != media || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != "no-store" {
			t.Fatal(tc.method, tc.path, h)
		}
	}
}

func TestGraphErrorCodes(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	_, reader := c.newClient(readApplications)
	ro := reader()
	for _, tc := range []struct {
		token, method, path string
		body                any
		status              int
		code                string
	}{
		{"", "GET", "/v1.0/applications", nil, 401, "InvalidAuthenticationToken"},
		{ro, "POST", instantiatePath, `{"displayName":"x"}`, 403, "Authorization_RequestDenied"},
		{ro, "GET", "/v1.0/applications/" + id(), nil, 404, "Request_ResourceNotFound"},
		{ro, "GET", "/v1.0/applications?$expand=owners", nil, 400, "Request_BadRequest"},
	} {
		if code, _ := c.failure(tc.token, tc.method, tc.path, tc.body, tc.status); code != tc.code {
			t.Fatalf("%d is %s, want %s", tc.status, code, tc.code)
		}
	}
	for status, code := range map[int]string{http.StatusConflict: "Conflict", http.StatusTooManyRequests: "TooManyRequests", http.StatusServiceUnavailable: "ServiceUnavailable"} {
		w := httptest.NewRecorder()
		refuse(w, status)
		if w.Code != status || !strings.Contains(w.Body.String(), `"code":"`+code+`"`) || !strings.Contains(w.Body.String(), `"message":"Directory request refused."`) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	c.call(admin, "DELETE", "/v1.0/servicePrincipals/"+id(), nil, 400)
	for target, status := range map[string]int{"/v1.0/applications": 200, "/v1.0/applications?": 400, "https://graph.example/v1.0/applications": 400,
		"/v1.0/applications?$select=id" + strings.Repeat("&", 2048-len("$select=id")): 200, "/v1.0/applications?$select=id" + strings.Repeat("&", 2049-len("$select=id")): 400} {
		for headers := range 2 {
			r := httptest.NewRequest("GET", target, nil)
			for range headers + 1 {
				r.Header.Add("Authorization", "Bearer "+ro)
			}
			w := httptest.NewRecorder()
			if d.ServeHTTP(w, r); w.Code != status && headers == 0 || w.Code != 400 && headers == 1 {
				t.Fatal(len(target), headers, w.Code, w.Body)
			}
		}
	}
}

// Each setting is needed for a sign-in, also with an assigned user and a
// selected certificate.
func TestSAMLSignInNeedsEachSetting(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	for name, settings := range map[string][2]string{
		"mode":       {`{"preferredSingleSignOnMode":"saml"}`, `{"appRoleAssignmentRequired":true}`},
		"assignment": {`{"appRoleAssignmentRequired":true}`, `{"preferredSingleSignOnMode":"saml"}`},
	} {
		app := c.enterprise(admin, name)
		path := "/v1.0/servicePrincipals/" + app.principal
		created := c.call(admin, "POST", path+"/addTokenSigningCertificate", map[string]any{"displayName": "CN=Ferry"}, 200)
		c.call(admin, "PATCH", path, map[string]any{"preferredTokenSigningKeyThumbprint": created["thumbprint"]}, 204)
		c.call(admin, "POST", path+"/appRoleAssignedTo", map[string]string{"principalId": d.user, "resourceId": app.principal, "appRoleId": app.role}, 201)
		bound, err := d.BindSAML(app.principal)
		if err != nil {
			t.Fatal(err)
		}
		for step, body := range settings {
			c.call(admin, "PATCH", path, body, 204)
			a, ok := d.SAMLApplication(app.client)
			if !ok || a.Signer == nil {
				t.Fatal("no selected certificate", name)
			}
			_, refused := a.Signer.Sign(rand.Reader, make([]byte, 32), crypto.SHA256)
			if complete := step == 1; a.Assigned != complete || bound.Allows(d.TenantID, d.user) != complete || (refused == nil) != complete {
				t.Fatal(name, "step", step, a.Assigned, refused)
			}
		}
	}
}

// null removes a value. A member that is not in the request keeps it.
func TestApplicationClearsOptionalSettings(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	path := "/v1.0/applications/" + c.enterprise(admin, "Dune").object
	c.call(admin, "PATCH", path, `{"groupMembershipClaims":"ApplicationGroup","api":{"requestedAccessTokenVersion":2},"web":{"homePageUrl":"https://dune.example/"}}`, 204)
	read := func() [3]any {
		got := c.call(admin, "GET", path+"?$select=groupMembershipClaims,api,web", nil, 200)
		return [3]any{got["groupMembershipClaims"], got["api"].(map[string]any)["requestedAccessTokenVersion"], got["web"].(map[string]any)["homePageUrl"]}
	}
	want := [3]any{"ApplicationGroup", 2.0, "https://dune.example/"}
	if got := read(); got != want {
		t.Fatal(got)
	}
	for i, body := range []string{`{"groupMembershipClaims":null}`, `{"api":{"requestedAccessTokenVersion":null}}`, `{"web":{"homePageUrl":null}}`} {
		c.call(admin, "PATCH", path, body, 204)
		if want[i] = nil; read() != want {
			t.Fatal(body, read())
		}
	}
}
