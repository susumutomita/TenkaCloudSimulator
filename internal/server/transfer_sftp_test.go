package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// sftpClient speaks SFTP version 3 on a session of an SSH connection.
type sftpClient struct {
	t *testing.T
	*ssh.Client
	in  io.Reader
	out io.WriteCloser
}

// forgedKey offers a public key and signs with another private key.
type forgedKey struct {
	ssh.Signer
	public ssh.PublicKey
}

func (k forgedKey) PublicKey() ssh.PublicKey { return k.public }

func (h *portHost) sftp(port int, user string, methods ...ssh.AuthMethod) (*sftpClient, string, error) {
	h.t.Helper()
	var hostKey string
	client, err := ssh.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port), &ssh.ClientConfig{User: user, Auth: methods, Timeout: 20 * time.Second,
		HostKeyCallback: ssh.HostKeyCallback(func(_ string, _ net.Addr, key ssh.PublicKey) error {
			hostKey = ssh.FingerprintSHA256(key)
			return nil
		})})
	if err != nil {
		return nil, hostKey, err
	}
	h.t.Cleanup(func() { _ = client.Close() })
	session, err := client.NewSession()
	if err != nil {
		h.t.Fatal(err)
	}
	c := &sftpClient{t: h.t, Client: client}
	c.in, _ = session.StdoutPipe()
	c.out, _ = session.StdinPipe()
	if err := session.RequestSubsystem("sftp"); err != nil {
		h.t.Fatal(err)
	}
	c.send(1, uint32(3))
	if kind, _ := c.receive(); kind != 2 {
		h.t.Fatalf("no SFTP version but %d", kind)
	}
	return c, hostKey, nil
}

func (c *sftpClient) send(kind byte, fields ...any) {
	packet := []byte{kind}
	for _, field := range fields {
		if text, ok := field.(string); ok {
			text = strings.TrimPrefix(text, "handle ")
			packet = append(binary.BigEndian.AppendUint32(packet, uint32(len(text))), text...)
			continue
		}
		packet, _ = binary.Append(packet, binary.BigEndian, field)
	}
	_, _ = c.out.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(packet))), packet...))
}

func (c *sftpClient) receive() (byte, []byte) {
	var size uint32
	if binary.Read(c.in, binary.BigEndian, &size) != nil {
		return 0, nil
	}
	packet := make([]byte, size)
	if _, err := io.ReadFull(c.in, packet); err != nil {
		return 0, nil
	}
	return packet[0], packet[1:]
}

// do sends a request and returns the answer as text: the code of a status, a
// handle, data, the names of a list, or the size and permissions of a file.
func (c *sftpClient) do(kind byte, fields ...any) string {
	c.send(kind, append([]any{uint32(7)}, fields...)...)
	kind, body := c.receive()
	if len(body) < 8 {
		return "gone"
	}
	body = body[4:]
	switch kind {
	case 101:
		return fmt.Sprint(body[3])
	case 102:
		return "handle " + string(body[4:]) // not to be taken for a code
	case 103:
		return string(body[4:])
	case 104:
		names, rest := []string{}, body[4:]
		for len(rest) > 0 {
			var entry struct {
				Name, Long string
				Flags      uint32
				Rest       []byte `ssh:"rest"`
			}
			if err := ssh.Unmarshal(rest, &entry); err != nil {
				c.t.Fatal(err)
			}
			if rest = entry.Rest; entry.Flags != 0 {
				rest = rest[20:]
			}
			names = append(names, entry.Name)
		}
		return strings.Join(names, " ")
	case 105:
		return fmt.Sprintf("%d %o", binary.BigEndian.Uint64(body[4:]), binary.BigEndian.Uint32(body[12:]))
	}
	return fmt.Sprintf("type %d", kind)
}

const (
	sftpOpen, sftpClose, sftpRead, sftpWrite, sftpSetstat, sftpOpendir, sftpReaddir = 3, 4, 5, 6, 9, 11, 12
	sftpRemove, sftpMkdir, sftpRmdir, sftpRealpath, sftpStat, sftpRename            = 13, 14, 15, 16, 17, 18
	sftpForReading, sftpForWriting                                                  = uint32(1), uint32(2 | 8 | 16)
	sftpNoAttributes                                                                = uint32(0)
)

