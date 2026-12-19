package aws

import (
	"encoding/xml"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestNativeIAMAccessKeyManagement(t *testing.T) {
	db, s3 := s3TestState(t)
	roles, err := NewIAMRoleStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	if err := InitIAMAccessKeySchema(db.Database()); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{Store: db, S3: s3, Roles: roles, Identities: core.NewIdentities(db)}
	call := func(action, principal string, fields url.Values, want int) string {
		t.Helper()
		fields.Set("Action", action)
		fields.Set("Version", "2010-05-08")
		r := httptest.NewRequest("POST", "/", strings.NewReader(fields.Encode()))
		r.Header.Set("X-Simulator-Service", "iam")
		r.Header.Set("X-Simulator-Principal", principal)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: status %d, want %d: %s", action, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	for _, user := range []string{"Alpha", "Beta"} {
		call("CreateUser", "", url.Values{"UserName": {user}}, 200)
	}
	call("CreateUser", "", url.Values{"UserName": {"alpha"}}, 409)
	call("ListUsers", "", url.Values{"MaxItems": {"1"}}, 200)
	user := func(name string) url.Values { return url.Values{"UserName": {name}} }
	createKey := func(name string) iamAccessKey {
		t.Helper()
		var response struct {
			Key iamAccessKey `xml:"CreateAccessKeyResult>AccessKey"`
		}
		out := call("CreateAccessKey", "", user(name), 200)
		if err := xml.Unmarshal([]byte(out), &response); err != nil {
			t.Fatal(err)
		}
		if response.Key.Status != "Active" || !strings.HasPrefix(response.Key.AccessKeyId, "SIMK") || response.Key.SecretAccessKey == "" {
			t.Fatal("unexpected simulated key metadata")
		}
		return response.Key
	}
	target := createKey("Alpha")
	other := createKey("Alpha")
	createKey("Beta")
	call("CreateAccessKey", "", user("Alpha"), 409)
	call("ListAccessKeys", "", user("missing"), 404)
	fields := user("Alpha")
	fields.Set("MaxItems", "1")
	var page struct {
		Marker string       `xml:"ListAccessKeysResult>Marker"`
		Key    iamAccessKey `xml:"ListAccessKeysResult>AccessKeyMetadata>member"`
	}
	first := call("ListAccessKeys", "", fields, 200)
	if err := xml.Unmarshal([]byte(first), &page); err != nil || page.Marker == "" || page.Key.SecretAccessKey != "" {
		t.Fatal("bad first metadata page", err)
	}
	fields.Set("Marker", page.Marker)
	if last := call("ListAccessKeys", "", fields, 200); strings.Contains(last, page.Key.AccessKeyId) || strings.Contains(last, "<SecretAccessKey>") {
		t.Fatal("bad last metadata page")
	}
	call("ListAccessKeys", "", url.Values{"UserName": {"Beta"}, "Marker": {page.Marker}}, 400)
	update := func(owner, id, status string) url.Values {
		return url.Values{"UserName": {owner}, "AccessKeyId": {id}, "Status": {status}}
	}
	call("UpdateAccessKey", "nobody", update("Alpha", target.AccessKeyId, "Inactive"), 403)
	call("UpdateAccessKey", "", update("Beta", target.AccessKeyId, "Inactive"), 404)
	call("UpdateAccessKey", "", update("Alpha", target.AccessKeyId, "invalid"), 400)
	call("UpdateAccessKey", "", update("Alpha", target.AccessKeyId, "Inactive"), 200)
	call("UpdateAccessKey", "", update("Alpha", target.AccessKeyId, "Inactive"), 200)
	reopened, err := NewIAMRoleStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	g.Roles = reopened
	var listing struct {
		Keys []iamAccessKey `xml:"ListAccessKeysResult>AccessKeyMetadata>member"`
	}
	payload := call("ListAccessKeys", "", user("alpha"), 200)
	if err := xml.Unmarshal([]byte(payload), &listing); err != nil || len(listing.Keys) != 2 {
		t.Fatal("bad list after store reopened", err)
	}
	statuses := map[string]string{}
	for _, item := range listing.Keys {
		statuses[item.AccessKeyId] = item.Status
	}
	if statuses[target.AccessKeyId] != "Inactive" || statuses[other.AccessKeyId] != "Active" {
		t.Fatal("updating one key affected the wrong state")
	}
	call("UpdateAccessKey", "", update("Alpha", target.AccessKeyId, "Active"), 200)
	r := httptest.NewRequest("POST", "/", strings.NewReader("Action=ListUsers&Version=2010-05-08"))
	r.Header.Set("X-Simulator-Service", "iam")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+target.AccessKeyId+"/20261215/us-east-1/iam/aws4_request")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("metadata-issued simulator key acted as authentication")
	}
}
