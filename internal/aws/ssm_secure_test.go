package aws

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestSSMSecureStringRestartAndReadSurfaces(t *testing.T) {
	g := ssmBatchFixture(t)
	const region = "us-east-1"
	const name = "/example/item"
	const text = "synthetic-value-1"
	key := bytes.Repeat([]byte{42}, 32)
	install := func() {
		p, err := NewParameterStoreWithKey(g.Store.Database(), key)
		if err != nil {
			t.Fatal(err)
		}
		g.Parameters = p
	}
	call := func(op, body string, code int) string {
		t.Helper()
		w := ssmBatchHTTP(g, context.Background(), region, "", op, body)
		if w.Code != code {
			t.Fatalf("%s status %d, expected %d", op, w.Code, code)
		}
		return w.Body.String()
	}
	const put = `{"Name":"/example/item","Type":"SecureString","Value":"synthetic-value-1"}`
	call("PutParameter", put, 400)
	install()
	call("PutParameter", put, 200)
	call("PutParameter", put, 400)
	call("PutParameter", `{"Name":"/example/item","Type":"String","Overwrite":true,"Value":"downgrade"}`, 400)
	call("PutParameter", `{"Name":"/example/item","Type":"SecureString","KeyId":"custom","Value":"abc"}`, 400)
	call("PutParameter", `{"Name":"/example/regular","Type":"String","Value":"ordinary"}`, 200)
	var path, stored string
	db := g.Store.Database()
	if err := db.QueryRow("SELECT value FROM aws_ssm_parameters WHERE name=?", name).Scan(&stored); err != nil || stored == "" || strings.Contains(stored, text) {
		t.Fatal("secure row was not sealed")
	}
	if err := db.QueryRow("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&path); err != nil {
		t.Fatal(err)
	}
	if err := g.Store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	g.Store = reopened
	g.Identities = core.NewIdentities(reopened)
	for _, k := range [][]byte{nil, bytes.Repeat([]byte{25}, 32)} {
		if _, err := NewParameterStoreWithKey(reopened.Database(), k); err == nil {
			t.Fatal("reopened with a missing or incorrect key")
		}
	}
	install()
	for _, v := range []struct{ op, body string }{
		{"GetParameter", `{"Name":"/example/item"}`}, {"GetParameters", `{"Names":["/example/item","/example/regular"]}`},
		{"GetParametersByPath", `{"Path":"/example","Recursive":true}`},
	} {
		masked := call(v.op, v.body, 200)
		if strings.Contains(masked, text) || !strings.Contains(masked, stored) {
			t.Fatal(v.op, "did not return ciphertext by default")
		}
		plain := call(v.op, strings.TrimSuffix(v.body, "}")+`,"WithDecryption":true}`, 200)
		if !strings.Contains(plain, text) || strings.Contains(plain, stored) {
			t.Fatal(v.op, "failed to decrypt")
		}
	}
	metadata := call("DescribeParameters", "{}", 200)
	if strings.Contains(metadata, text) || strings.Contains(metadata, stored) || !strings.Contains(metadata, "SecureString") {
		t.Fatal("invalid metadata projection")
	}
	w := ssmBatchHTTP(g, context.Background(), region, "unknown", "GetParameter", `{"Name":"/example/item","WithDecryption":true}`)
	if w.Code != 403 || strings.Contains(w.Body.String(), text) {
		t.Fatal("denied request returned a value")
	}
	if got := call("PutParameter", `{"Name":"/example/item","Overwrite":true,"Value":"replacement"}`, 200); !strings.Contains(got, `"Version":2`) {
		t.Fatal("expected second version")
	}
	var got struct{ Parameter Parameter }
	if json.Unmarshal([]byte(call("GetParameter", `{"Name":"/example/item","WithDecryption":true}`, 200)), &got) != nil || got.Parameter.Value != "replacement" || got.Parameter.Type != "SecureString" {
		t.Fatal("implicit type lost on update")
	}
	if _, err := reopened.Database().Exec("UPDATE aws_ssm_parameters SET value=? WHERE name=?", stored, name); err != nil {
		t.Fatal(err)
	}
	call("GetParameter", `{"Name":"/example/item","WithDecryption":true}`, 500)
	call("DeleteParameter", `{"Name":"/example/item"}`, 200)
	call("GetParameter", `{"Name":"/example/item","WithDecryption":true}`, 400)
}

