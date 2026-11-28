package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSESDomainRegionalLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner.db")
	c, db, closeDB := openSinkDB(t, path, "a")
	defer func() { closeDB() }()
	peer, pdb, closePeer := openSinkDB(t, filepath.Join(t.TempDir(), "peer.db"), "b")
	defer closePeer()
	seedMailDomain(peer)
	localSend(peer, sesTestInbox, true, 200)
	foreign := sesRecoveryFrame(t, pdb)
	var firstZone string
	for n := range 100 {
		domain := fmt.Sprintf("domain-%03d.test", n)
		zone := c.zone(domain, domain)
		if n == 0 {
			firstZone = zone
		}
		c.identity("POST", domain, 200)
	}
	// Retire one physical DNS zone to make room for the next zone. The SES
	// identity is still present, so its regional quota remains full.
	c.call("route53", "DELETE", "/2013-04-01/hostedzone/"+firstZone, "", 200)
	c.zone("candidate.test", "candidate")
	before := sesRecoveryFrame(t, db)
	const candidate = `{"EmailIdentity":"candidate.test"}`
	out := c.call("ses", "POST", sesIdentityRoute, candidate, 400)
	if !bytes.Contains(out, []byte("100 per region")) {
		t.Fatalf("wrong limit: %s", out)
	}
	if err := closeDB(); err != nil {
		t.Fatal(err)
	}
	c, db, closeDB = openSinkDB(t, path, "a")
	if before != sesRecoveryFrame(t, db) || foreign != sesRecoveryFrame(t, pdb) {
		t.Fatal("refusal changed owner/peer")
	}
	checkCount := func(c sesDomainClient, n int) {
		t.Helper()
		var page struct {
			EmailIdentities []struct{ IdentityName string }
			NextToken       string
		}
		if err := json.Unmarshal(c.call("ses", "GET", sesIdentityRoute, "", 200), &page); err != nil || len(page.EmailIdentities) != n || page.NextToken != "" {
			t.Fatal("incorrect regional count", len(page.EmailIdentities), err)
		}
	}
	checkCount(c, 100)
	west := c
	west.region = "us-west-2"
	westTokens := west.identity("POST", "candidate.test", 200)
	c.identity("DELETE", "domain-000.test", 200)
	eastTokens := c.identity("POST", "candidate.test", 200)
	if strings.Join(westTokens[1:], ",") == strings.Join(eastTokens[1:], ",") {
		t.Fatal("two registrations returned same challenge")
	}
	checkCount(c, 100)
	checkCount(west, 1)
	if foreign != sesRecoveryFrame(t, pdb) {
		t.Fatal("peer changed")
	}
}

func TestSESPersistedProjectionRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner.db")
	c, db, closeDB := openSinkDB(t, path, "a")
	defer func() { closeDB() }()
	peer, pdb, closePeer := openSinkDB(t, filepath.Join(t.TempDir(), "peer.db"), "b")
	defer closePeer()
	for _, client := range []sesDomainClient{c, peer} {
		seedMailDomain(client)
		localSend(client, sesTestInbox, true, 200)
	}
	id := localSend(c, sesTestInbox, true, 200)
	original := c.call("", "GET", sesSinkEast+"/"+id+"/content", "", 200)
	healthy, foreign := sesRecoveryFrame(t, db), sesRecoveryFrame(t, pdb)
	const getDomain = sesIdentityRoute + "/owned.test"
	const proofName = "SELECT first_token||'._domainkey.owned.test.' FROM aws_ses_domain_identities WHERE domain='owned.test'"
	var first, second, zone, rr, accepted string
	if err := db.QueryRow("SELECT first_token,second_token,zone_id FROM aws_ses_domain_identities WHERE domain='owned.test'").Scan(&first, &second, &zone); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT document FROM aws_route53_records WHERE name=(" + proofName + ")").Scan(&rr); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT accepted_at FROM aws_ses_sink_messages WHERE id=?", id).Scan(&accepted); err != nil {
		t.Fatal(err)
	}
	type inspection struct{ service, path string }
	ident := []inspection{{"ses", getDomain}, {"ses", sesIdentityRoute}}
	receipt := []inspection{{"", sesSinkEast}, {"", sesSinkEast + "/" + id}, {"", sesSinkEast + "/" + id + "/content"}}
	for _, tc := range []struct {
		name, stmt string
		bad, good  any
		arg        string
		checks     []inspection
	}{
		{"missing-zone", "UPDATE aws_ses_domain_identities SET zone_id=? WHERE domain=?", "", zone, "owned.test", ident},
		{"duplicate-selectors", "UPDATE aws_ses_domain_identities SET second_token=? WHERE domain=?", first, second, "owned.test", ident},
		{"invalid-selector", "UPDATE aws_ses_domain_identities SET second_token=? WHERE domain=?", "BAD", second, "owned.test", ident},
		{"malformed-cname", "UPDATE aws_route53_records SET document=? WHERE name=?", "{", rr, first + "._domainkey.owned.test.", ident},
		{"wrong-cname-owner", "UPDATE aws_route53_records SET document=? WHERE name=?", strings.Replace(rr, first+"._domainkey.owned.test.", "other.owned.test.", 1), rr, first + "._domainkey.owned.test.", ident},
		{"invalid-receipt-time", "UPDATE aws_ses_sink_messages SET accepted_at=? WHERE id=?", "invalid", accepted, id, receipt},
		{"false-delivery-reason", "UPDATE aws_ses_sink_messages SET reason=? WHERE id=?", "mailbox-not-found", "", id, receipt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.t = t
			mutate := func(v any) {
				t.Helper()
				r, err := db.Exec(tc.stmt, v, tc.arg)
				if err != nil {
					t.Fatal(err)
				}
				n, err := r.RowsAffected()
				if n != 1 || err != nil {
					t.Fatal(n, err)
				}
			}
			mutate(tc.bad)
			damaged := sesRecoveryFrame(t, db)
			if damaged == healthy {
				t.Fatal("fault did not change physical row")
			}
			for _, read := range tc.checks {
				out := c.call(read.service, "GET", read.path, "", 500)
				if bytes.Contains(out, []byte(first)) || bytes.Contains(out, []byte("EmailIdentities")) || bytes.Contains(out, []byte("MIME-Version")) || bytes.Contains(out, []byte(id)) {
					t.Fatal("failure returned saved data")
				}
			}
			if tc.checks[0].service == "ses" {
				localSend(c, sesTestInbox, true, 500)
			}
			if err := closeDB(); err != nil {
				t.Fatal(err)
			}
			c, db, closeDB = openSinkDB(t, path, "a")
			if damaged != sesRecoveryFrame(t, db) || foreign != sesRecoveryFrame(t, pdb) {
				t.Fatal("failed read altered stored rows")
			}
			mutate(tc.good)
			if healthy != sesRecoveryFrame(t, db) || c.identity("GET", "owned.test", 200)[0] != "SUCCESS" || !bytes.Equal(original, c.call("", "GET", sesSinkEast+"/"+id+"/content", "", 200)) {
				t.Fatal("repaired rows did not recover")
			}
		})
	}
}

