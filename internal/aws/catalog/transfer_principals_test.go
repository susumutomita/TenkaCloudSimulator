package catalog

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const transferRole = "arn:aws:iam::000000000000:role/transfer-user"

func transferWire(parts ...[]byte) string {
	var blob []byte
	for _, part := range parts {
		blob = binary.BigEndian.AppendUint32(blob, uint32(len(part)))
		blob = append(blob, part...)
	}
	return base64.StdEncoding.EncodeToString(blob)
}

// transferKey generates a fresh public key of the given SSH type.
func transferKey(t *testing.T, kind string) string {
	t.Helper()
	switch kind {
	case "ssh-ed25519":
		public, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		return kind + " " + transferWire([]byte(kind), public)
	case "ssh-rsa":
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		return kind + " " + transferWire([]byte(kind), big.NewInt(int64(key.E)).Bytes(), append([]byte{0}, key.N.Bytes()...))
	}
	curve := map[string]elliptic.Curve{"ecdsa-sha2-nistp256": elliptic.P256(), "ecdsa-sha2-nistp384": elliptic.P384(), "ecdsa-sha2-nistp521": elliptic.P521()}[kind]
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	public, err := key.PublicKey.ECDH()
	if err != nil {
		t.Fatal(err)
	}
	return kind + " " + transferWire([]byte(kind), []byte(strings.TrimPrefix(kind, "ecdsa-sha2-")), public.Bytes())
}

func (h *harness) tf(op string, input map[string]any) reply {
	h.t.Helper()
	return h.tfIn("us-east-1", op, input)
}

func (h *harness) tfIn(region, op string, input map[string]any) reply {
	h.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "TransferService."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "transfer", region)
	return h.do(req)
}

func (h *harness) tfServer(input map[string]any) string {
	h.t.Helper()
	created := h.tf("CreateServer", input)
	expect(h.t, created, 200, "")
	return str(created.body["ServerId"])
}

func (h *harness) tfDirectoryServer() string {
	h.t.Helper()
	return h.tfServer(map[string]any{"IdentityProviderType": "AWS_DIRECTORY_SERVICE", "IdentityProviderDetails": map[string]any{"DirectoryId": "d-0123456789"}})
}

func (h *harness) tfDump() string {
	h.t.Helper()
	rows, err := h.db.Query("SELECT kind, parent, id, arn, document, tags, generation FROM aws_catalog_resources ORDER BY seq")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var kind, parent, id, arn, document, tags string
		var generation int64
		if err := rows.Scan(&kind, &parent, &id, &arn, &document, &tags, &generation); err != nil {
			h.t.Fatal(err)
		}
		fmt.Fprintln(&out, kind, parent, id, arn, document, tags, generation)
	}
	return out.String()
}

func transferOn(t *testing.T, db *sql.DB) *harness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC)}
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{transferFamily})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	return h
}

