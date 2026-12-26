package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// fsx calls an operation of Amazon FSx.
func (h *portHost) fsx(operation, body string, want int) map[string]any {
	h.t.Helper()
	out := map[string]any{}
	if err := json.Unmarshal([]byte(h.json(h.token, "fsx", "AWSSimbaAPIService_v20180301."+operation, body, want)), &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

// at returns the text at a path of an answer; a number in the path is an index.
func at(value any, path string) string {
	for _, part := range strings.Split(path, ".") {
		switch v := value.(type) {
		case map[string]any:
			value = v[part]
		case []any:
			value = v[int(part[0]-'0')]
		}
	}
	text, _ := value.(string)
	return text
}

const noSquash = `"NfsExports":[{"ClientConfigurations":[{"Clients":"*","Options":["rw","crossmnt","no_root_squash"]}]}]`

// zfs creates a file system and returns its ARN and ID and the ID and path of
// its root volume.
func (h *portHost) zfs(root string) (arn, id, volume, path string) {
	h.t.Helper()
	made := h.fsx("CreateFileSystem", `{"FileSystemType":"OPENZFS","StorageCapacity":64,"SubnetIds":["subnet-0a1b2c3d"],"OpenZFSConfiguration":{"DeploymentType":"SINGLE_AZ_1","ThroughputCapacity":64,"RootVolumeConfiguration":{`+root+`}}}`, 200)["FileSystem"]
	volume = at(made, "OpenZFSConfiguration.RootVolumeId")
	path = at(h.fsx("DescribeVolumes", `{"VolumeIds":["`+volume+`"]}`, 200), "Volumes.0.OpenZFSConfiguration.VolumePath")
	return at(made, "ResourceARN"), at(made, "FileSystemId"), volume, path
}

// volume creates a volume and returns its ID.
func (h *portHost) volume(name, parent, settings string, want int) string {
	h.t.Helper()
	return at(h.fsx("CreateVolume", `{"VolumeType":"OPENZFS","Name":"`+name+`","OpenZFSConfiguration":{"ParentVolumeId":"`+parent+`"`+settings+`}}`, want), "Volume.VolumeId")
}

func (h *portHost) exports(volume, clients, options string) {
	h.t.Helper()
	h.fsx("UpdateVolume", `{"VolumeId":"`+volume+`","OpenZFSConfiguration":{"NfsExports":[{"ClientConfigurations":[{"Clients":"`+clients+`","Options":[`+options+`]}]}]}}`, 200)
}

func (c *nfsClient) chmod(handle string, mode, status int) {
	c.t.Helper()
	c.want(status, 2, handle, 1, mode, 0, 0, 0, 0, 0, 0)
}

func TestOpenZFSVolumesServeNFSClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	arn, system, volume, export := h.zfs(noSquash)
	if !regexp.MustCompile(`^/fsx-[0-9a-f]{32}$`).MatchString(export) {
		t.Fatal(export)
	}
	c := h.nfs(arn)
	described := h.fsx("DescribeFileSystems", `{"FileSystemIds":["`+system+`"]}`, 200)["FileSystems"]
	if at(described, "0.Lifecycle") != "AVAILABLE" || at(described, "0.OpenZFSConfiguration.EndpointIpAddress") != "127.0.0.1" {
		t.Fatal(described)
	}
	if v := h.fsx("DescribeVolumes", `{"VolumeIds":["`+volume+`"]}`, 200)["Volumes"]; at(v, "0.Lifecycle") != "AVAILABLE" {
		t.Fatal(v)
	}
	for _, wrong := range []string{"/fsx", export[:len(export)-1], export[:len(export)-1] + "g", ""} {
		if status, _ := c.call(mountProgram, 1, wrong); status != 13 {
			t.Fatal(wrong, status)
		}
	}

	// The root directory belongs to root, who is not squashed here.
	root := c.mount(export)
	c.want(13, 8, root, "x", 0, 0, 0, 0, 0, 0, 0)
	// The path is enough to sign the ID of any file; the root volume is mounted in no other.
	number := binary.BigEndian.AppendUint64(nil, binary.BigEndian.Uint64([]byte(root))&^0xffffffff|2)
	mac := hmac.New(sha256.New, []byte(strings.TrimPrefix(export, "/fsx-")))
	mac.Write(number)
	c.want(70, 1, string(mac.Sum(number)))
	c.uid = 0
	c.chmod(root, 0o777, 0)
	c.uid = 1000
	draft := c.create(root, "draft", 0o640)
	if how, _ := c.write(draft, "first", unstable); how != fileSync || c.read(draft) != "first" {
		t.Fatal("a write is not stored", how)
	}
	// Data that crosses the blocks, a hole, and the zeros after a shorter size.
	c.want(0, 7, draft, uint64(128<<10-2), 4, fileSync, "abcd")
	c.want(0, 2, draft, 0, 0, 0, 1, uint64(128<<10+1), 0, 0, 0)
	c.want(0, 2, draft, 0, 0, 0, 1, uint64(300<<10), 0, 0, 0)
	if data := string(c.want(0, 6, draft, uint64(128<<10-4), 8)[88+12:]); data != "\x00\x00abc\x00\x00\x00" {
		t.Fatalf("%q", data)
	}
	c.want(27, 7, draft, uint64(64<<20), 1, fileSync, "x")
	c.want(0, 2, draft, 0, 0, 0, 1, uint64(5), 0, 0, 0)
	c.want(0, 2, draft, 0, 0, 0, 1, uint64(128<<10+1), 0, 0, 0)
	if data := string(c.want(0, 6, draft, uint64(128<<10), 8)[88+12:]); data != "\x00\x00\x00\x00" {
		t.Fatalf("%q", data)
	}
	c.want(0, 2, draft, 0, 0, 0, 1, uint64(5), 0, 0, 0)
	other := h.nfs(arn)
	other.uid = 2000
	other.want(13, 6, draft, uint64(0), 10)
	c.want(1, 2, draft, 0, 1, 2000, 0, 0, 0, 0, 0) // only root gives files away

	c.want(0, 9, root, "docs", 1, 0o755, 0, 0, 0, 0, 0)
	docs := c.lookup(root, "docs")
	c.want(0, 9, docs, "deep", 1, 0o755, 0, 0, 0, 0, 0)
	c.want(22, 14, root, "docs", c.lookup(docs, "deep"), "loop")
	c.want(0, 14, root, "draft", docs, "final")
	c.want(66, 13, root, "docs")
	link := []any{docs, "link", 0, 0, 0, 0, 0, 0, "final"}
	c.want(0, 10, link...)
	again := h.nfs(arn) // a client whose connection ended before the reply
	again.xid = c.xid - 1
	c.Close()
	c = again
	c.want(0, 10, link...)
	if target := c.want(0, 5, c.lookup(docs, "link"))[88:]; string(target[4:9]) != "final" {
		t.Fatalf("%q", target)
	}
	c.want(22, 5, draft)
	c.want(10004, 15, draft, docs, "hard")
	if names := c.names(root, 4096) + "|" + c.names(docs, 200); names != ". .. docs|. .. final deep link" || c.read(draft) != "first" {
		t.Fatal(names)
	}
	if below := c.mount(export + "/docs/"); c.lookup(below, "final") != draft {
		t.Fatal("a directory cannot be mounted")
	}
	for below, want := range map[string]int{"/none": 2, "/docs/final": 20, "/docs/..": 22, "/" + strings.Repeat("n", 256): 63} {
		if status, _ := c.call(mountProgram, 1, export+below); status != want {
			t.Fatal(below, status)
		}
	}

	// Files, handles and the path outlive a restart, and go with the file system.
	h.stop()
	h = startPorts(t, path)
	c = h.nfs(arn)
	if c.read(draft) != "first" {
		t.Fatal("the file is gone")
	}
	h.fsx("DeleteFileSystem", `{"FileSystemId":"`+system+`","OpenZFSConfiguration":{"SkipFinalBackup":true}}`, 200)
	if status, _ := c.call(nfsProgram, 1, draft); status != 70 && status != -1 {
		t.Fatal("a deleted file system serves files", status)
	}
	if left := h.left(path); left != "0 0 0 0" {
		t.Fatal(left)
	}
}

// left counts the trees, records, blocks and bytes that the simulator keeps.
func (h *portHost) left(path string) string {
	h.t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		h.t.Fatal(err)
	}
	defer db.Close()
	var left string
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM aws_fsx_trees)||' '||records||' '||(SELECT count(*) FROM aws_fsx_blocks)||' '||bytes FROM aws_fsx_usage`).Scan(&left); err != nil {
		h.t.Fatal(err)
	}
	return left
}

func TestOpenZFSExportsDecideOnNFSClients(t *testing.T) {
	h := startPorts(t, filepath.Join(t.TempDir(), "state.sqlite"))
	arn, _, root, export := h.zfs(noSquash)
	c := h.nfs(arn)
	c.uid = 0
	top := c.mount(export)
	c.create(top, "taken", 0o644)
	h.volume("taken", root, "", 400)
	for _, option := range []string{"secure", "subtree_check", "rw,crossmnt", "anonuid=-1", "anonuid=", "sec=krb5"} {
		h.volume("bad", root, `,"NfsExports":[{"ClientConfigurations":[{"Clients":"10.0.0.1","Options":["`+option+`"]}]}]`, 400)
	}
	inner := h.volume("inner", root, "", 200)
	if made := h.fsx("CreateVolume", `{"VolumeType":"OPENZFS","Name":"deep","OpenZFSConfiguration":{"ParentVolumeId":"`+inner+`"}}`, 200); at(made, "Volume.Lifecycle") != "PENDING" {
		t.Fatal(made)
	}

	// A volume is mounted in the one above it, and by its own path.
	below := c.lookup(top, "inner")
	if below != c.mount(export+"/inner") || c.names(top, 4096) != ". .. taken inner" || c.mount(export+"/inner/deep") != c.lookup(below, "deep") {
		t.Fatal("volumes are not mounted in each other")
	}
	c.want(13, 13, top, "inner")
	c.want(13, 14, top, "inner", top, "moved")
	c.want(17, 9, top, "inner", 0, 0, 0, 0, 0, 0)
	c.want(13, 8, below, "x", 0, 0, 0, 0, 0, 0, 0) // the default squashes root

	h.exports(inner, "127.0.0.0/8", `"rw","all_squash","anonuid=0","anongid=7"`)
	c.uid = 1000
	made := c.create(below, "x", 0o600)
	if uid, _, _ := c.attributes(made); uid != 0 {
		t.Fatal("anonuid", uid)
	}
	h.exports(inner, "127.0.0.1", `"no_root_squash"`) // read-only without rw
	c.uid = 0
	c.want(30, 7, made, uint64(0), 1, fileSync, "x")
	c.want(30, 12, below, "x")
	if granted := c.want(0, 4, made, 63)[88:]; binary.BigEndian.Uint32(granted) != 1 {
		t.Fatalf("access %x", granted)
	}
	h.exports(inner, "10.0.0.0/8", `"ro"`) // for others; the volume above admits this client
	c.want(0, 7, made, uint64(0), 1, fileSync, "x")
	c.want(18, 14, top, "taken", below, "moved")
	h.fsx("UpdateVolume", `{"VolumeId":"`+inner+`","Name":"renamed","OpenZFSConfiguration":{"ReadOnly":true}}`, 200)
	c.want(30, 7, made, uint64(0), 1, fileSync, "x")
	c.want(2, 3, top, "inner")

	h.exports(root, "*", `"rw","no_root_squash"`)
	hidden := c.lookup(top, "renamed")
	if hidden == below || c.names(hidden, 4096) != ". .." {
		t.Fatal("a client crosses into a volume without crossmnt")
	}
	c.want(30, 8, hidden, "x", 0, 0, 0, 0, 0, 0, 0)
	c.mount(export + "/renamed")
	h.exports(root, "10.0.0.0/8", `"rw"`)
	c.want(13, 1, top)
	c.want(13, 1, made)
	if status, _ := c.call(mountProgram, 1, export); status != 13 {
		t.Fatal(status)
	}
	h.exports(root, "*", `"rw"`)
	h.fsx("DeleteVolume", `{"VolumeId":"`+inner+`","OpenZFSConfiguration":{"Options":["DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"]}}`, 200)
	c.want(70, 1, made)
	c.want(2, 3, top, "renamed")
}

func TestOpenZFSBackupsKeepFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	arn, system, root, export := h.zfs(noSquash)
	h.volume("inner", root, `,`+noSquash, 200)
	c := h.nfs(arn)
	c.uid = 0
	top := c.mount(export)
	file, below := c.create(top, "a", 0o644), c.create(c.lookup(top, "inner"), "b", 0o644)
	c.write(file, "before", fileSync)
	c.write(below, "inside", fileSync)
	backup := h.fsx("CreateBackup", `{"FileSystemId":"`+system+`"}`, 200)["Backup"].(map[string]any)
	if backup["SizeInBytes"].(float64) != 8192 {
		t.Fatal(backup)
	}
	c.write(file, "after!", fileSync)
	if left := h.left(path); left != "4 12 3 12288" {
		t.Fatal(left)
	}
	h.fsx("DeleteFileSystem", `{"FileSystemId":"`+system+`","OpenZFSConfiguration":{"SkipFinalBackup":true,"Options":["DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"]}}`, 200)

	restored := h.fsx("CreateFileSystemFromBackup", `{"BackupId":"`+at(backup, "BackupId")+`","SubnetIds":["subnet-0a1b2c3d"]}`, 200)["FileSystem"]
	h.fsx("DeleteBackup", `{"BackupId":"`+at(backup, "BackupId")+`"}`, 200)
	volumes := h.fsx("DescribeVolumes", `{}`, 200)["Volumes"]
	if at(volumes, "0.OpenZFSConfiguration.VolumePath") == export {
		t.Fatal("two file systems have one path")
	}
	c = h.nfs(at(restored, "ResourceARN"))
	c.uid = 0
	inner := c.mount(at(volumes, "1.OpenZFSConfiguration.VolumePath"))
	top = c.mount(at(volumes, "0.OpenZFSConfiguration.VolumePath"))
	if c.lookup(top, "inner") != inner || c.read(c.lookup(top, "a")) != "before" || c.read(c.lookup(inner, "b")) != "inside" {
		t.Fatal("a backup does not bring the files back")
	}
	c.want(10001, 1, file)
	if left := h.left(path); left != "2 6 2 8192" {
		t.Fatal(left)
	}
}

// A full store refuses a write and keeps what it has.
func TestOpenZFSFilesAreBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	arn, system, volume, export := h.zfs(noSquash)
	c := h.nfs(arn)
	c.uid = 0
	root := c.mount(export)
	file := c.create(root, "a", 0o644)
	c.write(file, "kept", fileSync)
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	limit := func(change string) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := db.Exec("UPDATE aws_fsx_usage SET " + change); err == nil {
				return
			} else if time.Now().After(end) {
				t.Fatal(err)
			}
		}
	}
	limit("bytes=bytes+(64<<20)-4096")
	sparse := c.create(root, "b", 0o644)
	c.want(28, 7, sparse, uint64(0), 1, fileSync, "x")
	c.want(0, 2, sparse, 0, 0, 0, 1, uint64(9), 0, 0, 0)
	c.want(0, 2, sparse, 0, 0, 0, 1, uint64(5), 0, 0, 0) // a hole takes no room
	c.write(file, "same", fileSync)                      // in the place of the former block
	limit("bytes=4096, records=50000")
	c.want(28, 8, root, "c", 0, 0, 0, 0, 0, 0, 0)
	refused := func(operation, body string) {
		t.Helper()
		if refusal := h.fsx(operation, body, 400); !strings.Contains(at(refusal, "__type"), "ServiceLimitExceeded") {
			t.Fatal(refusal)
		}
	}
	refused("CreateVolume", `{"VolumeType":"OPENZFS","Name":"v","OpenZFSConfiguration":{"ParentVolumeId":"`+volume+`"}}`)
	limit("records=49997") // a backup has three files and a block
	refused("CreateBackup", `{"FileSystemId":"`+system+`"}`)
	limit("records=50002") // what needs no room works in any case
	c.chmod(file, 0o600, 0)
	c.want(0, 12, root, "b")
	if names := c.names(root, 4096); names != ". .. a" || c.read(file) != "same" {
		t.Fatal(names)
	}

	// A client can mount every path that a volume can have.
	limit("records=3")
	long := strings.Repeat("n", 203)
	for range 4 {
		volume = h.volume(long, volume, "", 200)
	}
	h.volume(long, volume, "", 400)
	c.mount(export + strings.Repeat("/"+long, 4))
}

func TestOpenZFSSnapshotsKeepFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	h := startPorts(t, path)
	arn, system, root, export := h.zfs(noSquash)
	volume := h.volume("v", root, `,`+noSquash, 200)
	c := h.nfs(arn)
	c.uid = 0
	top := c.mount(export + "/v")
	file := c.create(top, "a", 0o644)
	c.write(file, "one", fileSync)
	snapshot := func(name string) map[string]any {
		return h.fsx("CreateSnapshot", `{"VolumeId":"`+volume+`","Name":"`+name+`"}`, 200)["Snapshot"].(map[string]any)
	}
	first := snapshot("first")
	c.write(file, "two", fileSync)
	second := snapshot("second")
	c.want(0, 12, top, "a")
	later := c.create(top, "later", 0o644)

	// Snapshots are read below .zfs, which no listing shows.
	control := c.lookup(top, ".zfs")
	kept := c.lookup(c.lookup(control, "snapshot"), "first")
	old := c.lookup(kept, "a")
	if c.read(old) != "one" || c.names(top, 4096) != ". .. later" || c.names(control, 4096) != ". .. snapshot" || c.names(c.lookup(control, "snapshot"), 4096) != ". .. first second" ||
		c.lookup(c.lookup(kept, ".."), "..") != control || c.mount(export+"/v/.zfs/snapshot/first") != kept {
		t.Fatal("the files of a snapshot")
	}
	c.want(30, 7, old, uint64(0), 1, fileSync, "x")
	c.want(30, 12, kept, "a")
	c.want(30, 9, c.lookup(control, "snapshot"), "x", 0, 0, 0, 0, 0, 0)
	c.want(17, 8, top, ".zfs", 0, 0, 0, 0, 0, 0, 0)
	c.want(13, 13, top, ".zfs")
	c.want(13, 14, top, ".zfs", top, "moved")
	h.exports(volume, "*", `"rw","no_root_squash"`)
	c.want(13, 3, top, ".zfs")
	c.want(13, 6, old, uint64(0), 10)
	h.exports(volume, "*", `"rw","no_root_squash","crossmnt"`)

	// A clone begins with the files, and both go their own way.
	h.volume("clone", root, `,`+noSquash+`,"OriginSnapshot":{"SnapshotARN":"`+at(second, "ResourceARN")+`","CopyStrategy":"CLONE"}`, 200)
	copied := c.lookup(c.mount(export+"/clone"), "a")
	if c.write(copied, "TWO", fileSync); c.read(c.lookup(c.mount(export+"/v/.zfs/snapshot/second"), "a")) != "two" || c.read(copied) != "TWO" {
		t.Fatal("a clone changes its snapshot")
	}

	hiding := h.volume("a", volume, "", 200)
	h.fsx("RestoreVolumeFromSnapshot", `{"VolumeId":"`+volume+`","SnapshotId":"`+at(first, "SnapshotId")+`","Options":["DELETE_INTERMEDIATE_SNAPSHOTS","DELETE_CLONED_VOLUMES"]}`, 200)
	c.want(70, 1, later)
	if c.names(top, 4096) != ". .. a" || c.read(file) != "one" {
		t.Fatal("the volume is not as in the snapshot")
	}
	h.exports(hiding, "*", `"rw"`) // the file came back below the volume, which keeps its name
	h.fsx("UpdateVolume", `{"VolumeId":"`+hiding+`","Name":"other"}`, 200)
	h.fsx("UpdateVolume", `{"VolumeId":"`+hiding+`","Name":"a"}`, 400)
	if fresh := c.create(top, "fresh", 0o644); fresh == later {
		t.Fatal("a new file has the handle of a former one")
	}
	h.fsx("DeleteFileSystem", `{"FileSystemId":"`+system+`","OpenZFSConfiguration":{"SkipFinalBackup":true,"Options":["DELETE_CHILD_VOLUMES_AND_SNAPSHOTS"]}}`, 200)
	if left := h.left(path); left != "0 0 0 0" {
		t.Fatal(left)
	}
}