func TestSSMSecureStringIdentityAndBounds(t *testing.T) {
	g := ssmBatchFixture(t)
	s, err := NewParameterStoreWithKey(g.Store.Database(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	const name = "/test"
	const region = "us-east-1"
	for _, n := range []int{0, 4097} {
		if _, err := s.Put(region, name, "SecureString", strings.Repeat("x", n), nil, false); err == nil {
			t.Fatal("invalid size accepted")
		}
	}
	if _, err := s.Put(region, name, "SecureString", strings.Repeat("x", 4096), nil, false); err != nil {
		t.Fatal(err)
	}
	p, err := s.Get(region, name)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"name", "region", "version", "ciphertext"} {
		q, r := p, region
		switch change {
		case "name":
			q.Name = "test"
		case "region":
			r = "eu-west-1"
		case "version":
			q.Version++
		case "ciphertext":
			q.Value = q.Value[1:]
		}
		if s.reveal(r, &q) == nil {
			t.Fatal("accepted modified", change)
		}
	}
	if err := s.reveal(region, &p); err != nil || len(p.Value) != 4096 {
		t.Fatal("maximum size failed")
	}
}

func TestSSMSecureStringDefaultKeyDeny(t *testing.T) {
	g := ssmBatchFixture(t)
	store, err := NewParameterStoreWithKey(g.Store.Database(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	g.Parameters = store
	const put = `{"Name":"/fixture/item","Value":"test-value","Type":"SecureString","KeyId":"alias/aws/ssm","Overwrite":true}`
	call := func(principal, op, body string, code int) string {
		t.Helper()
		r := ssmBatchHTTP(g, context.Background(), "us-east-1", principal, op, body)
		if r.Code != code || code != 200 && strings.Contains(r.Body.String(), "test-value") {
			t.Fatal(op, r.Code)
		}
		return r.Body.String()
	}
	allowed := core.Statement{Effect: "Allow", Action: core.StringList{"ssm:*"}, Resource: core.StringList{"*"}}
	for _, scope := range []string{"*", "arn:aws:kms:us-east-1:000000000000:key/*"} {
		policy := core.Policy{Version: "2012-10-17", Statement: core.Statements{allowed, {Effect: "Deny", Action: core.StringList{"kms:Decrypt", "kms:Encrypt"}, Resource: core.StringList{scope}}}}
		if err := g.Identities.Set("limited", policy); err != nil {
			t.Fatal(err)
		}
		if err := g.Identities.Set("reader", core.Policy{Version: "2012-10-17", Statement: core.Statements{allowed}}); err != nil {
			t.Fatal(err)
		}
		call("reader", "PutParameter", put, 200)
		call("limited", "PutParameter", put, 403)
		if got := call("limited", "GetParameter", `{"Name":"/fixture/item"}`, 200); strings.Contains(got, "test-value") {
			t.Fatal("plaintext returned by default")
		}
		for _, req := range []struct{ op, input string }{
			{"GetParameter", `{"Name":"/fixture/item","WithDecryption":true}`},
			{"GetParameters", `{"Names":["/fixture/item"],"WithDecryption":true}`},
			{"GetParametersByPath", `{"Path":"/fixture","WithDecryption":true}`},
		} {
			call("limited", req.op, req.input, 403)
			if !strings.Contains(call("reader", req.op, req.input, 200), "test-value") {
				t.Fatal("expected service key decryption", req.op)
			}
		}
	}
}