func TestTransferUserKeysAndTagsRoundTripOverTheWire(t *testing.T) {
	h := newHarness(t, transferFamily)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC)
	server := h.tfServer(map[string]any{})
	first := transferKey(t, "ssh-ed25519") + " alice@laptop"
	created := h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "alice", "Role": transferRole, "SshPublicKeyBody": first,
		"HomeDirectoryType": "LOGICAL", "HomeDirectory": "/", "HomeDirectoryMappings": []any{map[string]any{"Entry": "/", "Target": "/bucket/alice"}, map[string]any{"Entry": "/f", "Target": "/bucket/f.txt", "Type": "FILE"}},
		"Policy": `{"Version":"2012-10-17","Statement":[]}`, "PosixProfile": map[string]any{"Uid": 4294967295, "Gid": 0, "SecondaryGids": []any{7}},
		"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})
	expect(t, created, 200, "")
	if len(created.body) != 2 || created.body["ServerId"] != server || created.body["UserName"] != "alice" {
		t.Fatalf("create output %s", created.raw)
	}
	arn := "arn:aws:transfer:us-east-1:000000000000:user/" + server + "/alice"
	described := h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "alice"})
	expect(t, described, 200, "")
	user := described.body["User"].(map[string]any)
	keys := user["SshPublicKeys"].([]any)
	mappings := user["HomeDirectoryMappings"].([]any)
	posix := user["PosixProfile"].(map[string]any)
	if described.body["ServerId"] != server || user["Arn"] != arn || user["UserName"] != "alice" || user["Role"] != transferRole || user["HomeDirectoryType"] != "LOGICAL" || user["HomeDirectory"] != "/" ||
		user["Policy"] != `{"Version":"2012-10-17","Statement":[]}` || len(keys) != 1 || len(mappings) != 2 ||
		mappings[0].(map[string]any)["Type"] != "DIRECTORY" || mappings[1].(map[string]any)["Type"] != "FILE" ||
		posix["Uid"] != json.Number("4294967295") || posix["Gid"] != json.Number("0") || len(posix["SecondaryGids"].([]any)) != 1 ||
		len(user["Tags"].([]any)) != 1 || user["Tags"].([]any)[0].(map[string]any)["Key"] != "team" {
		t.Fatalf("user %s", described.raw)
	}
	key := keys[0].(map[string]any)
	// The JSON protocol carries a timestamp as epoch seconds with milliseconds.
	if key["SshPublicKeyBody"] != first || key["DateImported"] != json.Number("1793966400.123") || len(key) != 3 || !strings.HasPrefix(str(key["SshPublicKeyId"]), "key-") || len(str(key["SshPublicKeyId"])) != 21 {
		t.Fatalf("key %s", described.raw)
	}
	listed := h.tf("ListUsers", map[string]any{"ServerId": server})
	expect(t, listed, 200, "")
	item := listed.body["Users"].([]any)[0].(map[string]any)
	if listed.body["ServerId"] != server || listed.body["NextToken"] != nil || len(item) != 6 || item["Arn"] != arn || item["SshPublicKeyCount"] != json.Number("1") || item["HomeDirectory"] != "/" ||
		item["HomeDirectoryType"] != "LOGICAL" || item["Role"] != transferRole || item["UserName"] != "alice" {
		t.Fatalf("list %s", listed.raw)
	}
	count := func() any {
		return h.tf("DescribeServer", map[string]any{"ServerId": server}).body["Server"].(map[string]any)["UserCount"]
	}
	if count() != json.Number("1") || h.tf("ListServers", map[string]any{}).body["Servers"].([]any)[0].(map[string]any)["UserCount"] != json.Number("1") {
		t.Fatal("the server does not report its user")
	}

	// A second key of every accepted type; the same key under another comment is refused.
	h.now = h.now.Add(time.Hour)
	for _, kind := range []string{"ssh-rsa", "ecdsa-sha2-nistp256", "ecdsa-sha2-nistp384", "ecdsa-sha2-nistp521"} {
		imported := h.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "alice", "SshPublicKeyBody": transferKey(t, kind)})
		expect(t, imported, 200, "")
		if len(imported.body) != 3 || imported.body["ServerId"] != server || imported.body["UserName"] != "alice" || imported.body["SshPublicKeyId"] == key["SshPublicKeyId"] {
			t.Fatalf("%s import %s", kind, imported.raw)
		}
	}
	before := h.tfDump()
	duplicate := h.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "alice", "SshPublicKeyBody": strings.Fields(first)[0] + "\t" + strings.Fields(first)[1] + " other comment"})
	expect(t, duplicate, 400, "ResourceExistsException")
	if duplicate.body["Resource"] != key["SshPublicKeyId"] || duplicate.body["ResourceType"] != "SshPublicKey" || h.tfDump() != before {
		t.Fatalf("duplicate %s", duplicate.raw)
	}
	keys = h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "alice"}).body["User"].(map[string]any)["SshPublicKeys"].([]any)
	if len(keys) != 5 || keys[4].(map[string]any)["DateImported"] != json.Number("1793970000.123") {
		t.Fatalf("keys %v", keys)
	}
	missing := h.tf("DeleteSshPublicKey", map[string]any{"ServerId": server, "UserName": "alice", "SshPublicKeyId": "key-00000000000000000"})
	expect(t, missing, 400, "ResourceNotFoundException")
	if missing.body["Resource"] != "key-00000000000000000" || missing.body["ResourceType"] != "SshPublicKey" {
		t.Fatalf("missing key %s", missing.raw)
	}
	expect(t, h.tf("DeleteSshPublicKey", map[string]any{"ServerId": server, "UserName": "alice", "SshPublicKeyId": key["SshPublicKeyId"]}), 200, "")
	keys = h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "alice"}).body["User"].(map[string]any)["SshPublicKeys"].([]any)
	if len(keys) != 4 || slices.ContainsFunc(keys, func(item any) bool { return item.(map[string]any)["SshPublicKeyId"] == key["SshPublicKeyId"] }) {
		t.Fatalf("keys after delete %v", keys)
	}
	// The deleted key can be imported again.
	expect(t, h.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "alice", "SshPublicKeyBody": first}), 200, "")

	// What DescribeUser returned is accepted by UpdateUser, and a change to PATH drops the mappings.
	expect(t, h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "alice", "Role": user["Role"], "HomeDirectory": user["HomeDirectory"], "HomeDirectoryType": user["HomeDirectoryType"],
		"HomeDirectoryMappings": user["HomeDirectoryMappings"], "Policy": user["Policy"], "PosixProfile": map[string]any{"Uid": 4294967295, "Gid": 0, "SecondaryGids": []any{7}}}), 200, "")
	updated := h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "alice", "HomeDirectoryType": "PATH", "HomeDirectory": "/bucket/alice", "Policy": "", "Role": transferRole + "2"})
	expect(t, updated, 200, "")
	if len(updated.body) != 2 || updated.body["UserName"] != "alice" || updated.body["ServerId"] != server {
		t.Fatalf("update output %s", updated.raw)
	}
	user = h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "alice"}).body["User"].(map[string]any)
	if user["HomeDirectoryMappings"] != nil || user["Policy"] != nil || user["HomeDirectoryType"] != "PATH" || user["HomeDirectory"] != "/bucket/alice" || user["Role"] != transferRole+"2" ||
		user["PosixProfile"] == nil || len(user["SshPublicKeys"].([]any)) != 5 || len(user["Tags"].([]any)) != 1 {
		t.Fatalf("updated user %v", user)
	}

	expect(t, h.tf("TagResource", map[string]any{"Arn": arn, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 200, "")
	expect(t, h.tf("UntagResource", map[string]any{"Arn": arn, "TagKeys": []any{"team"}}), 200, "")
	tags := h.tf("ListTagsForResource", map[string]any{"Arn": arn}).body["Tags"].([]any)
	if len(tags) != 1 || tags[0].(map[string]any)["Key"] != "k" {
		t.Fatalf("tags %v", tags)
	}
	expect(t, h.tf("UntagResource", map[string]any{"Arn": arn, "TagKeys": []any{"k"}}), 200, "")
	if user = h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "alice"}).body["User"].(map[string]any); len(user["Tags"].([]any)) != 0 {
		t.Fatalf("an untagged user reports tags %v", user)
	}

	deleted := h.tf("DeleteUser", map[string]any{"ServerId": server, "UserName": "alice"})
	expect(t, deleted, 200, "")
	if len(deleted.body) != 0 || count() != json.Number("0") {
		t.Fatalf("delete %s", deleted.raw)
	}
	gone := h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "alice"})
	expect(t, gone, 400, "ResourceNotFoundException")
	if gone.body["Resource"] != "alice" || gone.body["ResourceType"] != "User" {
		t.Fatalf("gone %s", gone.raw)
	}
	expect(t, h.tf("DeleteUser", map[string]any{"ServerId": server, "UserName": "alice"}), 400, "ResourceNotFoundException")
	expect(t, h.tf("ListTagsForResource", map[string]any{"Arn": arn}), 400, "InvalidRequestException")
}

func TestTransferUserRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	directory := h.tfDirectoryServer()
	good := transferKey(t, "ssh-ed25519")
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "bob", "Role": transferRole, "SshPublicKeyBody": good}), 200, "")
	before := h.tfDump()
	base := func(extra map[string]any) map[string]any {
		input := map[string]any{"ServerId": server, "UserName": "carol", "Role": transferRole}
		for k, v := range extra {
			input[k] = v
		}
		return input
	}
	ed := []byte("ssh-ed25519")
	p256 := []byte("ecdsa-sha2-nistp256")
	point := append([]byte{4}, make([]byte, 64)...)
	badKeys := map[string]string{
		"type only":               "ssh-ed25519",
		"type and a blank":        "ssh-ed25519 ",
		"blob with a lone char":   "ssh-ed25519 AAAAA",
		"blob under four bytes":   "ssh-ed25519 AAA=",
		"unsupported type":        "ssh-dss " + transferWire([]byte("ssh-dss"), []byte{1}),
		"not base64":              "ssh-ed25519 AAA*",
		"blob names another type": "ssh-ed25519 " + transferWire([]byte("ssh-rsa"), make([]byte, 32)),
		"truncated blob":          "ssh-ed25519 " + base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 11, 's'}),
		"truncated second string": "ssh-ed25519 " + base64.StdEncoding.EncodeToString(append(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 11), 0)[:4], append(ed, 0, 0, 0, 40, 1)...)),
		"short ed25519 key":       "ssh-ed25519 " + transferWire(ed, make([]byte, 31)),
		"ed25519 trailing string": "ssh-ed25519 " + transferWire(ed, make([]byte, 32), []byte{1}),
		"rsa without modulus":     "ssh-rsa " + transferWire([]byte("ssh-rsa"), []byte{1, 0, 1}),
		"rsa zero modulus":        "ssh-rsa " + transferWire([]byte("ssh-rsa"), []byte{1, 0, 1}, []byte{0, 0}),
		"rsa empty exponent":      "ssh-rsa " + transferWire([]byte("ssh-rsa"), nil, []byte{1}),
		"ecdsa other curve":       "ecdsa-sha2-nistp256 " + transferWire(p256, []byte("nistp384"), point),
		"ecdsa short point":       "ecdsa-sha2-nistp256 " + transferWire(p256, []byte("nistp256"), point[:64]),
		"ecdsa compressed point":  "ecdsa-sha2-nistp256 " + transferWire(p256, []byte("nistp256"), append([]byte{2}, make([]byte, 64)...)),
		"ecdsa unknown size":      "ecdsa-sha2-nistp224 " + transferWire([]byte("ecdsa-sha2-nistp224"), []byte("nistp224"), append([]byte{4}, make([]byte, 56)...)),
	}
	for name, body := range badKeys {
		expect(t, h.tf("CreateUser", base(map[string]any{"SshPublicKeyBody": body})), 400, "InvalidRequestException")
		expect(t, h.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "bob", "SshPublicKeyBody": body}), 400, "InvalidRequestException")
		if h.tfDump() != before {
			t.Fatalf("%s changed state", name)
		}
	}
	many := make([]any, transferMaxMappings+1)
	for i := range many {
		many[i] = map[string]any{"Entry": fmt.Sprintf("/%d", i), "Target": "/b"}
	}
	for name, input := range map[string]map[string]any{
		"policy is not JSON":        base(map[string]any{"Policy": "{"}),
		"policy is not an object":   base(map[string]any{"Policy": "[]"}),
		"policy is null":            base(map[string]any{"Policy": "null"}),
		"policy with trailing text": base(map[string]any{"Policy": `{"Version":"2012-10-17"}]`}),
		"two policy documents":      base(map[string]any{"Policy": `{} {}`}),
		"LOGICAL without mappings":  base(map[string]any{"HomeDirectoryType": "LOGICAL"}),
		"mappings with PATH":        base(map[string]any{"HomeDirectoryType": "PATH", "HomeDirectoryMappings": []any{map[string]any{"Entry": "/", "Target": "/b"}}}),
		"mappings without a type":   base(map[string]any{"HomeDirectoryMappings": []any{map[string]any{"Entry": "/", "Target": "/b"}}}),
		"too many mappings":         base(map[string]any{"HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": many}),
		"missing role":              {"ServerId": server, "UserName": "carol"},
		"short user name":           base(map[string]any{"UserName": "ab"}),
		"user name starts with dot": base(map[string]any{"UserName": ".carol"}),
		"relative home directory":   base(map[string]any{"HomeDirectory": "bucket"}),
		"role is not a role ARN":    base(map[string]any{"Role": "arn:aws:iam::000000000000:user/somebody"}),
		"unknown member":            base(map[string]any{"Password": "x"}),
		"directory server":          base(map[string]any{"ServerId": directory}),
	} {
		expect(t, h.tf("CreateUser", input), 400, "InvalidRequestException")
		if h.tfDump() != before {
			t.Fatalf("%s changed state", name)
		}
	}
	unknown := h.tf("CreateUser", base(map[string]any{"ServerId": "s-00000000000000000"}))
	expect(t, unknown, 400, "ResourceNotFoundException")
	if unknown.body["Resource"] != "s-00000000000000000" || unknown.body["ResourceType"] != "Server" {
		t.Fatalf("unknown server %s", unknown.raw)
	}
	exists := h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "bob", "Role": transferRole})
	expect(t, exists, 400, "ResourceExistsException")
	if exists.body["Resource"] != "bob" || exists.body["ResourceType"] != "User" {
		t.Fatalf("exists %s", exists.raw)
	}
	// Updates validate the merged user.
	expect(t, h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "bob", "HomeDirectoryMappings": []any{map[string]any{"Entry": "/", "Target": "/b"}}}), 400, "InvalidRequestException")
	expect(t, h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "bob", "HomeDirectoryType": "LOGICAL"}), 400, "InvalidRequestException")
	expect(t, h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "bob", "Policy": "nope"}), 400, "InvalidRequestException")
	expect(t, h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "nobody", "Role": transferRole}), 400, "ResourceNotFoundException")
	expect(t, h.tf("UpdateUser", map[string]any{"ServerId": "s-00000000000000000", "UserName": "bob"}), 400, "ResourceNotFoundException")
	expect(t, h.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "nobody", "SshPublicKeyBody": good}), 400, "ResourceNotFoundException")
	expect(t, h.tf("DeleteSshPublicKey", map[string]any{"ServerId": server, "UserName": "nobody", "SshPublicKeyId": "key-00000000000000000"}), 400, "ResourceNotFoundException")
	expect(t, h.tf("ListUsers", map[string]any{"ServerId": "s-00000000000000000"}), 400, "ResourceNotFoundException")
	expect(t, h.tf("ListUsers", map[string]any{"ServerId": server, "MaxResults": 0}), 400, "InvalidRequestException")
	expect(t, h.tf("ListUsers", map[string]any{"ServerId": server, "MaxResults": 1001}), 400, "InvalidRequestException")
	if h.tfDump() != before {
		t.Fatal("a refused request changed state")
	}
	// A LOGICAL user keeps its mappings when only another member changes, and may replace them.
	expect(t, h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "bob", "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": []any{map[string]any{"Entry": "/", "Target": "/b"}}}), 200, "")
	expect(t, h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "bob", "HomeDirectory": "/"}), 200, "")
	if user := h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "bob"}).body["User"].(map[string]any); len(user["HomeDirectoryMappings"].([]any)) != 1 || user["HomeDirectoryType"] != "LOGICAL" {
		t.Fatalf("mappings were lost: %v", user)
	}
}

func TestTransferDocumentedQuotasAreCountedInTheWriteTransaction(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	other := h.tfServer(map[string]any{})
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "keys", "Role": transferRole}), 200, "")
	for i := 0; i < transferMaxKeys; i++ {
		expect(t, h.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "keys", "SshPublicKeyBody": transferKey(t, "ssh-ed25519")}), 200, "")
	}
	before := h.tfDump()
	expect(t, h.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "keys", "SshPublicKeyBody": transferKey(t, "ssh-ed25519")}), 400, "InvalidRequestException")
	if h.tfDump() != before {
		t.Fatal("the 51st key changed state")
	}
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < transferMaxUsers-1; i++ {
		name := fmt.Sprintf("user%05d", i)
		if _, err := tx.Exec("INSERT INTO aws_catalog_resources("+columns+") VALUES('transfer','us-east-1','user',?,?,?,?,?,'{}',?,1)", server, name, name,
			"arn:aws:transfer:us-east-1:000000000000:user/"+server+"/"+name, `{"SshPublicKeys":[]}`, 1000000+i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "last", "Role": transferRole}), 200, "")
	if count := h.tf("DescribeServer", map[string]any{"ServerId": server}).body["Server"].(map[string]any)["UserCount"]; count != json.Number("10000") {
		t.Fatalf("user count %v", count)
	}
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "over", "Role": transferRole}), 400, "InvalidRequestException")
	// The quota is per server.
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": other, "UserName": "over", "Role": transferRole}), 200, "")
	expect(t, h.tf("DeleteUser", map[string]any{"ServerId": server, "UserName": "last"}), 200, "")
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "over", "Role": transferRole}), 200, "")

	directory := h.tfDirectoryServer()
	for i := 0; i < transferMaxAccesses; i++ {
		expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": fmt.Sprintf("S-1-5-21-%d", i), "Role": transferRole}), 200, "")
	}
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-5-21-1000", "Role": transferRole}), 400, "InvalidRequestException")
	expect(t, h.tf("DeleteAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-5-21-0"}), 200, "")
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-5-21-1000", "Role": transferRole}), 200, "")
}

