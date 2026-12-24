package catalog

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The files of an NFS file share are the objects of its S3 bucket, which are
// read again for each operation: the simulator keeps no cache of them.
// https://docs.aws.amazon.com/filegateway/latest/files3/file-gateway-concepts.html

const (
	// Simulator limits. The local S3 store holds at most core.MaxObjects
	// objects, so no listing reads more keys.
	sgwShareNames  = 50_000 // rows of aws_storagegateway_files per share
	sgwListNames   = 1_000  // rows that one listing adds, and removes
	sgwMoveObjects = 200    // of one directory that is renamed
	sgwMoveBytes   = 16 << 20
)

// Each file and directory that a client has seen has a row, which gives it an
// ID that no other file ever gets and that a rename keeps. owner is the
// sequence number of the share; the trigger removes the rows with the share,
// whichever operation deletes it. The root has no parent.
const sgwFilesSchema = `CREATE TABLE IF NOT EXISTS aws_storagegateway_files(
 id INTEGER PRIMARY KEY AUTOINCREMENT, owner INTEGER NOT NULL,
 parent INTEGER REFERENCES aws_storagegateway_files(id) ON DELETE CASCADE, name TEXT NOT NULL,
 verifier BLOB, names INTEGER, changed INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX IF NOT EXISTS aws_storagegateway_files_name ON aws_storagegateway_files(owner, coalesce(parent, 0), name);
CREATE INDEX IF NOT EXISTS aws_storagegateway_files_parent ON aws_storagegateway_files(parent);
CREATE TRIGGER IF NOT EXISTS aws_storagegateway_files_owner AFTER DELETE ON aws_catalog_resources WHEN OLD.service='storagegateway'
BEGIN DELETE FROM aws_storagegateway_files WHERE owner=OLD.seq; END;`

var (
	ErrStorageGatewayRole   = errors.New("the role of the file share cannot be assumed by Storage Gateway")
	ErrStorageGatewayBucket = errors.New("the bucket of the file share does not exist")
	ErrStorageGatewayObject = errors.New("the object has no room for the attributes of a file")
)

// StorageGatewayObject is an object without its data. Metadata is the
// user-defined metadata.
type StorageGatewayObject struct {
	Size     int64
	ETag     string
	Modified time.Time
	Metadata map[string]string
}

// StorageGatewayWrite is a new object. When From names an object of the
// bucket, the new one keeps its content type and its metadata, except for the
// names in Metadata.
type StorageGatewayWrite struct {
	Bucket, Key, From, ContentType, Class string
	Metadata                              map[string]string
	Data                                  []byte
}

// StorageGatewayFiles is the trusted local IAM and S3 bridge of the file
// shares. Every function runs in the transaction of one NFS operation.
type StorageGatewayFiles struct {
	// Open returns what an existing role that trusts
	// storagegateway.amazonaws.com allows, or one of the errors above.
	Open func(ctx context.Context, tx *sql.Tx, roleARN, bucket string) (func(action, resource string) bool, error)
	// Keys returns at most limit keys that start with prefix, in order.
	Keys func(ctx context.Context, tx *sql.Tx, bucket, prefix string, limit int) ([]string, error)
	Stat func(ctx context.Context, tx *sql.Tx, bucket, key string) (StorageGatewayObject, bool, error)
	Read func(ctx context.Context, tx *sql.Tx, bucket, key string, offset, count int64) ([]byte, error)
	// Write and Delete return an *ObjectRefusal when a limit of the store
	// refuses the change, and Write ErrStorageGatewayObject when the metadata
	// is too long.
	Write  func(ctx context.Context, tx *sql.Tx, w StorageGatewayWrite) error
	Delete func(ctx context.Context, tx *sql.Tx, bucket, key string) error
	// Free returns how many bytes and objects the store still takes.
	Free func(ctx context.Context, tx *sql.Tx) (bytes, objects int, err error)
}

// sgwShareSecret is the part of the Path that only those know who may describe
// the share, or empty for a share of an earlier release, which has none.
func sgwShareSecret(share row) string {
	secret, _ := strings.CutPrefix(dataText(share.Document["Path"]), "/"+dataText(share.Document["FileShareName"])+"-")
	if raw, err := hex.DecodeString(secret); err != nil || len(raw) != 16 {
		return ""
	}
	return secret
}

