package catalog

import (
	"context"
	"crypto/rand"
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
	"sync"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The files of an NFS file share are the objects of its S3 bucket, which are
// read again for each operation: the simulator keeps no cache of them.
// https://docs.aws.amazon.com/filegateway/latest/files3/file-gateway-concepts.html

const (
	// Documented: https://docs.aws.amazon.com/filegateway/latest/files3/fgw-quotas.html
	sgwNameBytes = 255
	sgwPathBytes = 1024
	sgwNobody    = 65534 // the user and group that squashed users become

	// Simulator limits. The local S3 store holds at most core.MaxObjects
	// objects, so no listing reads more keys.
	sgwShareNames  = 50_000  // rows of aws_storagegateway_files per share
	sgwListNames   = 1_000   // rows that one listing adds, and removes
	sgwPendingCost = 1 << 10 // counted for each file with uncommitted data
	sgwMoveObjects = 200     // of one directory that is renamed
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

// StorageGatewayObjects is the trusted local IAM and S3 bridge of the file
// shares. Every function runs in the transaction of one NFS operation.
type StorageGatewayObjects struct {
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

// StorageGatewayFiles serves the file shares of one engine. It holds what
// their clients wrote and did not commit yet.
type StorageGatewayFiles struct {
	StorageGatewayObjects
	mu      sync.Mutex
	shares  map[int64]*sgwOpenShare // by sequence number, while clients are connected
	replies nfsReplies
}

func NewStorageGatewayFiles(objects StorageGatewayObjects) *StorageGatewayFiles {
	return &StorageGatewayFiles{StorageGatewayObjects: objects, shares: map[int64]*sgwOpenShare{}}
}

type sgwOpenShare struct {
	clients int        // guarded by StorageGatewayFiles.mu
	mu      sync.Mutex // held during each call
	pending map[int64]sgwPending
	// verifier changes when pending data is lost, which tells the clients to
	// write it again.
	verifier [8]byte
}

// sgwPending is a file with uncommitted data. It counts for the connection
// that wrote to it last, and is lost when that connection ends: a client that
// did not commit may have been stopped in the middle of the file, which must
// not become an object. base is the ETag of the object that the data changes:
// it is never stored over another one. A rename stores the same object again,
// which has the ETag copied when the first one was uploaded in parts.
type sgwPending struct {
	data   []byte
	base   string
	copied string
	at     time.Time
	by     *sgwSession
}

func (p sgwPending) cost() int64 { return int64(cap(p.data)) + sgwPendingCost }

// sgwSession is one connection to a file share.
type sgwSession struct {
	client *portClient
	ctx    context.Context
	share  row
	secret string
	open   *sgwOpenShare

	counting sync.Mutex
	pending  int64 // bytes of its pending files
	more     int64 // of the call that it makes
}

// keep declares that the simulator keeps the pending files of the session and
// some more bytes for it. It is false when all clients keep too much.
func (s *sgwSession) keep(more int64) bool {
	s.counting.Lock()
	defer s.counting.Unlock()
	kept := s.client.holds(int(s.pending + more))
	if kept {
		s.more = more
	}
	return kept
}

// release ends the count of a pending file. Another connection can cause it,
// while this one is idle or sends its next call.
func (s *sgwSession) release(bytes int64) {
	s.counting.Lock()
	defer s.counting.Unlock()
	s.pending -= bytes
	s.client.holds(int(s.pending + s.more))
}

func sgwJoin(c *portClient, share row) *sgwSession {
	files := c.e.cfg.StorageGatewayFiles
	files.mu.Lock()
	defer files.mu.Unlock()
	open := files.shares[share.Seq]
	if open == nil {
		open = &sgwOpenShare{pending: map[int64]sgwPending{}}
		_, _ = rand.Read(open.verifier[:]) // never fails
		files.shares[share.Seq] = open
	}
	open.clients++
	return &sgwSession{client: c, ctx: c.ctx, share: share, secret: sgwShareSecret(share), open: open}
}

func (s *sgwSession) leave() {
	files := s.client.e.cfg.StorageGatewayFiles
	files.mu.Lock()
	defer files.mu.Unlock()
	if s.open.clients--; s.open.clients == 0 {
		delete(files.shares, s.share.Seq)
		return
	}
	s.open.mu.Lock()
	defer s.open.mu.Unlock()
	for id, p := range s.open.pending {
		if p.by == s {
			s.open.lose(id)
		}
	}
}

// forget ends the uncommitted data of a file and reports whether it had any.
func (o *sgwOpenShare) forget(id int64) bool {
	p, held := o.pending[id]
	if held {
		p.by.release(p.cost())
		delete(o.pending, id)
	}
	return held
}

func (o *sgwOpenShare) lose(id int64) {
	if o.forget(id) {
		_, _ = rand.Read(o.verifier[:])
	}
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
				action: "storagegateway:DescribeNFSFileShares", serve: func(c *portClient) { serveNFS(c, share) }})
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

// sgwTx is one NFS operation in a transaction. No other type reaches the
// objects of a share, and allow stands before each access to one.
type sgwTx struct {
	*sgwSession
	*StorageGatewayFiles
	tx             *sql.Tx
	now            time.Time
	user           nfsUser
	bucket, prefix string
	allows         func(action, resource string) bool

	settled []int64    // files whose pending data ends with this operation
	written sgwPending // what becomes the pending data of the file wrote
	wrote   int64
	copied  map[string]string // the ETags of objects that a rename copied, and of the copies
	rows    int               // of aws_storagegateway_files, once counted
	moved   int64
}

// run executes one operation after it read the share, its gateway and its role
// again. Pending data only changes with the transaction: a file whose data
// could not be stored loses it, and the verifier tells the clients. The caller
// holds s.open.mu.
func (s *sgwSession) run(user nfsUser, operation func(*sgwTx) error) error {
	t := &sgwTx{sgwSession: s, StorageGatewayFiles: s.client.e.cfg.StorageGatewayFiles, now: time.Now(), rows: -1, copied: map[string]string{}}
	err := s.client.owned(s.share, func(tx *sql.Tx, share row) error {
		gw, err := findARN(tx, sgwModel, share.Parent)
		if err != nil {
			return err
		}
		if gw.Document["GatewayState"] != "RUNNING" || !sgwAdmits(share) {
			return nfsAccess
		}
		t.tx, t.share, t.user = tx, share, user.squash(dataText(share.Document["Squash"]))
		match := sgwBucketARN.FindStringSubmatch(dataText(share.Document["LocationARN"]))
		if match == nil {
			return ErrStorageGatewayBucket
		}
		t.bucket, t.prefix = match[1], strings.TrimPrefix(match[2], "/")
		if t.allows, err = t.Open(s.ctx, tx, dataText(share.Document["Role"]), t.bucket); err != nil {
			return err
		}
		return operation(t)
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

// inTime returns an error once the operation has to end, which undoes it: all
// of the simulator waits for the transaction. It stands before each access to
// the objects and in each loop over names.
func (t *sgwTx) inTime() error {
	if t.client.spent() {
		return nfsTryLater
	}
	return nil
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

// sgwFile is a file or directory as it is stored now.
type sgwFile struct {
	id, parent          int64
	path                string // below the root of the share, which is ""
	dir, stored         bool   // stored: an object of its own exists
	overtaken           bool   // S3 replaced the object that the pending data changes
	size                int64
	etag                string
	mode, uid, gid      uint32
	atime, mtime, ctime time.Time
	names               map[string]bool // in a directory, true for directories
	folders             int             // of the names
	keys                int             // of the objects below a directory
}

func (t *sgwTx) key(path string, dir bool) string {
	if dir && path != "" {
		path += "/"
	}
	return t.prefix + path
}

// sgwFileName refuses a name that no file can have.
func sgwFileName(name string) error {
	if len(name) > sgwNameBytes {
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
func (t *sgwTx) find(path string) (*sgwFile, error) {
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
	f := &sgwFile{path: path, dir: path == "" || len(keys) > 0, keys: len(keys), names: map[string]bool{}}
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
func (t *sgwTx) stat(f *sgwFile) (*sgwFile, error) {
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
func (t *sgwTx) defaults(f *sgwFile) {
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
func (f *sgwFile) metadata() map[string]string {
	kind := map[bool]string{true: "004", false: "010"}[f.dir]
	stamp := func(at time.Time) string { return strconv.FormatInt(at.UnixNano(), 10) + "ns" }
	return map[string]string{"file-permissions": fmt.Sprintf("%s%04o", kind, f.mode), "file-owner": strconv.FormatUint(uint64(f.uid), 10),
		"file-group": strconv.FormatUint(uint64(f.gid), 10), "file-mtime": stamp(f.mtime), "file-atime": stamp(f.atime)}
}

// identify completes f with what S3 does not keep: pending data, and when the
// names in a directory changed. S3 tells no time for that, so it is the time at
// which the simulator noticed, also of a change that was made in S3 directly.
func (t *sgwTx) identify(f *sgwFile, id, parent int64) error {
	f.id, f.parent = id, parent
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
func (t *sgwTx) file(id int64) (*sgwFile, error) {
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

func (t *sgwTx) directory(id int64) (*sgwFile, error) {
	f, err := t.file(id)
	if err == nil && !f.dir {
		err = nfsNotDirectory
	}
	return f, err
}

// child reads the file with a name in a directory, or nil.
func (t *sgwTx) child(dir *sgwFile, name string) (*sgwFile, error) {
	if err := sgwFileName(name); err != nil {
		return nil, err
	}
	folder, exists := dir.names[name]
	if !exists {
		return nil, nil
	}
	read := t.stat
	if folder {
		read = func(f *sgwFile) (*sgwFile, error) { return t.find(f.path) }
	}
	f, err := read(&sgwFile{path: path.Join(dir.path, name)})
	if err != nil || f == nil {
		return nil, err
	}
	id, err := t.id(dir.id, name)
	if err != nil {
		return nil, err
	}
	return f, t.identify(f, id, dir.id)
}

type sgwEntry struct {
	id   int64
	name string
}

// entries returns the names in a directory in the order of their IDs. That
// order never changes, so a client that reads a directory in steps, and
// removes files meanwhile, sees every file that exists throughout. A name
// without an ID gets the highest one, so the client reaches it later: complete
// is false while there are more of them than one transaction handles.
func (t *sgwTx) entries(dir *sgwFile) (entries []sgwEntry, complete bool, err error) {
	rows, err := t.tx.Query("SELECT id,name FROM aws_storagegateway_files WHERE owner=? AND coalesce(parent,0)=?", t.share.Seq, dir.id)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	missing := maps.Clone(dir.names)
	var gone []sgwEntry
	for rows.Next() {
		var entry sgwEntry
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
		entries = append(entries, sgwEntry{id, name})
	}
	slices.SortFunc(entries, func(a, b sgwEntry) int { return int(a.id - b.id) })
	return entries, len(names) <= sgwListNames, nil
}

// content returns all data of a file.
func (t *sgwTx) content(f *sgwFile) ([]byte, error) { return t.read(f, 0, core.MaxObjectBytes) }

// read returns data that is pending, or else stored. A folder object can have
// data as well.
func (t *sgwTx) read(f *sgwFile, offset, count int64) ([]byte, error) {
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
func (t *sgwTx) replace(f *sgwFile) error {
	if f.overtaken {
		if t.open.pending[f.id].by == t.sgwSession {
			return nfsIO
		}
		t.open.lose(f.id)
		f.overtaken = false
	}
	return nil
}

// put stores a file with its attributes as one object, or the folder object of
// a directory. A new object replaces the former one, as in a gateway.
func (t *sgwTx) put(f *sgwFile, data []byte) error {
	key := t.key(f.path, f.dir)
	if len(key) > sgwPathBytes {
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

func (t *sgwTx) contentType(f *sgwFile) string {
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
func (t *sgwTx) write(f *sgwFile, offset uint64, data []byte, stable bool) error {
	if f.dir {
		return nfsIsDirectory
	}
	if err := t.allow("s3:PutObject", t.key(f.path, false)); err != nil || len(data) == 0 {
		return err
	}
	if err := t.replace(f); err != nil {
		return err // and so does the COMMIT, which ends the data
	}
	end := offset + uint64(len(data))
	if offset > core.MaxObjectBytes || end > core.MaxObjectBytes {
		return nfsFileTooLarge
	}
	content, err := t.content(f)
	if err != nil {
		return err
	}
	content = sgwResize(content, max(f.size, int64(end)))
	more := sgwPending{data: content, base: f.etag, at: t.now, by: t.sgwSession}
	if !stable {
		kept := more.cost()
		if former := t.open.pending[f.id]; former.by == t.sgwSession {
			kept -= former.cost()
		}
		if !t.keep(kept) {
			return nfsNoSpace
		}
	}
	copy(content[offset:], data)
	f.size, f.mtime, f.ctime = int64(len(content)), t.now, t.now
	if stable {
		return t.put(f, content)
	}
	t.wrote, t.written = f.id, more
	return nil
}

// commit stores the pending data of a file and returns the file.
func (t *sgwTx) commit(id int64) (*sgwFile, error) {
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

func sgwResize(data []byte, size int64) []byte {
	if grow := size - int64(len(data)); grow > 0 {
		return append(data, make([]byte, grow)...)
	}
	return data[:size]
}

// may reports whether the mode of a file gives its user the read (4), write
// (2) and search (1) bits.
func (t *sgwTx) may(f *sgwFile, bits uint32) bool {
	shift := 0
	switch {
	case t.user.uid == 0:
		return bits&1 == 0 || f.dir || f.mode&0o111 != 0
	case t.user.uid == f.uid:
		shift = 6
	case t.user.member(f.gid):
		shift = 3
	}
	return f.mode>>shift&bits == bits
}

// accessible checks that the user may read (4) or write (2) data. As on other NFS servers the owner
// always can, because a client checks the mode only when it opens a file.
func (t *sgwTx) accessible(f *sgwFile, bits uint32) error {
	if t.user.uid != f.uid && !t.may(f, bits) {
		return nfsAccess
	}
	return nil
}

// renames checks that the user may add or remove a name in a directory. In one
// with the sticky bit only the owners may remove an existing file.
func (t *sgwTx) renames(dir, existing *sgwFile) error {
	if !t.may(dir, 3) || existing != nil && dir.mode&0o1000 != 0 && !slices.Contains([]uint32{0, dir.uid, existing.uid}, t.user.uid) {
		return nfsAccess
	}
	return nil
}

// remove deletes a file or an empty directory.
func (t *sgwTx) remove(f *sgwFile) error {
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
func (t *sgwTx) retain(dir *sgwFile) error {
	if dir.path == "" || dir.stored {
		return nil
	}
	keys, err := t.Keys(t.ctx, t.tx, t.bucket, t.key(dir.path, true), 1)
	if err := errors.Join(err, t.inTime()); err != nil || len(keys) > 0 {
		return err
	}
	return t.put(dir, nil)
}

// rename moves a file or a directory with everything in it: S3 cannot rename,
// so each object is written again under its new key and then deleted. A client
// copies a directory by itself when it is told that this is another device.
func (t *sgwTx) rename(from *sgwFile, name string, to *sgwFile, newName string) error {
	f, err := t.child(from, name)
	if err != nil {
		return err
	}
	if f == nil {
		return nfsNoEntry
	}
	old, err := t.child(to, newName)
	if err != nil {
		return err
	}
	if err := errors.Join(t.renames(from, f), t.renames(to, old)); err != nil {
		return err
	}
	if f.dir && strings.HasPrefix(to.path+"/", f.path+"/") {
		return nfsInvalid
	}
	if old != nil {
		if old.id == f.id {
			return nil
		}
		if old.dir != f.dir {
			return nfsExists
		}
		if err := t.remove(old); err != nil {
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
		err := t.move(key, target+key[len(source):])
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

func (t *sgwTx) move(from, to string) error {
	if len(to) > sgwPathBytes {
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