func TestTransferAccessLifecycleAndServerDeletion(t *testing.T) {
	h := newHarness(t, transferFamily)
	managed := h.tfServer(map[string]any{})
	directory := h.tfDirectoryServer()
	sid := "S-1-5-21-1111-2222"
	refused := h.tf("CreateAccess", map[string]any{"ServerId": managed, "ExternalId": sid, "Role": transferRole})
	expect(t, refused, 400, "InvalidRequestException")
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": "group", "Role": transferRole}), 400, "InvalidRequestException")
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": sid}), 400, "InvalidRequestException")
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "Role": transferRole, "HomeDirectoryType": "LOGICAL"}), 400, "InvalidRequestException")
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "Role": transferRole, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 400, "InvalidRequestException")
	created := h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "Role": transferRole, "HomeDirectory": "/bucket/group", "HomeDirectoryType": "PATH",
		"Policy": `{"Statement":[]}`, "PosixProfile": map[string]any{"Uid": 1, "Gid": 2}})
	expect(t, created, 200, "")
	if len(created.body) != 2 || created.body["ServerId"] != directory || created.body["ExternalId"] != sid {
		t.Fatalf("create %s", created.raw)
	}
	exists := h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "Role": transferRole})
	expect(t, exists, 400, "ResourceExistsException")
	if exists.body["Resource"] != sid || exists.body["ResourceType"] != "Access" {
		t.Fatalf("exists %s", exists.raw)
	}
	described := h.tf("DescribeAccess", map[string]any{"ServerId": directory, "ExternalId": sid})
	expect(t, described, 200, "")
	access := described.body["Access"].(map[string]any)
	if described.body["ServerId"] != directory || len(access) != 6 || access["ExternalId"] != sid || access["Role"] != transferRole || access["HomeDirectory"] != "/bucket/group" || access["HomeDirectoryType"] != "PATH" ||
		access["Policy"] != `{"Statement":[]}` || access["PosixProfile"].(map[string]any)["Gid"] != json.Number("2") {
		t.Fatalf("access %s", described.raw)
	}
	updated := h.tf("UpdateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": []any{map[string]any{"Entry": "/", "Target": "/bucket/group"}}, "Policy": ""})
	expect(t, updated, 200, "")
	if len(updated.body) != 2 || updated.body["ExternalId"] != sid {
		t.Fatalf("update %s", updated.raw)
	}
	listed := h.tf("ListAccesses", map[string]any{"ServerId": directory})
	expect(t, listed, 200, "")
	item := listed.body["Accesses"].([]any)[0].(map[string]any)
	if listed.body["ServerId"] != directory || len(item) != 4 || item["ExternalId"] != sid || item["HomeDirectoryType"] != "LOGICAL" || item["Role"] != transferRole || item["HomeDirectory"] != "/bucket/group" {
		t.Fatalf("list %s", listed.raw)
	}
	access = h.tf("DescribeAccess", map[string]any{"ServerId": directory, "ExternalId": sid}).body["Access"].(map[string]any)
	if access["Policy"] != nil || access["HomeDirectoryMappings"].([]any)[0].(map[string]any)["Type"] != "DIRECTORY" {
		t.Fatalf("updated access %v", access)
	}
	expect(t, h.tf("UpdateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-0", "Role": transferRole}), 400, "ResourceNotFoundException")
	expect(t, h.tf("UpdateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "HomeDirectoryType": "PATH", "HomeDirectoryMappings": []any{map[string]any{"Entry": "/", "Target": "/b"}}}), 400, "InvalidRequestException")
	missing := h.tf("DescribeAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-0"})
	expect(t, missing, 400, "ResourceNotFoundException")
	if missing.body["Resource"] != "S-1-0" || missing.body["ResourceType"] != "Access" {
		t.Fatalf("missing %s", missing.raw)
	}
	// An access has no ARN: its storage key is not a taggable resource, and the user operations do not see it.
	before := h.tfDump()
	for _, key := range []string{"transfer-access/us-east-1/" + directory + "/" + sid, "arn:aws:transfer:us-east-1:000000000000:access/" + directory + "/" + sid} {
		expect(t, h.tf("TagResource", map[string]any{"Arn": key, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 400, "InvalidRequestException")
		expect(t, h.tf("ListTagsForResource", map[string]any{"Arn": key}), 400, "InvalidRequestException")
	}
	expect(t, h.tf("DescribeUser", map[string]any{"ServerId": directory, "UserName": sid}), 400, "ResourceNotFoundException")
	if h.tfDump() != before || len(h.tf("ListUsers", map[string]any{"ServerId": directory}).body["Users"].([]any)) != 0 {
		t.Fatal("an access leaked into users or tags")
	}

	// Deleting a server deletes its users and accesses and nobody else's.
	keep := h.tfDirectoryServer()
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": keep, "ExternalId": sid, "Role": transferRole}), 200, "")
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": managed, "UserName": "dave", "Role": transferRole}), 200, "")
	expect(t, h.tf("DeleteServer", map[string]any{"ServerId": directory}), 200, "")
	expect(t, h.tf("DeleteServer", map[string]any{"ServerId": managed}), 200, "")
	var kinds string
	if err := h.db.QueryRow("SELECT group_concat(kind || ':' || parent, ',') FROM (SELECT kind, parent FROM aws_catalog_resources ORDER BY seq)").Scan(&kinds); err != nil {
		t.Fatal(err)
	}
	if kinds != "server:,access:"+keep {
		t.Fatalf("rows after deletion: %s", kinds)
	}
	expect(t, h.tf("ListAccesses", map[string]any{"ServerId": directory}), 400, "ResourceNotFoundException")
	expect(t, h.tf("DescribeUser", map[string]any{"ServerId": managed, "UserName": "dave"}), 400, "ResourceNotFoundException")
	expect(t, h.tf("DeleteAccess", map[string]any{"ServerId": keep, "ExternalId": sid}), 200, "")
	expect(t, h.tf("DeleteAccess", map[string]any{"ServerId": keep, "ExternalId": sid}), 400, "ResourceNotFoundException")
}

func TestTransferListsPageWithTokensBoundToTheRequest(t *testing.T) {
	h := newHarness(t, transferFamily)
	server, other := h.tfServer(map[string]any{}), h.tfServer(map[string]any{})
	directory := h.tfDirectoryServer()
	for i := 0; i < 5; i++ {
		expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": fmt.Sprintf("user%d", i), "Role": transferRole}), 200, "")
		expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": fmt.Sprintf("S-1-%d", i), "Role": transferRole}), 200, "")
	}
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": other, "UserName": "elsewhere", "Role": transferRole}), 200, "")
	walk := func(op, id, member, name string) ([]string, []string) {
		var seen, tokens []string
		input := map[string]any{"ServerId": id, "MaxResults": 2}
		for {
			page := h.tf(op, input)
			expect(t, page, 200, "")
			items := page.body[member].([]any)
			if len(items) > 2 {
				t.Fatalf("page of %d", len(items))
			}
			for _, item := range items {
				seen = append(seen, str(item.(map[string]any)[name]))
			}
			token, more := page.body["NextToken"].(string)
			if !more {
				return seen, tokens
			}
			tokens = append(tokens, token)
			input["NextToken"] = token
		}
	}
	users, tokens := walk("ListUsers", server, "Users", "UserName")
	if strings.Join(users, ",") != "user0,user1,user2,user3,user4" || len(tokens) != 2 {
		t.Fatalf("users %v tokens %v", users, tokens)
	}
	accesses, accessTokens := walk("ListAccesses", directory, "Accesses", "ExternalId")
	if strings.Join(accesses, ",") != "S-1-0,S-1-1,S-1-2,S-1-3,S-1-4" || len(accessTokens) != 2 {
		t.Fatalf("accesses %v", accesses)
	}
	// Without MaxResults everything fits the simulator's page of 100.
	if all := h.tf("ListUsers", map[string]any{"ServerId": server}); len(all.body["Users"].([]any)) != 5 || all.body["NextToken"] != nil {
		t.Fatalf("unpaged %s", all.raw)
	}
	// A token is bound to its operation, server and Region.
	expect(t, h.tf("ListUsers", map[string]any{"ServerId": other, "NextToken": tokens[0]}), 400, "InvalidNextTokenException")
	expect(t, h.tf("ListUsers", map[string]any{"ServerId": server, "NextToken": accessTokens[0]}), 400, "InvalidNextTokenException")
	expect(t, h.tf("ListAccesses", map[string]any{"ServerId": directory, "NextToken": tokens[0]}), 400, "InvalidNextTokenException")
	expect(t, h.tf("ListUsers", map[string]any{"ServerId": server, "NextToken": "garbage"}), 400, "InvalidNextTokenException")
	expect(t, h.tfIn("ap-northeast-1", "ListUsers", map[string]any{"ServerId": server, "NextToken": tokens[0]}), 400, "InvalidNextTokenException")
}

func TestTransferUsersSurviveRestartAndStayInTheirRegion(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	directory := h.tfDirectoryServer()
	key := transferKey(t, "ssh-ed25519")
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "erin", "Role": transferRole, "SshPublicKeyBody": key, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 200, "")
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-9", "Role": transferRole}), 200, "")
	want := h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "erin"}).raw

	// The same identifiers do not exist in another Region, and nothing is written there.
	before := h.tfDump()
	for op, input := range map[string]map[string]any{
		"DescribeUser":       {"ServerId": server, "UserName": "erin"},
		"ListUsers":          {"ServerId": server},
		"UpdateUser":         {"ServerId": server, "UserName": "erin", "HomeDirectory": "/x"},
		"DeleteUser":         {"ServerId": server, "UserName": "erin"},
		"CreateUser":         {"ServerId": server, "UserName": "frank", "Role": transferRole},
		"ImportSshPublicKey": {"ServerId": server, "UserName": "erin", "SshPublicKeyBody": transferKey(t, "ssh-ed25519")},
		"DescribeAccess":     {"ServerId": directory, "ExternalId": "S-1-9"},
		"ListAccesses":       {"ServerId": directory},
		"DeleteAccess":       {"ServerId": directory, "ExternalId": "S-1-9"},
		"CreateAccess":       {"ServerId": directory, "ExternalId": "S-1-10", "Role": transferRole},
	} {
		if r := h.tfIn("ap-northeast-1", op, input); r.status != 400 || r.code() != "ResourceNotFoundException" {
			t.Fatalf("%s in another Region: %d %s", op, r.status, r.raw)
		}
	}
	if h.tfDump() != before {
		t.Fatal("a request for another Region changed state")
	}
	tokyo := h.tfIn("ap-northeast-1", "CreateServer", map[string]any{})
	expect(t, tokyo, 200, "")
	expect(t, h.tfIn("ap-northeast-1", "CreateUser", map[string]any{"ServerId": tokyo.body["ServerId"], "UserName": "erin", "Role": transferRole}), 200, "")
	tokyoUser := h.tfIn("ap-northeast-1", "DescribeUser", map[string]any{"ServerId": tokyo.body["ServerId"], "UserName": "erin"}).body["User"].(map[string]any)
	if tokyoUser["Arn"] != "arn:aws:transfer:ap-northeast-1:000000000000:user/"+str(tokyo.body["ServerId"])+"/erin" || len(tokyoUser["SshPublicKeys"].([]any)) != 0 {
		t.Fatalf("user in the other Region %v", tokyoUser)
	}
	expect(t, h.tf("DescribeUser", map[string]any{"ServerId": tokyo.body["ServerId"], "UserName": "erin"}), 400, "ResourceNotFoundException")

	restarted := transferOn(t, h.db)
	if got := restarted.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "erin"}).raw; got != want {
		t.Fatalf("after restart %s, want %s", got, want)
	}
	if access := restarted.tf("DescribeAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-9"}); access.status != 200 || access.body["Access"].(map[string]any)["Role"] != transferRole {
		t.Fatalf("access after restart %s", access.raw)
	}
	expect(t, restarted.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "erin", "SshPublicKeyBody": key}), 400, "ResourceExistsException")
	if count := restarted.tf("DescribeServer", map[string]any{"ServerId": server}).body["Server"].(map[string]any)["UserCount"]; count != json.Number("1") {
		t.Fatalf("user count after restart %v", count)
	}
}