func storageGatewayPorts(e *Engine, _ *binding) ([]portTarget, error) {
	if e.cfg.StorageGatewayFiles == nil {
		return nil, nil
	}
	gateways, err := listKind(e.store.db, sgwModel, "gateway")
	if err != nil {
		return nil, err
	}
	running := map[string]bool{}
	for _, gw := range gateways {
		running[gw.ARN] = gw.Document["GatewayState"] == "RUNNING"
	}
	shares, err := listKind(e.store.db, sgwModel, "fileShare")
	if err != nil {
		return nil, err
	}
	var targets []portTarget
	for _, share := range shares {
		if running[share.Parent] && share.Document["FileShareStatus"] == "AVAILABLE" && sgwShareSecret(share) != "" {
			targets = append(targets, portTarget{id: share.ARN + "#" + strconv.FormatInt(share.Seq, 10), protocol: "nfs", region: share.Region, resource: share.ARN,
				action: "storagegateway:DescribeNFSFileShares", serve: func(c *portClient) { serveNFS(c, sgwExport(share)) }})
		}
	}
	return targets, nil
}

// sgwAdmits reports whether a share serves this computer. Without a list, any
// client can mount it.
// https://docs.aws.amazon.com/filegateway/latest/files3/edit-nfs-client.html
func sgwAdmits(share row) bool {
	clients, limited := share.Document["ClientList"]
	self := net.ParseIP(portAddress)
	return !limited || slices.ContainsFunc(anyList(clients), func(client any) bool {
		_, block, err := net.ParseCIDR(dataText(client))
		return err == nil && block.Contains(self) || self.Equal(net.ParseIP(dataText(client)))
	})
}

func sgwExport(share row) nfsExport {
	return nfsExport{path: dataText(share.Document["Path"]), secret: sgwShareSecret(share), run: func(s *nfsSession, user nfsUser, operation func(*nfsTx) error) error {
		return sgwRun(s, share, user, operation)
	}}
}

// sgwObject is what the store of file shares knows more of an nfsFile.
type sgwObject struct {
	path      string // below the root of the share, which is ""
	stored    bool   // an object of its own exists
	overtaken bool   // S3 replaced the object that the pending data changes
	etag      string
	names     map[string]bool // in a directory, true for directories
	keys      int             // of the objects below a directory
}

// sgwTx is the nfsStore of a file share. No other type reaches the objects of
// a share, and allow stands before each access to one.
type sgwTx struct {
	*nfsTx
	*StorageGatewayFiles
	share          row
	user           nfsUser
	bucket, prefix string
	allows         func(action, resource string) bool

	settled []int64    // files whose pending data ends with this operation
	written nfsPending // what becomes the pending data of the file wrote
	wrote   int64
	copied  map[string]string // the ETags of objects that a rename copied, and of the copies
	rows    int               // of aws_storagegateway_files, once counted
	moved   int64
}

// sgwRun executes one operation after it read the share, its gateway and its
// role again. Pending data only changes with the transaction: a file whose data
// could not be stored loses it, and the verifier tells the clients. The caller
// holds s.open.mu.
func sgwRun(s *nfsSession, served row, user nfsUser, operation func(*nfsTx) error) error {
	t := &sgwTx{nfsTx: &nfsTx{nfsSession: s, now: time.Now(), most: core.MaxObjectBytes}, StorageGatewayFiles: s.client.e.cfg.StorageGatewayFiles, rows: -1, copied: map[string]string{}}
	t.nfsStore = t
	err := s.client.owned(served, func(tx *sql.Tx, share row) error {
		gw, err := findARN(tx, sgwModel, share.Parent)
		if err != nil {
			return err
		}
		if gw.Document["GatewayState"] != "RUNNING" || !sgwAdmits(share) {
			return nfsAccess
		}
		t.tx, t.share, t.user = tx, share, sgwSquash(user, dataText(share.Document["Squash"]))
		match := sgwBucketARN.FindStringSubmatch(dataText(share.Document["LocationARN"]))
		if match == nil {
			return ErrStorageGatewayBucket
		}
		t.bucket, t.prefix = match[1], strings.TrimPrefix(match[2], "/")
		if t.allows, err = t.Open(s.ctx, tx, dataText(share.Document["Role"]), t.bucket); err != nil {
			return err
		}
		return operation(t.nfsTx)
	})
	for _, id := range t.settled {
		if err != nil {
			s.open.lose(id)
		} else {
			s.open.forget(id)
		}
	}
	if err == nil && t.wrote != 0 {
		// Counted before the data that it replaces is released: nobody else gets
		// this memory in between.
		s.counting.Lock()
		s.pending += t.written.cost()
		s.more = 0 // it was this data
		s.counting.Unlock()
		s.open.forget(t.wrote)
		s.open.pending[t.wrote] = t.written
	}
	for id, p := range s.open.pending {
		if copied := t.copied[p.base]; err == nil && copied != "" {
			p.copied = copied
			s.open.pending[id] = p
		}
	}
	return err
}

