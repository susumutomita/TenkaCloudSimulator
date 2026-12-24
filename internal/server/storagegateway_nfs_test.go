package server

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// nfsClient sends NFSv3 calls. What it sends and reads is spelled out here, so
// that a mistake in the XDR of the server cannot hide in shared code.
type nfsClient struct {
	t *testing.T
	net.Conn
	uid     uint32
	xid     int
	machine string
}

func (h *portHost) nfs(suffix string) *nfsClient {
	return &nfsClient{t: h.t, Conn: h.dial(h.port(suffix)), uid: 1000, machine: "host"}
}

func xdr(values ...any) []byte {
	var out []byte
	for _, value := range values {
		switch v := value.(type) {
		case int:
			out = binary.BigEndian.AppendUint32(out, uint32(v))
		case uint64:
			out = binary.BigEndian.AppendUint64(out, v)
		case string:
			out = binary.BigEndian.AppendUint32(out, uint32(len(v)))
			out = append(append(out, v...), make([]byte, -len(v)&3)...)
		}
	}
	return out
}

func (c *nfsClient) record(data []byte) {
	_, _ = c.Write(append(binary.BigEndian.AppendUint32(nil, 1<<31|uint32(len(data))), data...))
}

// call returns the status of a procedure and what follows it. A status over
// 1<<20 is an RPC error, and -1 a connection that ended.
func (c *nfsClient) call(program, procedure int, args ...any) (int, []byte) {
	credential := string(xdr(0, c.machine, int(c.uid), int(c.uid), 0))
	c.xid++
	c.record(append(xdr(c.xid, 0, 2, program, 3, procedure, 1, credential, 0, 0), xdr(args...)...))
	head := make([]byte, 4)
	if _, err := io.ReadFull(c, head); err != nil {
		return -1, nil
	}
	reply := make([]byte, binary.BigEndian.Uint32(head)&^(1<<31))
	if _, err := io.ReadFull(c, reply); err != nil {
		return -1, nil
	}
	if !bytes.HasPrefix(reply, xdr(c.xid, 1, 0, 0, 0)) || len(reply) < 24 {
		c.t.Fatalf("no reply to the call: %x", reply)
	}
	if accepted := int(binary.BigEndian.Uint32(reply[20:])); accepted != 0 {
		return 1<<20 + accepted, reply[24:]
	}
	return int(binary.BigEndian.Uint32(reply[24:])), reply[28:]
}

const (
	mountProgram = 100005
	nfsProgram   = 100003
)

func (c *nfsClient) want(status, procedure int, args ...any) []byte {
	c.t.Helper()
	got, body := c.call(nfsProgram, procedure, args...)
	if got != status {
		c.t.Fatalf("procedure %d: status %d, want %d", procedure, got, status)
	}
	return body
}

func (c *nfsClient) mount(path string) string {
	c.t.Helper()
	status, body := c.call(mountProgram, 1, path)
	if status != 0 {
		c.t.Fatal("mount status", status)
	}
	return string(body[4 : 4+binary.BigEndian.Uint32(body)])
}

func (c *nfsClient) lookup(dir, name string) string {
	c.t.Helper()
	body := c.want(0, 3, dir, name)
	return string(body[4 : 4+binary.BigEndian.Uint32(body)])
}

// create makes a file with a mode.
func (c *nfsClient) create(dir, name string, mode int) string {
	c.t.Helper()
	body := c.want(0, 8, dir, name, 0, 1, mode, 0, 0, 0, 0, 0)
	return string(body[8 : 8+binary.BigEndian.Uint32(body[4:])])
}

const unstable, fileSync = 0, 2

// write returns how the data is stored and the write verifier.
func (c *nfsClient) write(handle, data string, how int) (int, string) {
	c.t.Helper()
	body := c.want(0, 7, handle, uint64(0), len(data), how, data)
	rest := body[len(body)-16:]
	if int(binary.BigEndian.Uint32(rest)) != len(data) {
		c.t.Fatal("short write")
	}
	return int(binary.BigEndian.Uint32(rest[4:])), string(rest[8:])
}