func TestTransferAuthorizesExactlyTheDocumentedActionsBeforeDisclosure(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	directory := h.tfDirectoryServer()
	key := transferKey(t, "ssh-ed25519")
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "gina", "Role": transferRole, "SshPublicKeyBody": key}), 200, "")
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-7", "Role": transferRole}), 200, "")
	keyID := h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "gina"}).body["User"].(map[string]any)["SshPublicKeys"].([]any)[0].(map[string]any)["SshPublicKeyId"]
	serverARN := "arn:aws:transfer:us-east-1:000000000000:server/" + server
	directoryARN := "arn:aws:transfer:us-east-1:000000000000:server/" + directory
	userARN := "arn:aws:transfer:us-east-1:000000000000:user/" + server + "/gina"
	newARN := "arn:aws:transfer:us-east-1:000000000000:user/" + server + "/hank"
	other := transferRole + "-other"
	tag := []any{map[string]any{"Key": "k", "Value": "v"}}
	cases := []struct {
		op    string
		input map[string]any
		calls []string
	}{
		{"CreateUser", map[string]any{"ServerId": server, "UserName": "hank", "Role": other, "Tags": tag}, []string{"transfer:CreateUser " + serverARN, "iam:PassRole " + other, "transfer:TagResource " + newARN}},
		{"CreateUser", map[string]any{"ServerId": server, "UserName": "hank", "Role": other}, []string{"transfer:CreateUser " + serverARN, "iam:PassRole " + other}},
		{"DescribeUser", map[string]any{"ServerId": server, "UserName": "gina"}, []string{"transfer:DescribeUser " + userARN}},
		{"ListUsers", map[string]any{"ServerId": server}, []string{"transfer:ListUsers " + serverARN}},
		{"UpdateUser", map[string]any{"ServerId": server, "UserName": "gina", "Role": other}, []string{"transfer:UpdateUser " + userARN, "iam:PassRole " + other}},
		{"UpdateUser", map[string]any{"ServerId": server, "UserName": "gina", "HomeDirectory": "/h"}, []string{"transfer:UpdateUser " + userARN}},
		{"ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "gina", "SshPublicKeyBody": transferKey(t, "ssh-ed25519")}, []string{"transfer:ImportSshPublicKey " + userARN}},
		{"DeleteSshPublicKey", map[string]any{"ServerId": server, "UserName": "gina", "SshPublicKeyId": keyID}, []string{"transfer:DeleteSshPublicKey " + userARN}},
		{"DeleteUser", map[string]any{"ServerId": server, "UserName": "gina"}, []string{"transfer:DeleteUser " + userARN}},
		{"CreateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-8", "Role": other}, []string{"transfer:CreateAccess " + directoryARN, "iam:PassRole " + other}},
		{"DescribeAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-7"}, []string{"transfer:DescribeAccess " + directoryARN}},
		{"ListAccesses", map[string]any{"ServerId": directory}, []string{"transfer:ListAccesses " + directoryARN}},
		{"UpdateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-7", "Role": other}, []string{"transfer:UpdateAccess *", "iam:PassRole " + other}},
		{"UpdateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-7", "HomeDirectory": "/h"}, []string{"transfer:UpdateAccess *"}},
		{"DeleteAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-7"}, []string{"transfer:DeleteAccess " + directoryARN}},
	}
	before := h.tfDump()
	for _, c := range cases {
		// Every documented check refuses on its own, as an explicit deny of that action on that resource, and nothing changes.
		for _, call := range c.calls {
			h.policy.deny = map[string]bool{call: true}
			h.policy.calls = nil
			denied := h.tf(c.op, c.input)
			if denied.status != 403 || denied.code() != "AccessDeniedException" || denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || h.tfDump() != before {
				t.Fatalf("%s with %s denied: %d %s", c.op, call, denied.status, denied.raw)
			}
		}
		// A deny of the same action on another resource does not apply.
		h.policy.deny = map[string]bool{}
		for _, call := range c.calls {
			h.policy.deny[call+"x"] = true
		}
		h.policy.calls = nil
		// A caller that is denied learns nothing about a server that does not exist.
		absent := map[string]any{}
		for k, v := range c.input {
			absent[k] = v
		}
		absent["ServerId"] = "s-00000000000000000"
		h.policy.deny["transfer:"+c.op] = true
		if hidden := h.tf(c.op, absent); hidden.status != 403 || hidden.code() != "AccessDeniedException" {
			t.Fatalf("%s on an unknown server while denied: %d %s", c.op, hidden.status, hidden.raw)
		}
		delete(h.policy.deny, "transfer:"+c.op)
	}
	// Allowed, each operation asks for exactly its documented actions, in order.
	h.policy.deny = map[string]bool{}
	for _, c := range cases {
		if c.op == "CreateUser" && c.input["Tags"] == nil {
			continue
		}
		h.policy.calls = nil
		allowed := h.tf(c.op, c.input)
		expect(t, allowed, 200, "")
		var calls []string
		for _, call := range h.policy.calls {
			calls = append(calls, strings.TrimPrefix(call, "simulator-admin "))
		}
		if !slices.Equal(calls, c.calls) || allowed.header.Get("X-Simulator-IAM-Decision") != "allowed" {
			t.Fatalf("%s asked for %v, want %v", c.op, calls, c.calls)
		}
	}
	// A create without tags asks for no tagging permission.
	h.policy.deny = map[string]bool{"transfer:TagResource": true}
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "ivan", "Role": transferRole}), 200, "")
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "judy", "Role": transferRole, "Tags": tag}), 403, "AccessDeniedException")
	expect(t, h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "judy"}), 400, "ResourceNotFoundException")
}