// sgwSquash maps users to nfsnobody. RootSquash is the documented default.
// https://docs.aws.amazon.com/filegateway/latest/files3/CreatingAnNFSFileShare.html
func sgwSquash(u nfsUser, setting string) nfsUser {
	if setting == "AllSquash" || setting != "NoSquash" && u.uid == 0 {
		return nfsUser{uid: nfsNobody, gid: nfsNobody}
	}
	return u
}

func (t *sgwTx) caller(*nfsFile) nfsUser { return t.user }

func (t *sgwTx) root(path string) (*nfsFile, error) {
	if path != "" {
		return nil, nfsAccess
	}
	id, err := t.id(0, "")
	return &nfsFile{id: id}, err
}

func (t *sgwTx) change(f *nfsFile, remove bool) error {
	return t.allow(map[bool]string{true: "s3:DeleteObject", false: "s3:PutObject"}[remove], t.key(f.path, f.dir))
}

func (t *sgwTx) space() (bytes, freeBytes, files, freeFiles int64, err error) {
	free, objects, err := t.Free(t.ctx, t.tx)
	return core.MaxStoredBytes, int64(free), core.MaxObjects, int64(objects), err
}

// allow decides on one access to an object with the settings and the role of
// the share.
func (t *sgwTx) allow(action, key string) error {
	if err := t.inTime(); err != nil {
		return err
	}
	if t.share.Document["ReadOnly"] == true && action != "s3:GetObject" {
		return nfsReadOnly
	}
	if !t.allows(action, "arn:aws:s3:::"+t.bucket+"/"+key) {
		return nfsAccess
	}
	return nil
}

func (t *sgwTx) key(path string, dir bool) string {
	if dir && path != "" {
		path += "/"
	}
	return t.prefix + path
}

// sgwFileName refuses a name that no file can have, and those that no object
// can have in a listing.
func sgwFileName(name string) error {
	if len(name) > nfsNameBytes {
		return nfsNameTooLong
	}
	bad := func(c rune) bool { return c < ' ' || c == '/' || c == 0xfffe || c == 0xffff }
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) || strings.ContainsFunc(name, bad) {
		return nfsInvalid
	}
	return nil
}

// find reads what is at a path, or nil. A folder hides an object of the same
// name, as in a gateway:
// https://docs.aws.amazon.com/filegateway/latest/files3/GettingStartedAccessFileShare.html
func (t *sgwTx) find(path string) (*nfsFile, error) {
	if err := t.inTime(); err != nil {
		return nil, err
	}
	if !t.allows("s3:ListBucket", "arn:aws:s3:::"+t.bucket) {
		return nil, nfsAccess
	}
	below := t.key(path, true)
	keys, err := t.Keys(t.ctx, t.tx, t.bucket, below, core.MaxObjects)
	if err != nil {
		return nil, err
	}
	f := &nfsFile{dir: path == "" || len(keys) > 0, sgwObject: sgwObject{path: path, keys: len(keys), names: map[string]bool{}}}
	for _, key := range keys {
		if key == below {
			f.keys--
			f.stored = path != "" // the root has the defaults of the share
			continue
		}
		if name, _, dir := strings.Cut(key[len(below):], "/"); sgwFileName(name) == nil {
			f.names[name] = f.names[name] || dir
		}
	}
	return t.stat(f)
}

