package server

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestSESInvalidSubmissionPreservesEnvelopes(t *testing.T) {
	c, db, closeDB := openSinkDB(t, filepath.Join(t.TempDir(), "owner.db"), "a")
	defer closeDB()
	peer, pdb, closePeer := openSinkDB(t, filepath.Join(t.TempDir(), "peer.db"), "b")
	defer closePeer()
	for _, client := range []sesDomainClient{c, peer} {
		seedMailDomain(client)
		localSend(client, sesTestInbox, true, 200)
	}
	before, foreign := sesRecoveryFrame(t, db), sesRecoveryFrame(t, pdb)
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"invalid-sender", func(m map[string]any) { m["FromEmailAddress"] = "Example <sender@owned.test>" }},
		{"multiple-recipients", func(m map[string]any) {
			m["Destination"] = map[string]any{"ToAddresses": []string{sesTestInbox, sesTestInbox}}
		}},
		{"ambiguous-content", func(m map[string]any) {
			m["Content"].(map[string]any)["Template"] = map[string]any{"TemplateName": "other", "TemplateData": "{}"}
		}},
		{"template-arn", func(m map[string]any) {
			m["Content"] = map[string]any{"Template": map[string]any{"TemplateArn": "arn:aws:ses:us-east-1:000000000000:template/other", "TemplateData": "{}"}}
		}},
		{"bad-template-name", func(m map[string]any) {
			m["Content"] = map[string]any{"Template": map[string]any{"TemplateName": "bad/name", "TemplateData": "{}"}}
		}},
		{"message-headers", func(m map[string]any) {
			m["Content"].(map[string]any)["Simple"].(map[string]any)["Headers"] = []any{map[string]any{"Name": "Subject", "Value": "other"}}
		}},
		{"missing-subject-data", func(m map[string]any) {
			m["Content"].(map[string]any)["Simple"].(map[string]any)["Subject"] = map[string]any{"Charset": "UTF-8"}
		}},
		{"missing-body-parts", func(m map[string]any) {
			m["Content"].(map[string]any)["Simple"].(map[string]any)["Body"] = map[string]any{}
		}},
		{"wrong-body-charset", func(m map[string]any) {
			m["Content"].(map[string]any)["Simple"].(map[string]any)["Body"] = map[string]any{"Text": map[string]any{"Data": "test", "Charset": "us-ascii"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m map[string]any
			if err := json.Unmarshal(localSendBody(sesTestInbox, true), &m); err != nil {
				t.Fatal(err)
			}
			tc.change(m)
			encoded, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			out := c.call("ses", "POST", sesSendPath, string(encoded), 400)
			if bytes.Contains(out, []byte("MessageId")) || before != sesRecoveryFrame(t, db) {
				t.Fatal("refused message produced a receipt")
			}
		})
	}
	for _, tc := range []struct{ name, body string }{
		{"too-deep", strings.Repeat("[", 26) + `"leaf"` + strings.Repeat("]", 26)},
		{"too-many-values", `{"x":[` + strings.Repeat("0,", 4096) + "0]}"},
		{"duplicate", `{"FromEmailAddress":"first@owned.test","FromEmailAddress":"second@owned.test"}`},
		{"null-array-element", `{"Destination":{"ToAddresses":[null]}}`},
		{"unterminated", `{"Destination":{"ToAddresses":[1`},
		{"second-value", string(localSendBody(sesTestInbox, true)) + ` {}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := c.call("ses", "POST", sesSendPath, tc.body, 400)
			if bytes.Contains(out, []byte("MessageId")) || before != sesRecoveryFrame(t, db) {
				t.Fatal("malformed input affected storage")
			}
		})
	}
	const subject = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA界"
	valid := strings.Replace(string(localSendBody(sesTestInbox, true)), "ようこそ", subject, 1)
	var receipt struct {
		ID string `json:"MessageId"`
	}
	if err := json.Unmarshal(c.call("ses", "POST", sesSendPath, valid, 200), &receipt); err != nil || !sesSinkMessageID.MatchString(receipt.ID) {
		t.Fatal("missing accepted id", err)
	}
	verifyLocalMIME(t, c.call("", "GET", sesSinkEast+"/"+receipt.ID+"/content", "", 200), receipt.ID, subject, "{{untouched}}", "<i>body</i>")
	if len(localSinkSummary(c)) != 2 || foreign != sesRecoveryFrame(t, pdb) {
		t.Fatal("expected one additional local delivery and unchanged peer")
	}
}

func TestSESCanonicalOperatorReceiptRoutes(t *testing.T) {
	c, db, closeDB := openSinkDB(t, filepath.Join(t.TempDir(), "owner.db"), "a")
	defer closeDB()
	seedMailDomain(c)
	id := localSend(c, sesTestInbox, true, 200)
	target := sesSinkEast + "/" + id
	before := sesRecoveryFrame(t, db)
	for _, tc := range []struct {
		method, route, body string
		want                int
	}{
		{"GET", strings.Replace(target, "us-east-1", "us-east-2", 1), "", 404},
		{"GET", sesSinkEast + "/BadID", "", 404},
		{"GET", target + "/metadata", "", 404},
		{"GET", target + "?include=content", "", 400},
		{"GET", target, "{}", 400},
		{"POST", target, "", 405},
		{"DELETE", target + "/content", "", 405},
		{"DELETE", sesSinkEast, "", 405},
	} {
		out := c.call("", tc.method, tc.route, tc.body, tc.want)
		if bytes.Contains(out, []byte(id)) || bytes.Contains(out, []byte("MIME-Version")) {
			t.Fatal("invalid route disclosed receipt")
		}
	}
	if before != sesRecoveryFrame(t, db) {
		t.Fatal("noncanonical inspection changed the database")
	}
	verifyLocalMIME(t, c.call("", "GET", target+"/content", "", 200), id, "ようこそ", "{{untouched}}", "<i>body</i>")
}