func TestTransferOperationsWithoutALocalBackendStayUnimplemented(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "kate", "Role": transferRole}), 200, "")
	before := h.tfDump()
	for op, input := range map[string]map[string]any{
		"StartServer":             {"ServerId": server},
		"StopServer":              {"ServerId": server},
		"TestIdentityProvider":    {"ServerId": server, "UserName": "kate"},
		"ImportHostKey":           {"ServerId": server, "HostKeyBody": "x"},
		"ListHostKeys":            {"ServerId": server},
		"StartFileTransfer":       {"ConnectorId": "c-0123456789abcdef0", "SendFilePaths": []any{"/bucket/file"}},
		"ListFileTransferResults": {"ConnectorId": "c-0123456789abcdef0", "TransferId": "t"},
		"StartDirectoryListing":   {"ConnectorId": "c-0123456789abcdef0", "RemoteDirectoryPath": "/", "OutputDirectoryPath": "/bucket"},
		"TestConnection":          {"ConnectorId": "c-0123456789abcdef0"},
		"ListExecutions":          {"WorkflowId": "w-0123456789abcdef0"},
		"CreateAgreement":         {"ServerId": server},
		"DescribeSecurityPolicy":  {"SecurityPolicyName": "TransferSecurityPolicy-2024-01"},
	} {
		if r := h.tf(op, input); r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s: %d %s", op, r.status, r.raw)
		}
	}
	if state := h.tf("DescribeServer", map[string]any{"ServerId": server}).body["Server"].(map[string]any)["State"]; state != "OFFLINE" || h.tfDump() != before {
		t.Fatalf("state %v", state)
	}
}

func TestTransferServersStoredByThePreviousReleaseAcceptUsers(t *testing.T) {
	h := newHarness(t, transferFamily)
	// The row is what CreateServer of the previous release stored.
	inject(t, h.db, `INSERT INTO aws_catalog_resources(`+columns+`) VALUES('transfer','us-east-1','server','','s-0123456789abcdef0','s-0123456789abcdef0',
		'arn:aws:transfer:us-east-1:000000000000:server/s-0123456789abcdef0',
		'{"Arn":"arn:aws:transfer:us-east-1:000000000000:server/s-0123456789abcdef0","Domain":"S3","EndpointType":"PUBLIC","IdentityProviderType":"SERVICE_MANAGED","LoggingRole":"arn:aws:iam::000000000000:role/logs","Protocols":["SFTP"],"ServerId":"s-0123456789abcdef0","State":"OFFLINE","UserCount":0}',
		'{"team":"a"}',41,1)`, "UPDATE aws_catalog_sequence SET next=42")
	server := "s-0123456789abcdef0"
	if listed := h.tf("ListUsers", map[string]any{"ServerId": server}); listed.status != 200 || len(listed.body["Users"].([]any)) != 0 {
		t.Fatalf("list %s", listed.raw)
	}
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "lena", "Role": transferRole}), 200, "")
	described := h.tf("DescribeServer", map[string]any{"ServerId": server}).body["Server"].(map[string]any)
	if described["UserCount"] != json.Number("1") || described["LoggingRole"] != "arn:aws:iam::000000000000:role/logs" || described["State"] != "OFFLINE" || len(described["Tags"].([]any)) != 1 {
		t.Fatalf("server %v", described)
	}
	expect(t, h.tf("DeleteServer", map[string]any{"ServerId": server}), 200, "")
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("%d rows left: %v", rows, err)
	}
}