// stat completes a file or directory with its object, or returns nil when it
// needs one and has none.
func (t *sgwTx) stat(f *nfsFile) (*nfsFile, error) {
	t.defaults(f)
	if f.dir && !f.stored {
		return f, nil
	}
	if err := t.inTime(); err != nil {
		return nil, err
	}
	key := t.key(f.path, f.dir)
	object, found, err := t.Stat(t.ctx, t.tx, t.bucket, key)
	if err != nil || !found {
		return nil, err
	}
	if !t.allows("s3:GetObject", "arn:aws:s3:::"+t.bucket+"/"+key) {
		return nil, nfsAccess // its metadata
	}
	f.stored, f.size, f.etag, f.ctime = true, object.Size, object.ETag, object.Modified
	sgwNumber(object.Metadata["file-permissions"], 8, &f.mode)
	f.mode &= 0o7777 // without the type
	sgwNumber(object.Metadata["file-owner"], 10, &f.uid)
	sgwNumber(object.Metadata["file-group"], 10, &f.gid)
	f.mtime = sgwFileTime(object.Metadata["file-mtime"], object.Modified)
	f.atime = sgwFileTime(object.Metadata["file-atime"], f.mtime)
	return f, nil
}

// defaults gives f the attributes that the share has for objects without any.
func (t *sgwTx) defaults(f *nfsFile) {
	defaults, _ := t.share.Document["NFSFileShareDefaults"].(map[string]any)
	sgwNumber(dataText(defaults[map[bool]string{true: "DirectoryMode", false: "FileMode"}[f.dir]]), 8, &f.mode)
	f.uid, f.gid = uint32(sgwInt(defaults["OwnerId"])), uint32(sgwInt(defaults["GroupId"]))
}

// sgwNumber leaves into as it is when text is no number.
func sgwNumber(text string, base int, into *uint32) {
	if n, err := strconv.ParseUint(text, base, 32); err == nil {
		*into = uint32(n)
	}
}

// sgwFileTime reads a time in the metadata of an object: nanoseconds with the
// unit, or milliseconds. A gateway shares this format with DataSync and FSx:
// https://docs.aws.amazon.com/datasync/latest/userguide/metadata-copied.html
// https://docs.aws.amazon.com/fsx/latest/LustreGuide/posix-metadata-support.html
func sgwFileTime(text string, otherwise time.Time) time.Time {
	digits, nanoseconds := strings.CutSuffix(text, "ns")
	n, err := strconv.ParseInt(digits, 10, 64)
	switch {
	case err != nil:
		return otherwise
	case nanoseconds:
		return time.Unix(0, n)
	}
	return time.UnixMilli(n)
}

// metadata is how the attributes of a file are kept with its object.
func (f *nfsFile) metadata() map[string]string {
	kind := map[bool]string{true: "004", false: "010"}[f.dir]
	stamp := func(at time.Time) string { return strconv.FormatInt(at.UnixNano(), 10) + "ns" }
	return map[string]string{"file-permissions": fmt.Sprintf("%s%04o", kind, f.mode), "file-owner": strconv.FormatUint(uint64(f.uid), 10),
		"file-group": strconv.FormatUint(uint64(f.gid), 10), "file-mtime": stamp(f.mtime), "file-atime": stamp(f.atime)}
}

