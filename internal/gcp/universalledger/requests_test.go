package universalledger

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

func TestRequestsAreChecked(t *testing.T) {
	b := &bench{T: t}
	w := b.world(modeDeferred)
	base := Prefix + "projects/demo/locations"
	endpoint := base + "/" + Location + "/endpoints/" + Network
	send := func(method, path, body string) (int, string) {
		r := httptest.NewRecorder()
		b.db.Serve(b.h, r, httptest.NewRequest(method, path, strings.NewReader(body)))
		return r.Code, r.Body.String()
	}
	query := func(raw []byte) string {
		text, _ := json.Marshal(map[string]any{"serializedSignedQueryRequest": raw})
		return string(text)
	}
	for _, c := range []struct {
		code               int
		method, path, body string
		want               string
	}{
		{200, "GET", base, "", `"locationId":"us-central1"`},
		{200, "GET", base + "?pageSize=5&alt=json", "{}", `"displayName":"Iowa"`},
		{200, "GET", base + "/" + Location, "", `"displayName":"Iowa"`},
		{200, "GET", base + "/" + Location + "/endpoints", "", Network},
		{200, "GET", endpoint, "", Network},
		{400, "GET", base + "?pageSize=-1", "", "not negative"},
		{400, "GET", base + "?pageToken=a", "", "Unsupported query parameter"},
		{400, "GET", base + "?alt=json&alt=json", "", "Do not repeat"},
		{400, "GET", base + "?%zz", "", "Malformed"},
		{400, "GET", base, "[]", "takes no request body"},
		{404, "GET", Prefix + "projects", "", "no such method"},
		{404, "PUT", base, "", "no such method"},
		{403, "GET", Prefix + "projects/other/locations", "", "only to that project"},
		{404, "GET", base + "/europe-west1", "", "in " + Location + " only"},
		{404, "GET", base + "/" + Location + "/endpoints/none", "", "in " + Location + " only"},
		{501, "GET", endpoint + ":queryAccount", "", "Use queryData"},
		{501, "POST", endpoint + ":submitOperationalTransaction", "", "network snapshots"},
		{400, "POST", endpoint + ":submitTransaction", "[]", "must be a JSON object"},
		{400, "POST", endpoint + ":submitTransaction", strings.Repeat(" ", maxBody+1), "larger than"},
		{400, "POST", endpoint + ":queryData", query([]byte{1}), "not a serialized SignedQueryRequest"},
		{400, "POST", endpoint + ":queryData", query(message(1, message(9, 1))), "not a serialized SignedQueryRequest"},
		{400, "POST", endpoint + ":queryData", query(message(1, "")), "for an account or for a transaction"},
		{400, "POST", endpoint + ":queryData", query(message(1, message(1, w.ana.id, 3, message(1, w.ana.id)), 2, "x")), "expire_time"},
		{400, "POST", endpoint + ":queryData", query(message(1, message(3, message(1, w.ana.id, 2, 9999)))), "The latest round is"},
		{404, "POST", endpoint + ":queryData", query(message(1, message(3, message(1, "none")))), "does not exist"},
		{404, "POST", endpoint + ":queryData", query(message(1, message(3, message(1, w.ana.id, 2, 1)))), "does not exist in this round"},
	} {
		if code, got := send(c.method, c.path, c.body); code != c.code || !strings.Contains(got, c.want) {
			t.Errorf("%s %s %.80s: %d %s, want %d %s", c.method, c.path, c.body, code, got, c.code, c.want)
		}
	}
	raw := signed(client(w.ana, 0, 30, message(4, w.ben.id, 2, tokens(1))), client(w.ana, 0, 30, message(4, w.ben.id, 2, tokens(1))), w.ana)
	_, out := b.submit(raw)
	digest, _ := out["transactionDigestHex"].(string)
	if code, got := send("POST", endpoint+":queryData", query(message(1, message(4, message(1, digest))))); code != 200 || !strings.Contains(got, `"transactionState"`) {
		t.Errorf("the state of a transaction: %d %s", code, got)
	}
}