func TestTransferDamagedStoredUserIsReportedAndPreserved(t *testing.T) {
	for name, document := range map[string]string{"no key list": `{"UserName":"mona"}`, "key is not an object": `{"UserName":"mona","SshPublicKeys":[1]}`, "not an object": `[]`} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, transferFamily)
			server := h.tfServer(map[string]any{})
			if _, err := h.db.Exec("INSERT INTO aws_catalog_resources("+columns+") VALUES('transfer','us-east-1','user',?,'mona','mona',?,?,'{}',900,1)", server,
				"arn:aws:transfer:us-east-1:000000000000:user/"+server+"/mona", document); err != nil {
				t.Fatal(err)
			}
			before := h.tfDump()
			for op, input := range map[string]map[string]any{
				"DescribeUser":       {"ServerId": server, "UserName": "mona"},
				"ListUsers":          {"ServerId": server},
				"ImportSshPublicKey": {"ServerId": server, "UserName": "mona", "SshPublicKeyBody": transferKey(t, "ssh-ed25519")},
				"DeleteSshPublicKey": {"ServerId": server, "UserName": "mona", "SshPublicKeyId": "key-00000000000000000"},
			} {
				if r := h.tf(op, input); r.status != 500 || r.code() != "InternalServiceError" {
					t.Fatalf("%s: %d %s", op, r.status, r.raw)
				}
			}
			if h.tfDump() != before {
				t.Fatal("a damaged row was changed")
			}
			// Start-up does not fail on the row, and the user can still be deleted.
			restarted := transferOn(t, h.db)
			status := 200
			if name == "not an object" {
				// The catalog keeps a row whose document is not an object for explicit repair.
				status = 500
			}
			expect(t, restarted.tf("DeleteUser", map[string]any{"ServerId": server, "UserName": "mona"}), status, "")
			expect(t, restarted.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "nora", "Role": transferRole}), 200, "")
		})
	}
}

func TestTransferConcurrentUserWritesNeverFailInternally(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "shared", "Role": transferRole}), 200, "")
	keys := make([]string, 12)
	for i := range keys {
		keys[i] = transferKey(t, "ssh-ed25519")
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[string][]int{}
	run := func(label, op string, input map[string]any) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := h.tf(op, input)
			mu.Lock()
			defer mu.Unlock()
			statuses[label] = append(statuses[label], r.status)
			if r.status != 200 && r.status != 400 {
				t.Errorf("%s: %d %s", op, r.status, r.raw)
			}
		}()
	}
	for i := 0; i < 12; i++ {
		run("distinct", "CreateUser", map[string]any{"ServerId": server, "UserName": fmt.Sprintf("user%d", i), "Role": transferRole})
		run("same", "CreateUser", map[string]any{"ServerId": server, "UserName": "contended", "Role": transferRole})
		run("key", "ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "shared", "SshPublicKeyBody": keys[i]})
		run("same key", "ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "shared", "SshPublicKeyBody": keys[0] + " again"})
		run("update", "UpdateUser", map[string]any{"ServerId": server, "UserName": "shared", "HomeDirectory": fmt.Sprintf("/home/%d", i)})
		run("server", "UpdateServer", map[string]any{"ServerId": server, "PreAuthenticationLoginBanner": fmt.Sprintf("banner %d", i)})
	}
	wg.Wait()
	ok := func(label string) int {
		n := 0
		for _, status := range statuses[label] {
			if status == 200 {
				n++
			}
		}
		return n
	}
	if ok("distinct") != 12 || ok("same") != 1 || ok("key")+ok("same key") != 12 || ok("update") != 12 {
		t.Fatalf("statuses %v", statuses)
	}
	user := h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "shared"}).body["User"].(map[string]any)
	if len(user["SshPublicKeys"].([]any)) != 12 {
		t.Fatalf("%d keys", len(user["SshPublicKeys"].([]any)))
	}
	if count := h.tf("DescribeServer", map[string]any{"ServerId": server}).body["Server"].(map[string]any)["UserCount"]; count != json.Number("14") {
		t.Fatalf("user count %v", count)
	}
}

func TestTransferUserWritesAreAtomicUnderStorageFaults(t *testing.T) {
	key := transferKey(t, "ssh-ed25519")
	for name, op := range map[string]func(h *harness, server string) reply{
		"create": func(h *harness, server string) reply {
			return h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "nina", "Role": transferRole, "SshPublicKeyBody": key})
		},
		"delete": func(h *harness, server string) reply {
			return h.tf("DeleteUser", map[string]any{"ServerId": server, "UserName": "seed"})
		},
		"import": func(h *harness, server string) reply {
			return h.tf("ImportSshPublicKey", map[string]any{"ServerId": server, "UserName": "seed", "SshPublicKeyBody": key})
		},
		"describe": func(h *harness, server string) reply {
			return h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "seed"})
		},
		"list": func(h *harness, server string) reply { return h.tf("ListUsers", map[string]any{"ServerId": server}) },
	} {
		t.Run(name, func(t *testing.T) {
			failed := sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := transferOn(t, db)
				server := h.tfServer(map[string]any{})
				expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "seed", "Role": transferRole}), 200, "")
				return func(context.Context) error {
					if r := op(h, server); r.status != 200 {
						if r.status != 500 {
							t.Fatalf("status %d %s", r.status, r.raw)
						}
						return errors.New(r.raw)
					}
					return nil
				}
			})
			if failed == 0 {
				t.Fatal("no fault reached the operation")
			}
		})
	}
}