// identify completes f with what S3 does not keep: pending data, and when the
// names in a directory changed. S3 tells no time for that, so it is the time at
// which the simulator noticed, also of a change that was made in S3 directly.
func (t *sgwTx) identify(f *nfsFile, id, parent int64) error {
	f.id, f.parent, f.fs = id, parent, t.share.Seq
	p, held := t.open.pending[id]
	f.overtaken = held && (f.dir || f.etag != p.base && f.etag != p.copied)
	if !f.dir {
		if held && !f.overtaken {
			f.size, f.mtime, f.ctime = int64(len(p.data)), p.at, p.at
		}
		return nil
	}
	hash := fnv.New64a()
	for _, name := range slices.Sorted(maps.Keys(f.names)) {
		fmt.Fprintf(hash, "%s/%t/", name, f.names[name])
		if f.names[name] {
			f.folders++
		}
	}
	var known sql.NullInt64
	var changed int64
	if err := t.tx.QueryRow("SELECT names,changed FROM aws_storagegateway_files WHERE id=?", id).Scan(&known, &changed); err != nil {
		return err
	}
	if digest := int64(hash.Sum64()); !known.Valid || known.Int64 != digest {
		if known.Valid || !f.stored {
			changed = t.now.UnixNano()
		}
		if err := exactlyOne(t.tx.Exec("UPDATE aws_storagegateway_files SET names=?, changed=? WHERE id=?", digest, changed, id)); err != nil {
			return err
		}
	}
	if at := time.Unix(0, changed); at.After(f.ctime) {
		f.atime, f.mtime, f.ctime = at, at, at
	}
	return nil
}

// id returns the ID of a name in a directory and gives it one when it has none.
func (t *sgwTx) id(parent int64, name string) (int64, error) {
	var id int64
	err := t.tx.QueryRow("SELECT id FROM aws_storagegateway_files WHERE owner=? AND coalesce(parent,0)=? AND name=?", t.share.Seq, parent, name).Scan(&id)
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if t.rows < 0 {
		if err := t.tx.QueryRow("SELECT count(*) FROM aws_storagegateway_files WHERE owner=?", t.share.Seq).Scan(&t.rows); err != nil {
			return 0, err
		}
	}
	if t.rows++; t.rows > sgwShareNames {
		return 0, nfsNoSpace
	}
	err = t.tx.QueryRow("INSERT INTO aws_storagegateway_files(owner,parent,name) VALUES(?,nullif(?,0),?) RETURNING id", t.share.Seq, parent, name).Scan(&id)
	return id, err
}

// file reads the file with an ID.
func (t *sgwTx) file(id int64) (*nfsFile, error) {
	var names []string
	var parent int64
	for at := id; ; {
		var above sql.NullInt64
		var name string
		if err := t.inTime(); err != nil {
			return nil, err
		}
		err := t.tx.QueryRow("SELECT parent,name FROM aws_storagegateway_files WHERE id=? AND owner=?", at, t.share.Seq).Scan(&above, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nfsStale
		}
		if err != nil {
			return nil, err
		}
		if at == id {
			parent = above.Int64
		}
		if !above.Valid {
			break
		}
		names, at = append(names, name), above.Int64
	}
	slices.Reverse(names)
	f, err := t.find(strings.Join(names, "/"))
	if err != nil {
		return nil, err
	}
	if f == nil {
		return nil, nfsStale
	}
	return f, t.identify(f, id, parent)
}

// child reads the file with a name in a directory, or nil.
func (t *sgwTx) child(dir *nfsFile, name string) (*nfsFile, error) {
	if err := sgwFileName(name); err != nil {
		return nil, err
	}
	folder, exists := dir.names[name]
	if !exists {
		return nil, nil
	}
	read := t.stat
	if folder {
		read = func(f *nfsFile) (*nfsFile, error) { return t.find(f.path) }
	}
	f, err := read(&nfsFile{sgwObject: sgwObject{path: path.Join(dir.path, name)}})
	if err != nil || f == nil {
		return nil, err
	}
	id, err := t.id(dir.id, name)
	if err != nil {
		return nil, err
	}
	return f, t.identify(f, id, dir.id)
}