func (c *nfsClient) read(handle string) string {
	c.t.Helper()
	body := c.want(0, 6, handle, uint64(0), 1<<20)[88:]
	return string(body[12 : 12+binary.BigEndian.Uint32(body)])
}

// names lists a directory with replies of at most count bytes.
func (c *nfsClient) names(dir string, count int) string {
	c.t.Helper()
	var names []string
	for cookie := uint64(0); ; {
		body := c.want(0, 16, dir, cookie, uint64(0), count)[88+8:]
		for binary.BigEndian.Uint32(body) == 1 {
			n := int(binary.BigEndian.Uint32(body[12:]))
			names = append(names, string(body[16:16+n]))
			body = body[16+(n+3)&^3:]
			cookie, body = binary.BigEndian.Uint64(body), body[8:]
		}
		if binary.BigEndian.Uint32(body[4:]) == 1 { // the end of the directory
			return strings.Join(names, " ")
		}
	}
}

// attributes returns the owner, the size and the ctime of a file.
func (c *nfsClient) attributes(handle string) (uid, size int, ctime string) {
	c.t.Helper()
	body := c.want(0, 1, handle)
	return int(binary.BigEndian.Uint32(body[12:])), int(binary.BigEndian.Uint64(body[20:])), string(body[76:84])
}