func TestSESDeleteAndCreateMustReadBackOwnedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "owner.db")
	c, db, closeDB := openSinkDB(t, path, "a")
	defer func() { closeDB() }()
	peer, pdb, closePeer := openSinkDB(t, filepath.Join(t.TempDir(), "peer.db"), "b")
	defer closePeer()
	seedMailDomain(c)
	seedMailDomain(peer)
	localSend(peer, sesTestInbox, true, 200)
	sibling := localSend(c, sesTestInbox, true, 200)
	stableMIME := c.call("", "GET", sesSinkEast+"/"+sibling+"/content", "", 200)
	c.zone("new.test", "extra")
	c.zone("retire.test", "to-retire")
	c.identity("POST", "retire.test", 200)
	rejected := localSend(c, "absent@inbox.ses.test", true, 200)
	const identityCols = "seq,region,domain,zone_id,marker,first_token,second_token,third_token"
	const messageCols = "seq,region,id,sender,recipient,template,accepted_at,outcome,reason"
	const newID = "new.test"
	for _, v := range []struct {
		name, trigger, service, method, route, body string
		success                                     int
	}{
		{"challenge-substitution", `AFTER INSERT ON aws_ses_domain_identities BEGIN UPDATE aws_ses_domain_identities SET zone_id='retired' WHERE seq=NEW.seq; END`, "ses", "POST", sesIdentityRoute, `{"EmailIdentity":"new.test"}`, 200},
		{"identity-survives-delete", "AFTER DELETE ON aws_ses_domain_identities BEGIN INSERT INTO aws_ses_domain_identities(" + identityCols + ") VALUES(OLD." + strings.ReplaceAll(identityCols, ",", ",OLD.") + "); END", "ses", "DELETE", sesIdentityRoute + "/retire.test", "", 200},
		{"receipt-survives-delete", "AFTER DELETE ON aws_ses_sink_messages BEGIN INSERT INTO aws_ses_sink_messages(" + messageCols + ") VALUES(OLD." + strings.ReplaceAll(messageCols, ",", ",OLD.") + "); END", "", "DELETE", sesSinkEast + "/" + rejected, "", 204},
	} {
		t.Run(v.name, func(t *testing.T) {
			c.t = t
			before, foreign := sesRecoveryFrame(t, db), sesRecoveryFrame(t, pdb)
			if _, err := db.Exec("CREATE TRIGGER retain_wrong_state " + v.trigger); err != nil {
				t.Fatal(err)
			}
			out := c.call(v.service, v.method, v.route, v.body, 500)
			if bytes.Contains(out, []byte("DkimAttributes")) || bytes.Contains(out, []byte(rejected)) {
				t.Fatal("invalid acknowledgment")
			}
			if err := closeDB(); err != nil {
				t.Fatal(err)
			}
			c, db, closeDB = openSinkDB(t, path, "a")
			if before != sesRecoveryFrame(t, db) || foreign != sesRecoveryFrame(t, pdb) {
				t.Fatal("failed operation changed stored data")
			}
			if _, err := db.Exec("DROP TRIGGER retain_wrong_state"); err != nil {
				t.Fatal(err)
			}
			c.call(v.service, v.method, v.route, v.body, v.success)
			switch v.name {
			case "challenge-substitution":
				c.identity("GET", newID, 200)
			case "identity-survives-delete":
				c.identity("GET", "retire.test", 404)
			default:
				c.call("", "GET", sesSinkEast+"/"+rejected, "", 404)
			}
			if !bytes.Equal(stableMIME, c.call("", "GET", sesSinkEast+"/"+sibling+"/content", "", 200)) || foreign != sesRecoveryFrame(t, pdb) {
				t.Fatal("sibling or peer changed")
			}
		})
	}
}

func TestSESRegionalMailboxRefusesCorruptOverLimitList(t *testing.T) {
	c, db, closeDB := openSinkDB(t, filepath.Join(t.TempDir(), "owner.db"), "a")
	defer closeDB()
	seedMailDomain(c)
	for range 100 {
		localSend(c, "absent@inbox.ses.test", true, 200)
	}
	before := localSinkSummary(c)
	// A legacy file containing 101 otherwise individually valid rows cannot be
	// represented by this endpoint. Returning the first 100 would hide damage.
	const bogus = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	r, err := db.Exec(`INSERT INTO aws_ses_sink_messages(region,id,sender,recipient,template,accepted_at,outcome,reason) SELECT region,?,sender,recipient,template,accepted_at,outcome,reason FROM aws_ses_sink_messages ORDER BY seq LIMIT 1`, bogus)
	if err != nil {
		t.Fatal(err)
	}
	var seq int64
	if seq, err = r.LastInsertId(); err != nil {
		t.Fatal(err)
	}
	damaged := sesRecoveryFrame(t, db)
	if out := c.call("", "GET", sesSinkEast, "", 500); bytes.Contains(out, []byte("messages")) || damaged != sesRecoveryFrame(t, db) {
		t.Fatal("overfull list returned partial data")
	}
	c.call("", "DELETE", sesSinkEast+"/"+bogus, "", 204)
	after := localSinkSummary(c)
	var allocator, highestKept int64
	if err := db.QueryRow("SELECT seq,(SELECT max(seq) FROM aws_ses_sink_messages) FROM sqlite_sequence WHERE name='aws_ses_sink_messages'").Scan(&allocator, &highestKept); err != nil {
		t.Fatal(err)
	}
	if allocator != seq || highestKept+1 != seq || len(after) != 100 || !reflect.DeepEqual(before, after) {
		t.Fatal("operator cleanup changed an existing receipt or reused its sequence")
	}
}