// entries returns the names in a directory in the order of their IDs. That
// order never changes, so a client that reads a directory in steps, and
// removes files meanwhile, sees every file that exists throughout. A name
// without an ID gets the highest one, so the client reaches it later: complete
// is false while there are more of them than one transaction handles.
func (t *sgwTx) entries(dir *nfsFile) (entries []nfsEntry, complete bool, err error) {
	rows, err := t.tx.Query("SELECT id,name FROM aws_storagegateway_files WHERE owner=? AND coalesce(parent,0)=?", t.share.Seq, dir.id)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	missing := maps.Clone(dir.names)
	var gone []nfsEntry
	for rows.Next() {
		var entry nfsEntry
		if err := errors.Join(t.inTime(), rows.Scan(&entry.id, &entry.name)); err != nil {
			return nil, false, err
		}
		if _, exists := missing[entry.name]; !exists {
			gone = append(gone, entry)
			continue
		}
		delete(missing, entry.name)
		entries = append(entries, entry)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, false, err
	}
	for _, entry := range gone[:min(len(gone), sgwListNames)] {
		if err := t.inTime(); err != nil {
			return nil, false, err
		}
		if _, err := t.tx.Exec("DELETE FROM aws_storagegateway_files WHERE id=?", entry.id); err != nil {
			return nil, false, err
		}
	}
	names := slices.Sorted(maps.Keys(missing))
	for _, name := range names[:min(len(names), sgwListNames)] {
		id, err := t.id(dir.id, name)
		if err := errors.Join(err, t.inTime()); err != nil {
			return nil, false, err
		}
		entries = append(entries, nfsEntry{id, name})
	}
	slices.SortFunc(entries, func(a, b nfsEntry) int { return int(a.id - b.id) })
	return entries, len(names) <= sgwListNames, nil
}

// content returns all data of a file.
func (t *sgwTx) content(f *nfsFile) ([]byte, error) { return t.read(f, 0, core.MaxObjectBytes) }

// read returns data that is pending, or else stored. A folder object can have
// data as well.
func (t *sgwTx) read(f *nfsFile, offset, count int64) ([]byte, error) {
	offset = min(offset, f.size)
	count = min(count, f.size-offset)
	if p, held := t.open.pending[f.id]; held && !f.overtaken {
		return p.data[offset : offset+count], nil
	}
	if count == 0 {
		return nil, nil
	}
	key := t.key(f.path, f.dir)
	if err := t.allow("s3:GetObject", key); err != nil {
		return nil, err
	}
	return t.Read(t.ctx, t.tx, t.bucket, key, offset, count)
}

// replace makes way for a change of a file. Pending data of an object that S3
// replaced fails the change of the client that wrote it. Another client's
// change ends that data, and the verifier tells the one that wrote it.
func (t *sgwTx) replace(f *nfsFile) error {
	if f.overtaken {
		if t.open.pending[f.id].by == t.nfsSession {
			return nfsIO
		}
		t.open.lose(f.id)
		f.overtaken = false
	}
	return nil
}

// put stores a file with its attributes as one object, or the folder object of
// a directory. A new object replaces the former one, as in a gateway.
func (t *sgwTx) put(f *nfsFile, data []byte) error {
	key := t.key(f.path, f.dir)
	if len(key) > nfsPathBytes {
		return nfsNameTooLong
	}
	t.settled = append(t.settled, f.id)
	if err := t.allow("s3:PutObject", key); err != nil {
		return err
	}
	if err := t.replace(f); err != nil {
		return err
	}
	w := StorageGatewayWrite{Bucket: t.bucket, Key: key, Class: t.class(), ContentType: t.contentType(f), Metadata: f.metadata(), Data: data}
	if f.stored {
		w.From = key
	}
	if err := t.Write(t.ctx, t.tx, w); err != nil {
		return err
	}
	object, _, err := t.Stat(t.ctx, t.tx, t.bucket, key)
	f.stored, f.size, f.etag, f.ctime = true, object.Size, object.ETag, object.Modified
	return err
}

// class is the storage class of new objects. The local S3 store has no
// infrequent access classes and keeps these objects as STANDARD.
func (t *sgwTx) class() string {
	if t.share.Document["DefaultStorageClass"] == "S3_INTELLIGENT_TIERING" {
		return "INTELLIGENT_TIERING"
	}
	return "STANDARD"
}

// sgwMediaTypes are the file extensions of which the simulator knows the type.
var sgwMediaTypes = map[string]string{
	".css": "text/css", ".csv": "text/csv", ".gif": "image/gif", ".gz": "application/gzip", ".htm": "text/html", ".html": "text/html",
	".jpeg": "image/jpeg", ".jpg": "image/jpeg", ".js": "text/javascript", ".json": "application/json", ".md": "text/markdown", ".mp3": "audio/mpeg",
	".mp4": "video/mp4", ".pdf": "application/pdf", ".png": "image/png", ".svg": "image/svg+xml", ".tar": "application/x-tar", ".txt": "text/plain",
	".wav": "audio/wav", ".webp": "image/webp", ".xml": "application/xml", ".zip": "application/zip",
}