func TestTransferAccessDeniedStatusMatchesTheServedReference(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	b := h.binding("transfer")
	raw, err := json.Marshal(b.openAPI())
	if err != nil {
		t.Fatal(err)
	}
	var reference struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct{ Description string }
		}
	}
	if err := json.Unmarshal(raw, &reference); err != nil {
		t.Fatal(err)
	}
	responses := reference.Paths["/"]["post"].Responses
	inputs := map[string]map[string]any{
		"CreateServer": {}, "UpdateServer": {"ServerId": server, "PreAuthenticationLoginBanner": "x"}, "DeleteServer": {"ServerId": server},
		"CreateWorkflow": {"Steps": []any{map[string]any{"Type": "DELETE", "DeleteStepDetails": map[string]any{"Name": "rm"}}}}, "DeleteWorkflow": {"WorkflowId": "w-0123456789abcdef0"},
		"DescribeServer": {"ServerId": server}, "ListServers": {}, "ListUsers": {"ServerId": server}, "CreateUser": {"ServerId": server, "UserName": "olga", "Role": transferRole},
		"DescribeAccess": {"ServerId": server, "ExternalId": "S-1-1"}, "ListTagsForResource": {"Arn": "arn:aws:transfer:us-east-1:000000000000:server/" + server},
	}
	var modeled, others []string
	for _, op := range transferFamily.Ops {
		official := b.model.Operations[op.Name]
		want := 403
		if slices.Contains(official.Errors, "AccessDeniedException") {
			want = 400
			modeled = append(modeled, op.Name)
		} else {
			others = append(others, op.Name)
		}
		input, tested := inputs[op.Name]
		if want == 400 && !tested {
			t.Fatalf("%s models AccessDeniedException and has no request here", op.Name)
		}
		if !tested {
			continue
		}
		h.policy.deny = map[string]bool{"transfer:" + op.Name: true}
		denied := h.tf(op.Name, input)
		if denied.status != want || denied.code() != "AccessDeniedException" {
			t.Fatalf("%s denied: %d %s, want %d", op.Name, denied.status, denied.raw, want)
		}
		// The reference names exactly the operations that answer 400.
		if named := strings.Contains(responses["400"].Description, " "+op.Name+",") || strings.Contains(responses["400"].Description, " "+op.Name+"."); named != (want == 400) {
			t.Fatalf("the served reference and the wire disagree on %s: %s", op.Name, responses["400"].Description)
		}
	}
	slices.Sort(modeled)
	slices.Sort(others)
	// The 403 entry names every other operation.
	if strings.Join(modeled, ",") != "CreateServer,CreateWorkflow,DeleteServer,DeleteWorkflow,UpdateServer" || !strings.HasSuffix(responses["403"].Description, " evaluation for "+strings.Join(others, ", ")+".") {
		t.Fatalf("modeled %v, 403: %s", modeled, responses["403"].Description)
	}
}

// transferMappings builds n logical directory mappings, each with or without Type.
func transferMappings(n int, typed bool) []any {
	out := make([]any, n)
	for i := range out {
		mapping := map[string]any{"Entry": fmt.Sprintf("/%d", i), "Target": "/b"}
		if typed {
			mapping["Type"] = "DIRECTORY"
		}
		out[i] = mapping
	}
	return out
}

func TestTransferMappingLimitIsAppliedByItsOwnCheckForUsersAndAccesses(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	directory := h.tfDirectoryServer()
	sid := "S-1-5-21-1111-2222"
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "bob", "Role": transferRole}), 200, "")
	expect(t, h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "Role": transferRole}), 200, "")
	before := h.tfDump()
	limited := func(name string, got reply) {
		t.Helper()
		expect(t, got, 400, "InvalidRequestException")
		if message := str(got.body["Message"]); !strings.Contains(message, fmt.Sprintf("at most %d logical directory mappings", transferMaxMappings)) {
			t.Fatalf("%s was not refused by the mapping limit: %s", name, got.raw)
		}
		if h.tfDump() != before {
			t.Fatalf("%s changed state", name)
		}
	}
	for _, typed := range []bool{true, false} {
		over := transferMappings(transferMaxMappings+1, typed)
		limited("CreateUser", h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "carol", "Role": transferRole, "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": over}))
		limited("UpdateUser", h.tf("UpdateUser", map[string]any{"ServerId": server, "UserName": "bob", "Role": transferRole, "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": over}))
		limited("CreateAccess", h.tf("CreateAccess", map[string]any{"ServerId": directory, "ExternalId": "S-1-5-21-3", "Role": transferRole, "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": over}))
		limited("UpdateAccess", h.tf("UpdateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "Role": transferRole, "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": over}))
	}
	// The limit itself is accepted and stored for a user and an access.
	full := transferMappings(transferMaxMappings, true)
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "carol", "Role": transferRole, "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": full}), 200, "")
	user := h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "carol"})
	expect(t, user, 200, "")
	if got := len(user.body["User"].(map[string]any)["HomeDirectoryMappings"].([]any)); got != transferMaxMappings {
		t.Fatalf("stored %d mappings", got)
	}
	expect(t, h.tf("UpdateAccess", map[string]any{"ServerId": directory, "ExternalId": sid, "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": full}), 200, "")
	access := h.tf("DescribeAccess", map[string]any{"ServerId": directory, "ExternalId": sid})
	if got := len(access.body["Access"].(map[string]any)["HomeDirectoryMappings"].([]any)); got != transferMaxMappings {
		t.Fatalf("stored %d access mappings", got)
	}
}

// A request larger than the mapping limit can carry is refused by the
// engine's node bound first, with the same code and its own message, as
// docs/aws-transfer-family.md states; secondary group IDs alone do not reach it.
func TestTransferNodeBoundRefusesLargerMappingRequestsFirst(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	user := func(mappings []any, extra map[string]any) map[string]any {
		input := map[string]any{"ServerId": server, "UserName": "carol", "Role": transferRole, "HomeDirectoryType": "LOGICAL", "HomeDirectoryMappings": mappings}
		for k, v := range extra {
			input[k] = v
		}
		return input
	}
	tags := make([]any, 30)
	for i := range tags {
		tags[i] = map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"}
	}
	before := h.tfDump()
	for _, c := range []struct {
		name  string
		input map[string]any
	}{
		{"1,023 typed mappings", user(transferMappings(1023, true), nil)},
		{"1,364 untyped mappings", user(transferMappings(1364, false), nil)},
		{"2,000 mappings, the quota", user(transferMappings(2000, true), nil)},
		{"1,001 typed mappings and 30 tags", user(transferMappings(1001, true), map[string]any{"Tags": tags})},
		{"1,000 typed mappings and 30 tags", user(transferMappings(1000, true), map[string]any{"Tags": tags})},
	} {
		got := h.tf("CreateUser", c.input)
		expect(t, got, 400, "InvalidRequestException")
		if message := str(got.body["Message"]); !strings.Contains(message, "Request structure exceeds the simulator's bounded nesting or size") {
			t.Fatalf("%s was not refused by the node bound: %s", c.name, got.raw)
		}
		if h.tfDump() != before {
			t.Fatalf("%s changed state", c.name)
		}
	}
	// 1,022 typed and 1,363 untyped mappings still reach the mapping limit.
	for _, mappings := range [][]any{transferMappings(1022, true), transferMappings(1363, false)} {
		got := h.tf("CreateUser", user(mappings, nil))
		expect(t, got, 400, "InvalidRequestException")
		if message := str(got.body["Message"]); !strings.Contains(message, fmt.Sprintf("at most %d logical directory mappings", transferMaxMappings)) {
			t.Fatalf("%d mappings were not refused by the mapping limit: %s", len(mappings), got.raw)
		}
	}
	gids := make([]any, 16)
	for i := range gids {
		gids[i] = i + 1
	}
	expect(t, h.tf("CreateUser", user(transferMappings(1000, true), map[string]any{"PosixProfile": map[string]any{"Uid": 1, "Gid": 1, "SecondaryGids": gids}})), 200, "")
}

func TestTransferDescribeUserReturnsAnEmptyTagListForAnUntaggedUser(t *testing.T) {
	h := newHarness(t, transferFamily)
	server := h.tfServer(map[string]any{})
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "bob", "Role": transferRole}), 200, "")
	described := h.tf("DescribeUser", map[string]any{"ServerId": server, "UserName": "bob"})
	expect(t, described, 200, "")
	if !strings.Contains(string(described.raw), `"Tags":[]`) {
		t.Fatalf("untagged user %s", described.raw)
	}
}