func TestTheOperatorKeyStartsTheLedger(t *testing.T) {
	b := &bench{T: t}
	directory := t.TempDir()
	key, other := b.newParty().public(), b.newParty().public()
	path := filepath.Join(directory, "key.pem")
	for text, want := range map[string]string{key: "", "no key": "operator key file", strings.Repeat("x", maxKey+1): "a regular file of at most"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		read, err := LoadOperatorKey(path)
		if want == "" && (err != nil || string(read) != text) || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%.20s: %v", text, err)
		}
	}
	if _, err := LoadOperatorKey(directory); err == nil {
		t.Error("a directory is no key")
	}

	db := storagefault.Open(t)
	config := Config{Project: "demo", Owner: "owner", Subject: func(context.Context) (string, bool) { return "owner", true }}
	open := func(key string) (*Handler, error) {
		config.OperatorKey = []byte(key)
		return New(db.DB, config)
	}
	if _, err := New(nil, config); err == nil {
		t.Error("a ledger needs a database")
	}
	h, err := open("")
	if err != nil || h.Enabled() {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if db.Serve(h, w, httptest.NewRequest("GET", Prefix+"projects/demo/locations", nil)); w.Code != 403 || !strings.Contains(w.Body.String(), "No local ledger exists") {
		t.Error(w.Code, w.Body)
	}
	if _, err = open("no key"); err == nil {
		t.Error("a text is no key")
	}
	if h, err = open(key); err != nil || !h.Enabled() {
		t.Fatal(err)
	}
	if h, err = open(""); err != nil || !h.Enabled() {
		t.Fatal("the ledger is gone", err)
	}
	if _, err = open(other); err == nil || !strings.Contains(err.Error(), "began with another key") {
		t.Error(err)
	}
}

func TestAccountsFollowTheirManagers(t *testing.T) {
	b := &bench{T: t}
	w := b.world(modeDeferred)
	outsider := b.newParty()
	outsider.id = b.must(w.operator, 17, message(1, outsider.public(), 5, keyPEMP256))
	account := func(id string, more ...any) []byte { return message(append([]any{3, id}, more...)...) }

	b.must(w.manager, 25, message(2, w.ana.id))
	b.fails("not active", w.ana, 30, message(4, w.ben.id, 2, tokens(1)))
	b.must(w.manager, 26, message(2, w.ana.id))
	b.must(w.ana, 30, message(4, w.ben.id, 2, tokens(1)))
	b.must(w.manager, 28, account(w.ana.id, 2, string([]byte{rolePayer})))
	b.fails("ROLE_PAYER", w.ana, 30, message(4, w.ben.id, 2, tokens(1)))
	b.must(w.manager, 27, account(w.ana.id, 2, string([]byte{rolePayer})))
	b.must(w.ana, 30, message(4, w.ben.id, 2, tokens(1)))

	b.fails("not the account manager", outsider, 25, message(2, w.ana.id))
	b.fails("is not a", w.manager, 25, message(2, w.bankA.id))
	b.fails("does not exist", w.manager, 25, message(2, "none"))
	b.fails("no default token manager", outsider, 24, message(1, b.newParty().public(), 6, keyPEMP256, 2, string([]byte{rolePayer})))
	b.fails("is not a", w.manager, 29, account(w.ana.id, 4, w.bankA.id))
	b.must(w.manager, 29, account(w.ana.id, 4, outsider.id), outsider)
	b.fails("not the account manager", w.manager, 25, message(2, w.ana.id))
	b.must(outsider, 25, message(2, w.ana.id))

	b.fails("has a clearinghouse", w.operator, 16, message(1, b.newParty().public(), 6, keyPEMP256, 5, modeDeferred))
	b.must(w.house, 20, message(3, w.bankA.id, 2, tokens(10)))
	b.fails("below the tokens", w.house, 20, message(3, w.bankA.id, 2, tokens(1000)))
	b.fails("another token manager", w.bankB, 23, message(1, tokens(1), 3, w.ana.id), w.ana)
	b.fails("largest 64-bit", w.house, 19, message(3, w.bankA.id, 2, tokens(1<<63-1)))
	b.fails("round_id", w.house, 21, message(6, w.bankA.id, 7, w.bankB.id, 3, tokens(1), 5, 9999))

	// The accounts of one currency are nothing to those of another one.
	foreign, house := b.newParty(), b.newParty()
	foreign.id = b.must(w.platform, 14, message(1, foreign.public(), 4, keyPEMP256, 5, "EUR"))
	house.id = b.must(foreign, 16, message(1, house.public(), 6, keyPEMP256, 5, modeDeferred))
	b.fails("another currency", house, 19, message(3, w.bankA.id, 2, tokens(1)))

	next := b.newParty()
	next.id = b.must(w.platform, 13, message(1, next.public(), 3, keyPEMP256))
	b.fails("not active", w.platform, 14, message(1, b.newParty().public(), 4, keyPEMP256, 5, "GBP"))
	b.must(next, 14, message(1, b.newParty().public(), 4, keyPEMP256, 5, "GBP"))
	b.fails("Sign with the key of the other slot", w.ben, 37, message(1, 1, 2, b.newParty().public(), 3, keyPEMP256))
}