func (t *sgwTx) contentType(f *nfsFile) string {
	if f.dir {
		return "application/x-directory"
	}
	if known := sgwMediaTypes[strings.ToLower(path.Ext(f.path))]; known != "" && t.share.Document["GuessMIMETypeEnabled"] == true {
		return known
	}
	return "application/octet-stream"
}

// write changes a part of a file. Data that need not be stable is kept in
// memory until the client commits it.
func (t *sgwTx) write(f *nfsFile, offset int64, data []byte, stable bool) (bool, error) {
	if err := t.change(f, false); err != nil || len(data) == 0 {
		return stable, err
	}
	if err := t.replace(f); err != nil {
		return false, err // and so does the COMMIT, which ends the data
	}
	content, err := t.content(f)
	if err != nil {
		return false, err
	}
	content = sgwResize(content, max(f.size, offset+int64(len(data))))
	more := nfsPending{data: content, base: f.etag, at: t.now, by: t.nfsSession}
	if !stable {
		kept := more.cost()
		if former := t.open.pending[f.id]; former.by == t.nfsSession {
			kept -= former.cost()
		}
		if !t.keep(kept) {
			return false, nfsNoSpace
		}
	}
	copy(content[offset:], data)
	f.size, f.mtime, f.ctime = int64(len(content)), t.now, t.now
	if stable {
		return true, t.put(f, content)
	}
	t.wrote, t.written = f.id, more
	return false, nil
}

// commit stores the pending data of a file and returns the file.
func (t *sgwTx) commit(id int64) (*nfsFile, error) {
	p, held := t.open.pending[id]
	if held {
		t.settled = append(t.settled, id)
	}
	f, err := t.file(id)
	if err != nil || !held {
		return f, err
	}
	if f.overtaken {
		return nil, nfsIO
	}
	return f, t.put(f, p.data)
}

func (t *sgwTx) save(f *nfsFile, size *uint64) error {
	if f.path == "" {
		return nfsNotPermitted // the root has the defaults of the share
	}
	data, err := t.content(f)
	if err != nil {
		return err
	}
	if size != nil {
		data = sgwResize(data, int64(*size))
	}
	return t.put(f, data)
}

// blank refuses links, which a gateway has not:
// https://aws.amazon.com/storagegateway/faqs/
func (t *sgwTx) blank(dir *nfsFile, name string, kind uint32) (*nfsFile, error) {
	if kind == nfsLink {
		return nil, nfsNotSupported
	}
	f := &nfsFile{dir: kind == nfsFolder, sgwObject: sgwObject{path: path.Join(dir.path, name)}}
	t.defaults(f)
	return f, nil
}

func (t *sgwTx) make(dir *nfsFile, name string, f *nfsFile, size uint64, verifier []byte) (*nfsFile, error) {
	if err := errors.Join(t.put(f, make([]byte, size)), t.vacate(dir.id, name)); err != nil {
		return nil, err
	}
	id, err := t.id(dir.id, name)
	if err != nil {
		return nil, err
	}
	if err := exactlyOne(t.tx.Exec("UPDATE aws_storagegateway_files SET verifier=? WHERE id=?", verifier, id)); err != nil {
		return nil, err
	}
	return t.file(id)
}

func (t *sgwTx) verifier(f *nfsFile) (made []byte, err error) {
	err = t.tx.QueryRow("SELECT verifier FROM aws_storagegateway_files WHERE id=?", f.id).Scan(&made)
	return made, err
}

func sgwResize(data []byte, size int64) []byte {
	if grow := size - int64(len(data)); grow > 0 {
		return append(data, make([]byte, grow)...)
	}
	return data[:size]
}

func (t *sgwTx) remove(dir *nfsFile, _ string, f *nfsFile) error {
	if err := t.unlink(f); err != nil {
		return err
	}
	return t.retain(dir)
}