// ended waits until the server closes the connection.
func (c *nfsClient) ended() bool {
	_, err := c.Read(make([]byte, 1))
	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

type shareHost struct {
	*portHost
	gateway string
}

func (h shareHost) gatewayCall(operation, body string, want int) map[string]any {
	h.t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal([]byte(h.json(h.token, "storagegateway", "StorageGateway_20130630."+operation, body, want)), &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h shareHost) s3(method, path, body string, want int) string {
	h.t.Helper()
	headers := map[string]string{"X-Simulator-Token": h.token}
	if method == "PUT" {
		headers["Content-Type"], headers["X-Amz-Meta-Who"] = "text/x-s3", "s3"
	}
	return string(status(h.t, h.Server, method, path, body, want, headers))
}

// madeInS3 reports whether an object still has what s3 gave it.
func (h shareHost) madeInS3(path string) bool {
	h.t.Helper()
	response, _ := call(h.t, h.Server, "HEAD", path, "", map[string]string{"X-Simulator-Token": h.token})
	return response.Header.Get("Content-Type") == "text/x-s3" && response.Header.Get("X-Amz-Meta-Who") == "s3"
}

// role lets the shares use actions, except on the objects whose name starts
// with "denied".
func (h shareHost) role(actions string) {
	h.t.Helper()
	h.aws(h.token, "iam", "2010-05-08", "Action=PutRolePolicy&RoleName=share&PolicyName=files&PolicyDocument="+
		url.QueryEscape(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":[`+actions+`],"Resource":["arn:aws:s3:::team-files","arn:aws:s3:::team-files/*"]},{"Effect":"Deny","Action":"s3:PutObject","Resource":"arn:aws:s3:::team-files/denied*"}]}`), 200)
}

// share creates a file share of the bucket, or of a prefix in it, and returns
// its ARN and its Path.
func (h shareHost) share(prefix, settings string) (string, string) {
	h.t.Helper()
	arn := h.gatewayCall("CreateNFSFileShare", `{"GatewayARN":"`+h.gateway+`","ClientToken":"token-`+fmt.Sprint(time.Now().UnixNano())+`","Role":"arn:aws:iam::000000000000:role/share","LocationARN":"arn:aws:s3:::team-files`+prefix+`"`+settings+`}`, 200)["FileShareARN"].(string)
	info := h.gatewayCall("DescribeNFSFileShares", `{"FileShareARNList":["`+arn+`"]}`, 200)["NFSFileShareInfoList"].([]any)[0].(map[string]any)
	return arn, info["Path"].(string)
}

const allFiles = `"s3:ListBucket","s3:GetObject","s3:PutObject","s3:DeleteObject"`

func startShares(t *testing.T, path string) shareHost {
	t.Helper()
	h := shareHost{portHost: startPorts(t, path)}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request, _ := http.NewRequest("GET", h.URL+storageGatewayActivationPath+"?activationRegion=us-east-1", nil)
	request.Header.Set("X-Simulator-Token", h.token)
	redirect, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	redirect.Body.Close()
	location, _ := url.Parse(redirect.Header.Get("Location"))
	h.gateway = h.gatewayCall("ActivateGateway", `{"ActivationKey":"`+location.Query().Get("activationKey")+`","GatewayName":"files","GatewayTimezone":"GMT","GatewayRegion":"us-east-1","GatewayType":"FILE_S3"}`, 200)["GatewayARN"].(string)
	h.aws(h.token, "iam", "2010-05-08", "Action=CreateRole&RoleName=share&AssumeRolePolicyDocument="+
		url.QueryEscape(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"storagegateway.amazonaws.com"},"Action":"sts:AssumeRole"}]}`), 200)
	h.role(allFiles)
	status(t, h.Server, "PUT", "/team-files", "", 200, map[string]string{"X-Simulator-Token": h.token})
	return h
}

func TestAFileShareServesNFSClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startShares(t, path)
	h.s3("PUT", "/team-files/docs/hello.txt", "from S3", 200)
	arn, export := h.share("", "")
	if !regexp.MustCompile(`^/team-files-[0-9a-f]{32}$`).MatchString(export) {
		t.Fatal(export)
	}

	// Only the exact Path gives a handle, and only a handle that the share
	// gave out does anything.
	stranger := h.nfs(arn)
	for _, wrong := range []string{"/team-files", export[:len(export)-1], export + "/", export[:len(export)-1] + "g", ""} {
		if status, _ := stranger.call(mountProgram, 1, wrong); status != 13 {
			t.Fatal(wrong, status)
		}
	}
	if status, body := stranger.call(mountProgram, 5); status != 0 || len(body) != 0 {
		t.Fatalf("EXPORT tells %x", body)
	}
	c := h.nfs(arn)
	root := c.mount(export)
	forged := []byte(root)
	forged[7]++ // the handle of another file
	stranger.want(10001, 1, string(forged))
	stranger.want(10001, 1, root[:8])

	docs := c.lookup(root, "docs")
	if hello := c.lookup(docs, "hello.txt"); c.read(hello) != "from S3" {
		t.Fatal("an object is no file")
	}

	// Data that is not committed is read, but not in the bucket.
	draft := c.create(docs, "draft.txt", 0o640)
	how, verifier := c.write(draft, "first", unstable)
	if how != unstable || c.read(draft) != "first" || h.s3("GET", "/team-files/docs/draft.txt", "", 200) != "" {
		t.Fatal("UNSTABLE data", how)
	}
	if committed := string(c.want(0, 21, draft, uint64(0), 0)[92:]); committed != verifier || h.s3("GET", "/team-files/docs/draft.txt", "", 200) != "first" {
		t.Fatal("COMMIT")
	}
	response, _ := call(t, h.Server, "HEAD", "/team-files/docs/draft.txt", "", map[string]string{"X-Simulator-Token": h.token})
	if meta := response.Header; meta.Get("X-Amz-Meta-File-Permissions") != "0100640" || meta.Get("X-Amz-Meta-File-Owner") != "1000" || meta.Get("Content-Type") != "text/plain" {
		t.Fatal(meta)
	}
	if how, _ := c.write(draft, "FIRST", fileSync); how != fileSync || h.s3("GET", "/team-files/docs/draft.txt", "", 200) != "FIRST" {
		t.Fatal("FILE_SYNC", how)
	}
	other := h.nfs(arn)
	other.uid = 2000
	other.want(13, 6, draft, uint64(0), 10) // mode 0640 of another user
	other.uid = 0
	other.want(13, 6, draft, uint64(0), 10)             // RootSquash
	other.want(1, 2, draft, 1, 0o777, 0, 0, 0, 0, 0, 0) // chmod
	c.want(0, 9, root, "own", 1, 0o755, 0, 0, 0, 0, 0)
	other.want(13, 8, other.lookup(root, "own"), "x", 0, 0, 0, 0, 0, 0, 0)
	c.want(0, 13, root, "own")
	c.want(17, 8, docs, "draft.txt", 1, 0, 0, 0, 0, 0, 0) // GUARDED

	// A rename keeps the handle, and a directory outlives its last file.
	c.want(0, 14, docs, "draft.txt", root, "final.txt")
	c.want(66, 13, root, "docs")
	c.want(0, 12, docs, "hello.txt")
	if names := c.names(root, 4096) + "|" + c.names(docs, 4096); names != ". .. docs final.txt|. .." || c.read(draft) != "FIRST" {
		t.Fatal(names)
	}
	c.want(0, 13, root, "docs")
	c.want(70, 1, docs)
	c.want(10004, 10, root, "link", 0, 0, 0, 0, 0, 0, "target")
	c.want(27, 7, draft, uint64(8<<20), 1, fileSync, "x")
	c.want(22, 8, root, "a/b", 0, 0, 0, 0, 0, 0, 0)

	// Data that cannot be stored is lost, which the verifier tells.
	_, before := c.write(draft, "never", unstable)
	h.role(`"s3:ListBucket","s3:GetObject"`)
	c.want(13, 21, draft, uint64(0), 0)
	c.want(13, 7, draft, uint64(0), 1, fileSync, "x")
	c.want(13, 12, root, "final.txt")
	if c.read(draft) != "FIRST" {
		t.Fatal("lost data is still read")
	}
	h.role(`"s3:ListBucket"`)
	c.want(13, 1, draft)
	h.role(allFiles)
	_, after := c.write(draft, "saved", fileSync)
	if after == before {
		t.Fatal("the verifier hides that data was lost")
	}

	// So is what a connection did not commit: half of a file is no object.
	other.uid = 1000
	other.write(draft, "half", unstable)
	other.Close()
	for deadline := time.Now().Add(20 * time.Second); c.read(draft) != "saved" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if verifier := string(c.want(0, 21, draft, uint64(0), 0)[92:]); verifier == after || c.read(draft) != "saved" || h.s3("GET", "/team-files/final.txt", "", 200) != "saved" {
		t.Fatal("uncommitted data outlives its connection")
	}
	if !stranger.ended() {
		t.Fatal("a client that knows no Path counts as signed in")
	}

	// Handles outlive a restart, but not their share.
	port := h.port(arn).Port
	h.stop()
	gateway := h.gateway
	h = shareHost{startPorts(t, path), gateway}
	c = h.nfs(arn)
	if h.port(arn).Port != port || c.read(draft) != "saved" {
		t.Fatal("the share changed over a restart")
	}
	h.aws(h.token, "iam", "2010-05-08", "Action=DeleteRolePolicy&RoleName=share&PolicyName=files", 200)
	c.want(13, 1, root)
	h.role(allFiles)
	h.gatewayCall("DeleteFileShare", `{"FileShareARN":"`+arn+`"}`, 200)
	if status, _ := c.call(nfsProgram, 1, root); status != 70 && status != -1 {
		t.Fatal("a deleted share answers", status)
	}
	if !c.ended() || h.s3("GET", "/team-files/final.txt", "", 200) != "saved" {
		t.Fatal("the connection outlives the share, or the objects do not")
	}
	arn, _ = h.share("", "")
	h.nfs(arn).want(10001, 1, root)
}

func TestFileShareSettingsDecideOnNFSClients(t *testing.T) {
	h := startShares(t, filepath.Join(t.TempDir(), "state.sqlite"))
	h.s3("PUT", "/team-files/a", "1", 200)
	arn, export := h.share("", `,"ClientList":["10.0.0.0/8","192.168.0.1"]`)
	if status, _ := h.nfs(arn).call(mountProgram, 1, export); status != 13 {
		t.Fatal("ClientList admits this computer", status)
	}
	h.gatewayCall("DeleteFileShare", `{"FileShareARN":"`+arn+`"}`, 200)
	arn, export = h.share("", `,"ClientList":["127.0.0.0/8"],"ReadOnly":true`)
	c := h.nfs(arn)
	root := c.mount(export)
	a := c.lookup(root, "a")
	c.want(30, 7, a, uint64(0), 1, unstable, "x")
	c.want(30, 8, root, "b", 0, 0, 0, 0, 0, 0, 0)
	c.want(30, 12, root, "a")
	c.want(30, 14, root, "a", root, "b")
	if c.read(a) != "1" {
		t.Fatal("a read-only share cannot be read")
	}

	// Arguments that are cut off run nothing, and a record that is no call or
	// too long ends the connection.
	if status, _ := c.call(nfsProgram, 12, root); status != 1<<20+4 {
		t.Fatal("GARBAGE_ARGS", status)
	}
	if status, _ := c.call(nfsProgram, 99); status != 1<<20+3 {
		t.Fatal("PROC_UNAVAIL", status)
	}
	for _, bad := range [][]byte{{0xff, 0xff, 0xff, 0xff}, {0, 0, 0, 0}, {0x80, 0, 0, 3, 1, 2, 3}, append([]byte{0x80, 0, 0, 40}, bytes.Repeat([]byte{0xff}, 40)...)} {
		c := h.nfs(arn)
		_ = c.SetDeadline(time.Now().Add(5 * time.Second)) // before the time to sign in ends
		if _, err := c.Write(bad); err != nil || !c.ended() {
			t.Fatalf("%x: %v", bad, err)
		}
	}
	h.nfs(arn).want(0, 1, root)
}

// Uncommitted data becomes an object only on top of the object it changes.
func TestUncommittedDataBelongsToOneObject(t *testing.T) {
	h := startShares(t, filepath.Join(t.TempDir(), "state.sqlite"))
	arn, export := h.share("", "")
	c := h.nfs(arn)
	root := c.mount(export)

	// S3 replaces the object: clients see it at once, and nothing hides it.
	h.s3("PUT", "/team-files/doc", "before", 200)
	doc := c.lookup(root, "doc")
	c.write(doc, "x", unstable)
	h.s3("PUT", "/team-files/doc", "after", 200)
	if c.read(doc) != "after" {
		t.Fatal("uncommitted data hides a new object")
	}
	c.want(5, 7, doc, uint64(1), 1, unstable, "y")
	c.want(5, 21, doc, uint64(0), 0)
	if h.s3("GET", "/team-files/doc", "", 200) != "after" {
		t.Fatal("COMMIT replaced an object that the client never saw")
	}
	c.write(doc, "A", fileSync)

	// Another client is not in the way, and learns that its data is gone.
	other := h.nfs(arn)
	c.write(doc, "x", unstable)
	h.s3("PUT", "/team-files/doc", "newer", 200)
	other.want(5, 21, doc, uint64(0), 0)
	_, before := c.write(doc, "x", unstable)
	h.s3("PUT", "/team-files/doc", "latest", 200)
	other.write(doc, "L", unstable)
	other.want(0, 21, doc, uint64(0), 0)
	if after := string(c.want(0, 21, doc, uint64(0), 0)[92:]); after == before || h.s3("GET", "/team-files/doc", "", 200) != "Latest" {
		t.Fatal("old data came back, or its client does not know that it is gone")
	}

	// A rename gives an object that was uploaded in parts another ETag.
	upload := regexp.MustCompile("<UploadId>(.*)</UploadId>").FindStringSubmatch(h.s3("POST", "/team-files/parts/doc?uploads", "", 200))[1]
	part, _ := call(t, h.Server, "PUT", "/team-files/parts/doc?partNumber=1&uploadId="+upload, "data", map[string]string{"X-Simulator-Token": h.token})
	h.s3("POST", "/team-files/parts/doc?uploadId="+upload, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+part.Header.Get("ETag")+"</ETag></Part></CompleteMultipartUpload>", 200)
	parts := c.lookup(c.lookup(root, "parts"), "doc")
	c.write(parts, "D", unstable)
	c.want(0, 14, root, "parts", root, "moved")
	c.want(0, 21, parts, uint64(0), 0)
	if h.s3("GET", "/team-files/moved/doc", "", 200) != "Data" {
		t.Fatal("a rename lost uncommitted data")
	}

	// The name becomes a directory.
	folder := c.create(root, "folder", 0o644)
	c.write(folder, "data", unstable)
	h.s3("PUT", "/team-files/folder/", "", 200)
	c.want(5, 21, folder, uint64(0), 0)
	if h.s3("GET", "/team-files/folder/", "", 200) != "" {
		t.Fatal("COMMIT stored a file in a folder object")
	}

	// Another user makes a file with the name of one that S3 deleted.
	private := c.create(root, "private", 0o600)
	c.write(private, "secret", unstable)
	h.s3("DELETE", "/team-files/private", "", 204)
	other.uid = 2000
	if fresh := other.create(root, "private", 0o600); other.read(fresh) != "" || fresh == private {
		t.Fatal("a new file has the data of the deleted one")
	}
	c.want(70, 21, private, uint64(0), 0)

	// A full memory refuses each WRITE, small or large, and keeps the rest.
	big, refused := []string{}, 0
	for i := 0; refused == 0 && i < 17; i++ {
		big = append(big, c.create(root, fmt.Sprint("big", i), 0o666))
		refused, _ = c.call(nfsProgram, 7, big[i], uint64(8<<20-1), 1, unstable, "x")
	}
	for _, size := range []int{1 << 10, 60 << 10, 65 << 10, 256 << 10} {
		for _, how := range []int{unstable, fileSync} {
			if status, _ := c.call(nfsProgram, 7, big[len(big)-1], uint64(8<<20-size), size, how, strings.Repeat("x", size)); refused != 28 || status != 28 && (how == unstable || status != 0 || size > 60<<10) {
				t.Fatal(refused, size, how, status)
			}
		}
	}
	c.want(0, 21, big[0], uint64(0), 0)
	if len(h.s3("GET", "/team-files/big0", "", 200)) != 8<<20 {
		t.Fatal("a refused WRITE lost the data of another file")
	}
}

func TestNFSClientsKeepWhatS3Has(t *testing.T) {
	h := startShares(t, filepath.Join(t.TempDir(), "state.sqlite"))
	h.s3("PUT", "/team-files/in/kept", "1", 200)
	h.s3("PUT", "/team-files/in/marker/", "content", 200)
	h.s3("PUT", "/team-files/in/implied/x", "", 200)
	for i := range 1001 {
		h.s3("PUT", fmt.Sprint("/team-files/in/many/", i), "", 200)
	}
	arn, export := h.share("/in/", `,"FileShareName":"in","Squash":"AllSquash","NFSFileShareDefaults":{"FileMode":"0666","DirectoryMode":"0777","GroupId":65534,"OwnerId":65534}`)
	c := h.nfs(arn)
	root := c.mount(export)
	if names := c.names(root, 4096); names != ". .. implied kept many marker" {
		t.Fatal(names)
	}
	marker := c.lookup(root, "marker")
	c.want(0, 2, marker, 1, 0o755, 0, 0, 0, 0, 0, 0) // chmod
	if h.s3("GET", "/team-files/in/marker/", "", 200) != "content" || !h.madeInS3("/team-files/in/marker/") {
		t.Fatal("SETATTR changed the folder object")
	}
	kept := c.lookup(root, "kept")
	c.write(kept, "2", fileSync)
	c.want(0, 7, kept, uint64(1000), 0, fileSync, "")
	if h.s3("GET", "/team-files/in/kept", "", 200) != "2" || !h.madeInS3("/team-files/in/kept") {
		t.Fatal("WRITE changed more than the data")
	}
	c.write(kept, "3", unstable)
	committed := string(c.want(0, 21, kept, uint64(0), 0)[84:92])
	if _, _, ctime := c.attributes(kept); ctime != committed {
		t.Fatal("COMMIT returns attributes that nobody else sees")
	}

	// Guards and verifiers decide, and the same call runs only once.
	c.want(10002, 2, kept, 1, 0o600, 0, 0, 0, 0, 0, 1, 0, 0)
	c.want(0, 8, root, "once", 2, uint64(1))
	c.want(0, 8, root, "once", 2, uint64(1))
	c.want(17, 8, root, "once", 2, uint64(2))
	if uid, _, _ := c.attributes(c.lookup(root, "once")); uid != 65534 {
		t.Fatal("AllSquash left user", uid)
	}
	c.want(0, 12, root, "once")

	// A call gets the first reply again when its connection ended. Any other
	// call with the same ID runs: an ID can repeat.
	send := func(want int, machine string, uid uint32, xid, procedure int, args ...any) *nfsClient {
		t.Helper()
		c := h.nfs(arn)
		c.machine, c.uid, c.xid = machine, uid, xid-1
		c.want(want, procedure, args...)
		return c
	}
	lock := []any{root, "lock", 1, 0, 0, 0, 0, 0, 0} // GUARDED
	first := send(0, "host", 1, 900, 8, lock...)
	first.xid--
	first.want(17, 8, lock...)
	send(17, "host", 1, 900, 8, lock...)
	first.Close()
	send(17, "else", 1, 900, 8, lock...)
	send(17, "host", 2, 900, 8, lock...)
	send(0, "host", 1, 900, 8, root, "file", 1, 0, 0, 0, 0, 0, 0)
	c.lookup(root, "file")
	send(0, "host", 1, 900, 8, lock...)

	send(0, "host", 1, 901, 12, root, "file").Close()
	c.create(root, "file", 0o644)
	send(0, "host", 1, 901, 12, root, "file") // the reply to the first, and the new file stays
	send(20, "host", 1, 901, 13, root, "file")
	first = send(0, "host", 1, 902, 12, root, "file")
	first.write(first.create(root, "file", 0o644), "x", fileSync)
	first.Close()
	send(0, "host", 1, 902, 12, root, "file") // its client went on, so this is another call
	c.want(2, 3, root, "file")

	// So does a client that writes to the file. The size of both calls is 0.
	file := c.create(root, "file", 0o666)
	for procedure, args := range map[int][]any{8: {root, "file", 0, 0, 0, 0, 1, uint64(0), 0, 0}, 2: {file, 0, 0, 0, 1, uint64(0), 0, 0, 0}} {
		for _, text := range []string{"first and long", "second"} {
			first = send(0, "host", 1, 903, procedure, args...)
			first.write(file, text, fileSync)
			first.Close()
			if got := h.s3("GET", "/team-files/in/file", "", 200); got != text {
				t.Fatal(procedure, got)
			}
		}
	}

	// A write of another client is no sign, so the call that empties the file runs once.
	empty := []any{file, 0, 0, 0, 1, uint64(0), 0, 0, 0}
	first = send(0, "host", 1, 905, 2, empty...)
	c.write(file, "of another client", fileSync)
	first.Close()
	send(0, "host", 1, 905, 2, empty...)
	if got := h.s3("GET", "/team-files/in/file", "", 200); got != "of another client" {
		t.Fatal(got)
	}

	// An equal call waits for the end of the first connection. It does not hold
	// up others, and what they change meanwhile counts.
	c.want(0, 12, root, "lock")
	first, second, reply := send(0, "host", 1, 904, 8, lock...), h.nfs(arn), make(chan int)
	second.uid, second.xid = 1, 903
	go func() {
		status, _ := second.call(nfsProgram, 8, lock...)
		reply <- status
	}()
	time.Sleep(100 * time.Millisecond)
	first.want(0, 12, root, "lock")
	first.Close()
	if status := <-reply; status != 0 {
		t.Fatal("the second CREATE did not wait, or the REMOVE waited for it", status)
	}
	c.lookup(root, "lock")

	// Moving the last file out of a directory keeps the directory.
	implied := c.lookup(root, "implied")
	c.want(0, 14, implied, "x", root, "y")
	c.attributes(implied)
	many := c.lookup(root, "many")
	for _, count := range []int{64 << 10, 4096} {
		if n := len(strings.Fields(c.names(many, count))); n != 1003 {
			t.Fatal("READDIR lists", n)
		}
	}
	c.want(18, 14, root, "many", root, "more")
	h.gatewayCall("DeleteFileShare", `{"FileShareARN":"`+arn+`"}`, 200)

	arn, export = h.share("", `,"Squash":"NoSquash"`)
	c = h.nfs(arn)
	root = c.mount(export)
	c.create(root, "a", 0o600)
	c.want(13, 14, root, "a", root, "denied")
	c.want(0, 9, root, "tmp", 1, 0o1777, 0, 0, 0, 0, 0)
	tmp := c.lookup(root, "tmp")
	c.create(tmp, "mine", 0o666)
	c.uid = 2000
	c.want(13, 12, tmp, "mine") // the sticky bit
}
