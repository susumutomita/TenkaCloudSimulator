package server

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/driver"
)

const sesIdentityRoute = "/v2/email/identities"
const sesTestInbox = "inbox@inbox.ses.test"

func sesRecoveryFrame(t *testing.T, db *sql.DB) string {
	t.Helper()
	var extra string
	err := db.QueryRow(`SELECT json_array(
 (SELECT json_group_array(json_array(name,seq) ORDER BY name) FROM sqlite_sequence WHERE name LIKE 'aws_ses_%'),
 (SELECT json_group_array(json_array(id,name,reference,comment) ORDER BY id) FROM aws_route53_zones),
 (SELECT json_group_array(json_array(region,kind,parent,id,name,arn,document,tags,seq,generation) ORDER BY seq) FROM aws_catalog_resources WHERE service='sesv2'))`).Scan(&extra)
	if err != nil {
		t.Fatal(err)
	}
	return sinkFrame(t, db) + extra
}

type sesStatementFault struct {
	operation, point     string
	action               sqlite3.AuthorizerActionCode
	table, column, after string
}

func (f sesStatementFault) arm(t *testing.T, db *sql.DB) func() {
	t.Helper()
	configure := func(fn func(*sqlite3.Conn) error) {
		t.Helper()
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if err := conn.Raw(func(raw any) error { return fn(raw.(driver.Conn).Raw()) }); err != nil {
			t.Fatal(err)
		}
	}
	active, fired := f.after == "", false
	configure(func(c *sqlite3.Conn) error {
		c.UpdateHook(func(_ sqlite3.AuthorizerActionCode, _, table string, _ int64) {
			if table == f.after {
				active = true
			}
		})
		return c.SetAuthorizer(func(action sqlite3.AuthorizerActionCode, table, column, _, _ string) sqlite3.AuthorizerReturnCode {
			if active && action == f.action && table == f.table && (f.column == "" || column == f.column) {
				fired = true
				return sqlite3.AUTH_DENY
			}
			return sqlite3.AUTH_OK
		})
	})
	return func() {
		t.Helper()
		configure(func(c *sqlite3.Conn) error { c.UpdateHook(nil); return c.SetAuthorizer(nil) })
		if !fired {
			t.Fatal("SQLite did not encounter the nominated fault", f)
		}
	}
}