// unlink deletes a file or an empty directory.
func (t *sgwTx) unlink(f *nfsFile) error {
	if f.keys > 0 {
		return nfsNotEmpty
	}
	key := t.key(f.path, f.dir)
	if err := t.allow("s3:DeleteObject", key); err != nil {
		return err
	}
	if err := t.Delete(t.ctx, t.tx, t.bucket, key); err != nil {
		return err
	}
	t.settled = append(t.settled, f.id)
	return exactlyOne(t.tx.Exec("DELETE FROM aws_storagegateway_files WHERE id=?", f.id))
}

// vacate ends the row of a name that a new file takes. One can be left of a
// file that was deleted in S3 directly, with uncommitted data of its own.
func (t *sgwTx) vacate(dir int64, name string) error {
	_, err := t.tx.Exec("DELETE FROM aws_storagegateway_files WHERE owner=? AND coalesce(parent,0)=? AND name=?", t.share.Seq, dir, name)
	return err
}

// retain gives a directory that lost its last object a folder object. Without
// one it would be gone, as S3 has no directories.
func (t *sgwTx) retain(dir *nfsFile) error {
	if dir.path == "" || dir.stored {
		return nil
	}
	keys, err := t.Keys(t.ctx, t.tx, t.bucket, t.key(dir.path, true), 1)
	if err := errors.Join(err, t.inTime()); err != nil || len(keys) > 0 {
		return err
	}
	return t.put(dir, nil)
}

func (t *sgwTx) inside(dir, f *nfsFile) (bool, error) {
	return strings.HasPrefix(dir.path+"/", f.path+"/"), nil
}

// rename moves a file or a directory with everything in it: S3 cannot rename,
// so each object is written again under its new key and then deleted. A client
// copies a directory by itself when it is told that this is another device.
func (t *sgwTx) rename(from *nfsFile, _ string, f, to *nfsFile, newName string, old *nfsFile) error {
	var err error
	if old != nil {
		if err := t.unlink(old); err != nil {
			return err
		}
	}
	source, target := t.key(f.path, f.dir), t.key(path.Join(to.path, newName), f.dir)
	keys := []string{source}
	if f.dir {
		if keys, err = t.Keys(t.ctx, t.tx, t.bucket, source, sgwMoveObjects+1); err != nil {
			return err
		}
	}
	if len(keys) > sgwMoveObjects {
		return nfsOtherDevice
	}
	for _, key := range keys {
		err := t.copy(key, target+key[len(source):])
		if errors.Is(err, nfsTryLater) {
			return nfsOtherDevice // a second try would take as long
		}
		if err != nil {
			return err
		}
	}
	if err := t.vacate(to.id, newName); err != nil {
		return err
	}
	if err := exactlyOne(t.tx.Exec("UPDATE aws_storagegateway_files SET parent=?, name=? WHERE id=?", to.id, newName, f.id)); err != nil {
		return err
	}
	return t.retain(from)
}

// copy moves one object.
func (t *sgwTx) copy(from, to string) error {
	if len(to) > nfsPathBytes {
		return nfsNameTooLong
	}
	if err := errors.Join(t.allow("s3:GetObject", from), t.allow("s3:PutObject", to), t.allow("s3:DeleteObject", from)); err != nil {
		return err
	}
	object, found, err := t.Stat(t.ctx, t.tx, t.bucket, from)
	if err != nil {
		return err
	}
	if !found {
		return nfsStale
	}
	if t.moved += object.Size; t.moved > sgwMoveBytes {
		return nfsOtherDevice
	}
	data, err := t.Read(t.ctx, t.tx, t.bucket, from, 0, object.Size)
	if err != nil {
		return err
	}
	w := StorageGatewayWrite{Bucket: t.bucket, Key: to, From: from, Class: t.class(), Data: data}
	if object.Metadata["file-mtime"] == "" {
		w.Metadata = map[string]string{"file-mtime": strconv.FormatInt(object.Modified.UnixNano(), 10) + "ns"}
	}
	if err := t.Write(t.ctx, t.tx, w); err != nil {
		return err
	}
	if copied, _, err := t.Stat(t.ctx, t.tx, t.bucket, to); err != nil {
		return err
	} else if copied.ETag != object.ETag {
		t.copied[object.ETag] = copied.ETag
	}
	return t.Delete(t.ctx, t.tx, t.bucket, from)
}