func (c *sftpClient) expect(want string, kind byte, fields ...any) {
	c.t.Helper()
	if got := c.do(kind, fields...); got != want {
		c.t.Fatalf("request %d %.80v answered %q, want %q", kind, fields, got, want)
	}
}

func (c *sftpClient) put(path, text string) string {
	handle := c.do(sftpOpen, path, sftpForWriting, sftpNoAttributes)
	c.do(sftpWrite, handle, uint64(0), text)
	return c.do(sftpClose, handle)
}

func (c *sftpClient) list(path string) string {
	handle := c.do(sftpOpendir, path)
	listed := c.do(sftpReaddir, handle)
	c.do(sftpClose, handle)
	return listed
}

func TestTransferSFTP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	operator := map[string]string{"X-Simulator-Token": h.token}
	transfer := func(operation string, input map[string]any, want int) map[string]any {
		t.Helper()
		body, _ := json.Marshal(input)
		var out map[string]any
		_ = json.Unmarshal([]byte(h.json(h.token, "transfer", "TransferService."+operation, string(body), want)), &out)
		return out
	}
	object := func(key string, want int) string {
		t.Helper()
		return string(status(t, h.Server, "GET", "/sftp-files/"+key, "", want, operator))
	}
	key := func() (ssh.Signer, string) {
		_, private, _ := ed25519.GenerateKey(rand.Reader)
		signer, err := ssh.NewSignerFromKey(private)
		if err != nil {
			t.Fatal(err)
		}
		return signer, string(ssh.MarshalAuthorizedKey(signer.PublicKey()))
	}
	role := func(name, trusted, actions string) string {
		h.aws(h.token, "iam", "2010-05-08", url.Values{"Action": {"CreateRole"}, "RoleName": {name}, "AssumeRolePolicyDocument": {`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"` + trusted + `"},"Action":"sts:AssumeRole"}]}`}}.Encode(), 200)
		h.aws(h.token, "iam", "2010-05-08", url.Values{"Action": {"PutRolePolicy"}, "RoleName": {name}, "PolicyName": {"files"}, "PolicyDocument": {`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":[` + actions + `],"Resource":["arn:aws:s3:::sftp-files","arn:aws:s3:::sftp-files/*"]}]}`}}.Encode(), 200)
		return "arn:aws:iam::000000000000:role/" + name
	}
	status(t, h.Server, "PUT", "/sftp-files", "", 200, operator)
	status(t, h.Server, "PUT", "/sftp-files/secret.txt", "secret", 200, operator)
	all := role("sftp-all", "transfer.amazonaws.com", `"s3:*"`)
	reader := role("sftp-reader", "transfer.amazonaws.com", `"s3:GetObject"`)
	untrusting := role("sftp-untrusting", "ec2.amazonaws.com", `"s3:*"`)

	server := transfer("CreateServer", map[string]any{}, 200)["ServerId"].(string)
	describe := func() map[string]any {
		return transfer("DescribeServer", map[string]any{"ServerId": server}, 200)["Server"].(map[string]any)
	}
	signer, public := key()
	private := ssh.PublicKeys(signer)
	user := func(name, role string, more map[string]any) {
		t.Helper()
		input := map[string]any{"ServerId": server, "UserName": name, "Role": role, "SshPublicKeyBody": public}
		for member, value := range more {
			input[member] = value
		}
		transfer("CreateUser", input, 200)
	}
	user("alice", all, map[string]any{"HomeDirectoryType": "LOGICAL", "HomeDirectory": "/home", "HomeDirectoryMappings": []any{map[string]any{"Entry": "/home", "Target": "/sftp-files/${transfer:UserName}"}, map[string]any{"Entry": "/pub/shared", "Target": "/sftp-files/shared"}}})
	user("bob", all, map[string]any{"HomeDirectory": "/sftp-files/bob/", "Policy": `{"Version":"2012-10-17","Statement":[
		{"Effect":"Allow","Action":"s3:ListBucket","Resource":"arn:aws:s3:::${transfer:HomeBucket}","Condition":{"StringLike":{"s3:prefix":["${transfer:HomeFolder}/*","${transfer:HomeFolder}"]}}},
		{"Effect":"Allow","Action":["s3:PutObject","s3:GetObject"],"Resource":"arn:aws:s3:::${transfer:HomeDirectory}/*"}]}`})
	user("carol", reader, map[string]any{"HomeDirectory": "/sftp-files"})
	user("dave", untrusting, map[string]any{"HomeDirectory": "/sftp-files"})
	user("root", all, nil)

	port := h.port(server).Port
	if state := describe()["State"]; state != "ONLINE" {
		t.Fatalf("a server with an open port is %v", state)
	}
	login := func(name string) *sftpClient {
		t.Helper()
		c, _, err := h.sftp(port, name, private)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Only a registered key of the named user of this server signs in, and
	// nothing tells an unknown user from a wrong key.
	stranger, strange := key()
	other := ssh.PublicKeys(stranger)
	elsewhere := transfer("CreateServer", map[string]any{}, 200)["ServerId"]
	transfer("CreateUser", map[string]any{"ServerId": elsewhere, "UserName": "erin", "Role": all, "SshPublicKeyBody": strange}, 200)
	refusals := map[string]bool{}
	for _, attempt := range []struct {
		user   string
		method ssh.AuthMethod
	}{{"alice", other}, {"nobody", private}, {"root", private}, {"erin", other}} {
		c, _, err := h.sftp(port, attempt.user, attempt.method)
		if err == nil {
			t.Fatalf("%s signed in as %v", attempt.user, c)
		}
		refusals[err.Error()] = true
	}
	_, _, password := h.sftp(port, "alice", ssh.Password("secret"))
	if _, _, forged := h.sftp(port, "alice", ssh.PublicKeys(forgedKey{stranger, signer.PublicKey()})); password == nil || forged == nil || len(refusals) != 1 {
		t.Fatalf("refusals %v, password %v, forged signature %v", refusals, password, forged)
	}

	alice := login("alice")
	if session, err := alice.NewSession(); err != nil || session.Run("id") == nil {
		t.Fatalf("a command ran: %v", err)
	}
	if _, err := alice.Dial("tcp", strings.TrimPrefix(h.URL, "http://")); err == nil {
		t.Fatal("a connection was forwarded")
	}

	// A file is stored whole, whatever the order of its parts, or not at all.
	handle := alice.do(sftpOpen, "a.txt", sftpForWriting, sftpNoAttributes)
	alice.expect("0", sftpWrite, handle, uint64(6), "world")
	alice.expect("0", sftpWrite, handle, uint64(0), "hello ")
	object("alice/a.txt", 404)
	alice.expect("0", sftpClose, handle)
	if got := object("alice/a.txt", 200); got != "hello world" {
		t.Fatalf("stored %q", got)
	}
	handle = alice.do(sftpOpen, "gap.txt", sftpForWriting, sftpNoAttributes)
	alice.expect("0", sftpWrite, handle, uint64(1), "x")
	alice.expect("4", sftpClose, handle)
	handle = alice.do(sftpOpen, "large.bin", sftpForWriting, sftpNoAttributes)
	alice.expect("0", sftpWrite, handle, uint64(0), "x")
	alice.expect("4", sftpWrite, handle, uint64(8<<20), "x")
	alice.expect("4", sftpClose, handle)
	handle = alice.do(sftpOpen, "a.txt", sftpForReading, sftpNoAttributes)
	alice.expect("world", sftpRead, handle, uint64(6), uint32(100))
	alice.expect("1", sftpRead, handle, uint64(11), uint32(100))
	alice.expect("8", sftpOpen, "a.txt", uint32(2|4), sftpNoAttributes)
	alice.expect("4", sftpOpen, "a.txt", uint32(2|8|32), sftpNoAttributes)

	// The mappings are all there is.
	alice.expect("/", sftpRealpath, "../../..")
	alice.expect("2", sftpStat, "../secret.txt")
	alice.expect("2", sftpOpen, "/pub/new.txt", sftpForWriting, sftpNoAttributes)
	alice.expect("0", sftpMkdir, "/pub/shared/in", sftpNoAttributes)
	alice.expect("3", sftpRmdir, "/pub/shared")
	alice.expect("0 40755", sftpStat, "/pub")
	alice.expect("11 100644", sftpStat, "a.txt")
	if got := alice.list("/") + "|" + alice.list(".") + "|" + alice.list("/pub") + "|" + alice.list("/pub/shared"); got != "home pub|a.txt|shared|in" {
		t.Fatalf("listed %q", got)
	}
	alice.expect("8", sftpSetstat, "a.txt", sftpNoAttributes)
	alice.expect("0", sftpRename, "a.txt", "/pub/shared/in/b.txt")
	alice.expect("4", sftpRmdir, "/pub/shared/in")
	object("alice/a.txt", 404)
	if got := object("shared/in/b.txt", 200) + alice.put("a.txt", "again"); got != "hello world0" {
		t.Fatalf("renamed %q", got)
	}
	alice.expect("4", sftpRename, "a.txt", "/pub/shared/in/b.txt")

	// The role and the session policy both have to allow.
	bob, carol, dave := login("bob"), login("carol"), login("dave")
	if got := bob.put("b.txt", "bob") + bob.list(".") + bob.do(sftpRemove, "b.txt") + bob.do(sftpStat, "none") + bob.do(sftpStat, "../secret.txt") + bob.do(sftpStat, "../none") + bob.do(sftpOpendir, ".."); got != "0b.txt32333" {
		t.Fatalf("a session policy left %q", got)
	}
	handle = carol.do(sftpOpen, "secret.txt", sftpForReading, sftpNoAttributes)
	if got := carol.do(sftpRead, handle, uint64(0), uint32(9)) + carol.do(sftpOpen, "none", sftpForReading, sftpNoAttributes) + carol.do(sftpOpendir, ".") + carol.do(sftpOpen, "c.txt", sftpForWriting, sftpNoAttributes); got != "secret333" {
		t.Fatalf("a role that reads was allowed %q", got)
	}
	dave.expect("3", sftpStat, "secret.txt")
	for _, statement := range []string{`"Action":"s3:ListBucket","Resource":"*"`, `"Action":"s3:*","Resource":"*","Condition":null`} {
		transfer("UpdateUser", map[string]any{"ServerId": server, "UserName": "carol", "Policy": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` + statement + `}]}`}, 200)
		carol.expect("3", sftpRead, handle, uint64(0), uint32(9))
	}
	transfer("UpdateUser", map[string]any{"ServerId": server, "UserName": "carol", "Policy": ""}, 200)
	carol.expect("secret", sftpRead, handle, uint64(0), uint32(9))
	for more := range 10 {
		if _, err := dave.NewSession(); (err == nil) != (more < 9) {
			t.Fatalf("session %d: %v", more+2, err)
		}
	}

	// A connection that is lost stores nothing.
	handle = bob.do(sftpOpen, "lost.txt", sftpForWriting, sftpNoAttributes)
	bob.expect("0", sftpWrite, handle, uint64(0), "part")
	_ = bob.Close()

	fingerprint := describe()["HostKeyFingerprint"]
	h.stop()
	h = startPorts(t, path)
	port = h.port(server).Port
	alice, hostKey, err := h.sftp(port, "alice", private)
	if err != nil || hostKey != fingerprint {
		t.Fatalf("the host key %v became %s: %v", fingerprint, hostKey, err)
	}
	object("bob/lost.txt", 404)

	// Whatever ends the login ends it for the next request.
	handle = alice.do(sftpOpen, "late.txt", sftpForWriting, sftpNoAttributes)
	keys := transfer("DescribeUser", map[string]any{"ServerId": server, "UserName": "alice"}, 200)["User"].(map[string]any)["SshPublicKeys"].([]any)
	transfer("DeleteSshPublicKey", map[string]any{"ServerId": server, "UserName": "alice", "SshPublicKeyId": keys[0].(map[string]any)["SshPublicKeyId"]}, 200)
	alice.expect("3", sftpClose, handle)
	alice.expect("gone", sftpStat, ".")
	object("alice/late.txt", 404)
	carol = login("carol")
	transfer("StopServer", map[string]any{"ServerId": server}, 200)
	if got := carol.do(sftpStat, "secret.txt"); got != "3" && got != "gone" {
		t.Fatalf("a stopped server answered %q", got)
	}
	for deadline := time.Now().Add(20 * time.Second); describe()["State"] != "OFFLINE"; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a stopped server stays online")
		}
	}
	transfer("StartServer", map[string]any{"ServerId": server}, 200)
	port = h.port(server).Port
	login("carol")
	transfer("DeleteServer", map[string]any{"ServerId": server}, 200)
	h.stop()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var left int
	if err := db.QueryRow("SELECT count(*) FROM aws_transfer_host_keys").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d host keys left: %v", left, err)
	}
}