func TestSESStorageFailureRecovery(t *testing.T) {
	const identities = "aws_ses_domain_identities"
	const messages = "aws_ses_sink_messages"
	const inbox = "aws_ses_local_inbox"
	const zones = "aws_route53_zones"
	const records = "aws_route53_records"
	peer, pdb, closePeer := openSinkDB(t, filepath.Join(t.TempDir(), "peer.db"), "b")
	defer closePeer()
	seedMailDomain(peer)
	localSend(peer, sesTestInbox, true, 200)
	foreign := sesRecoveryFrame(t, pdb)
	for _, f := range []sesStatementFault{
		{"create", "existing", sqlite3.AUTH_READ, identities, "domain", ""},
		{"create", "count", sqlite3.AUTH_FUNCTION, "", "count", ""},
		{"create", "zone", sqlite3.AUTH_READ, zones, "id", ""},
		{"create", "insert", sqlite3.AUTH_INSERT, identities, "", ""},
		{"create", "saved-challenge", sqlite3.AUTH_READ, identities, "first_token", identities},
		{"create", "commit", sqlite3.AUTH_TRANSACTION, "COMMIT", "", identities},
		{"get", "begin", sqlite3.AUTH_TRANSACTION, "BEGIN", "", ""},
		{"get", "identity", sqlite3.AUTH_READ, identities, "first_token", ""},
		{"get", "proof", sqlite3.AUTH_READ, records, "document", ""},
		{"list", "page", sqlite3.AUTH_READ, identities, "first_token", ""},
		{"list", "proof", sqlite3.AUTH_READ, records, "document", ""},
		{"continue", "cursor", sqlite3.AUTH_READ, identities, "seq", ""},
		{"drop-identity", "delete", sqlite3.AUTH_DELETE, identities, "", ""},
		{"drop-identity", "readback", sqlite3.AUTH_READ, identities, "region", identities},
		{"send", "begin", sqlite3.AUTH_TRANSACTION, "BEGIN", "", ""},
		{"send", "source", sqlite3.AUTH_READ, identities, "first_token", ""},
		{"send", "proof", sqlite3.AUTH_READ, records, "document", ""},
		{"send", "count", sqlite3.AUTH_READ, messages, "region", ""},
		{"template", "definition", sqlite3.AUTH_READ, "aws_catalog_resources", "document", ""},
		{"send", "envelope", sqlite3.AUTH_INSERT, messages, "", ""},
		{"send", "readback", sqlite3.AUTH_READ, inbox, "mime", inbox},
		{"send", "commit", sqlite3.AUTH_TRANSACTION, "COMMIT", "", inbox},
		{"reject", "commit", sqlite3.AUTH_TRANSACTION, "COMMIT", "", messages},
		{"receipts", "list", sqlite3.AUTH_READ, messages, "sender", ""},
		{"download", "begin", sqlite3.AUTH_TRANSACTION, "BEGIN", "", ""},
		{"download", "bytes", sqlite3.AUTH_READ, inbox, "sha256", ""},
		{"download", "commit", sqlite3.AUTH_TRANSACTION, "COMMIT", "", ""},
		{"remove", "delete", sqlite3.AUTH_DELETE, messages, "", ""},
		{"remove", "readback", sqlite3.AUTH_READ, messages, "id", messages},
		{"remove", "commit", sqlite3.AUTH_TRANSACTION, "COMMIT", "", messages},
	} {
		t.Run(f.operation+"/"+f.point, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "owner.db")
			c, db, closeDB := openSinkDB(t, path, "a")
			defer func() { closeDB() }()
			seedMailDomain(c)
			c.zone("next.test", "next")
			c.call("ses", "POST", "/v2/email/templates", `{"TemplateName":"welcome","TemplateContent":{"Subject":"Hi {{who}}","Text":"body"}}`, 200)
			sibling := localSend(c, sesTestInbox, true, 200)
			id := localSend(c, sesTestInbox, true, 200)
			prior := c.call("", "GET", sesSinkEast+"/"+sibling+"/content", "", 200)
			service, method, route, body, status := "ses", "GET", sesIdentityRoute+"/owned.test", "", 200
			switch f.operation {
			case "create":
				method, route, body = "POST", sesIdentityRoute, `{"EmailIdentity":"next.test"}`
			case "list":
				route = sesIdentityRoute
			case "continue":
				c.identity("POST", "next.test", 200)
				var page struct{ NextToken string }
				if err := json.Unmarshal(c.call("ses", "GET", sesIdentityRoute+"?PageSize=1", "", 200), &page); err != nil || page.NextToken == "" {
					t.Fatal("missing cursor", err)
				}
				route = sesIdentityRoute + "?PageSize=1&NextToken=" + page.NextToken
			case "drop-identity":
				method = "DELETE"
			case "send", "template", "reject":
				recipient := sesTestInbox
				if f.operation == "reject" {
					recipient = "absent@inbox.ses.test"
				}
				method, route, body = "POST", sesSendPath, string(localSendBody(recipient, f.operation != "template"))
			case "receipts":
				service, route = "", sesSinkEast
			case "download":
				service, route = "", sesSinkEast+"/"+id+"/content"
			case "remove":
				service, method, route, status = "", "DELETE", sesSinkEast+"/"+id, 204
			}
			before := sesRecoveryFrame(t, db)
			clear := f.arm(t, db)
			failed := c.call(service, method, route, body, 500)
			clear()
			for _, key := range []string{"MessageId", "DkimAttributes", "EmailIdentities", "MIME-Version", "contentBytes", "RenderedTemplate"} {
				if bytes.Contains(failed, []byte(key)) {
					t.Fatal("storage refusal disclosed success data", key)
				}
			}
			if err := closeDB(); err != nil {
				t.Fatal(err)
			}
			c, db, closeDB = openSinkDB(t, path, "a")
			if before != sesRecoveryFrame(t, db) || foreign != sesRecoveryFrame(t, pdb) {
				t.Fatal("failed operation changed the database")
			}
			healthy := c.call(service, method, route, body, status)
			switch f.operation {
			case "create", "get":
				name, want := "owned.test", "SUCCESS"
				if f.operation == "create" {
					name, want = "next.test", "PENDING"
				}
				if got := c.identity("GET", name, 200)[0]; got != want {
					t.Fatal(got, want)
				}
			case "drop-identity":
				c.identity("GET", "owned.test", 404)
			case "send", "template", "reject":
				var receipt struct {
					MessageID string `json:"MessageId"`
				}
				if err := json.Unmarshal(healthy, &receipt); err != nil || !sesSinkMessageID.MatchString(receipt.MessageID) || receipt.MessageID == id || receipt.MessageID == sibling {
					t.Fatal("invalid retry id", err)
				}
				summary := localSinkSummary(c)
				message := summary[receipt.MessageID]
				if len(summary) != 3 {
					t.Fatal("wrong receipt count after single retry")
				}
				if f.operation == "reject" {
					if message["outcome"] != "rejected" || message["reason"] != "mailbox-not-found" {
						t.Fatal("wrong rejection")
					}
					c.call("", "GET", sesSinkEast+"/"+receipt.MessageID+"/content", "", 404)
				} else {
					raw := c.call("", "GET", sesSinkEast+"/"+receipt.MessageID+"/content", "", 200)
					if f.operation == "template" {
						verifyLocalMIME(t, raw, receipt.MessageID, "Hi visitor", "body", "")
					} else {
						verifyLocalMIME(t, raw, receipt.MessageID, "ようこそ", "{{untouched}}", "<i>body</i>")
					}
				}
			case "remove":
				c.call("", "GET", sesSinkEast+"/"+id, "", 404)
			case "download":
				verifyLocalMIME(t, healthy, id, "ようこそ", "{{untouched}}", "<i>body</i>")
			case "receipts":
				if len(localSinkSummary(c)) != 2 {
					t.Fatal("missing original receipts")
				}
			case "continue", "list":
				wanted := "owned.test"
				if f.operation == "continue" {
					wanted = "next.test"
				}
				var page struct {
					EmailIdentities []struct{ IdentityName string }
				}
				if err := json.Unmarshal(healthy, &page); err != nil || len(page.EmailIdentities) != 1 || page.EmailIdentities[0].IdentityName != wanted {
					t.Fatal("incorrect healthy page", err)
				}
			}
			if !bytes.Equal(prior, c.call("", "GET", sesSinkEast+"/"+sibling+"/content", "", 200)) || foreign != sesRecoveryFrame(t, pdb) {
				t.Fatal("retry altered sibling or peer")
			}
		})
	}
}
