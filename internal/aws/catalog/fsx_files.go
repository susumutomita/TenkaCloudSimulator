package catalog

import (
	"cmp"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The files of FSx for OpenZFS volumes. As in OpenZFS, data is never changed in
// place: a tree of files refers to blocks, a change writes a new block, and a
// copy of a tree shares the blocks of the first one. A backup therefore stores
// its files at once, and data that stayed the same only one time.

const (
	// Simulator limits, for the files, snapshots and backups of all file systems.
	fsxMaxData    = 64 << 20 // bytes of blocks
	fsxMaxRecords = 50000    // files, and references to blocks
	fsxBlock      = 128 << 10
	fsxSector     = 4 << 10 // what a block counts at least

	// The numbers of files. A number is never used again, and a tree keeps the
	// numbers of the one it was copied from.
	fsxRootFile      = 1
	fsxMountFile     = 2 // where another volume is mounted, for clients that do not cross into it
	fsxControlFile   = 3 // .zfs
	fsxSnapshotsFile = 4 // .zfs/snapshot
	fsxFirstFile     = 16

	fsxControlName = ".zfs"
)

const fsxFilesSchema = `
CREATE TABLE IF NOT EXISTS aws_fsx_trees(
 id INTEGER PRIMARY KEY, owner TEXT NOT NULL, volume TEXT NOT NULL, UNIQUE(owner, volume));
CREATE TABLE IF NOT EXISTS aws_fsx_files(
 tree INTEGER NOT NULL REFERENCES aws_fsx_trees(id) ON DELETE CASCADE, id INTEGER NOT NULL,
 parent INTEGER NOT NULL, name BLOB NOT NULL, kind INTEGER NOT NULL, size INTEGER NOT NULL,
 mode INTEGER NOT NULL, uid INTEGER NOT NULL, gid INTEGER NOT NULL,
 atime INTEGER NOT NULL, mtime INTEGER NOT NULL, ctime INTEGER NOT NULL, verifier BLOB,
 PRIMARY KEY(tree, id), UNIQUE(tree, parent, name)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_fsx_folders ON aws_fsx_files(tree, parent) WHERE kind=2;
CREATE TABLE IF NOT EXISTS aws_fsx_blocks(id INTEGER PRIMARY KEY, cost INTEGER NOT NULL, data BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS aws_fsx_extents(
 tree INTEGER NOT NULL, file INTEGER NOT NULL, place INTEGER NOT NULL, block INTEGER NOT NULL REFERENCES aws_fsx_blocks(id),
 PRIMARY KEY(tree, file, place), FOREIGN KEY(tree, file) REFERENCES aws_fsx_files(tree, id) ON DELETE CASCADE) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS aws_fsx_extents_block ON aws_fsx_extents(block);
CREATE TABLE IF NOT EXISTS aws_fsx_usage(
 one INTEGER PRIMARY KEY CHECK(one=1), bytes INTEGER NOT NULL, records INTEGER NOT NULL, next INTEGER NOT NULL);
INSERT OR IGNORE INTO aws_fsx_usage VALUES(1, 0, 0, 16);
CREATE TRIGGER IF NOT EXISTS aws_fsx_owner_deleted AFTER DELETE ON aws_catalog_resources WHEN OLD.service='fsx'
 BEGIN DELETE FROM aws_fsx_trees WHERE owner=OLD.id; END;
CREATE TRIGGER IF NOT EXISTS aws_fsx_file_made AFTER INSERT ON aws_fsx_files
 BEGIN UPDATE aws_fsx_usage SET records=records+1; END;
CREATE TRIGGER IF NOT EXISTS aws_fsx_file_deleted AFTER DELETE ON aws_fsx_files
 BEGIN UPDATE aws_fsx_usage SET records=records-1; END;
CREATE TRIGGER IF NOT EXISTS aws_fsx_extent_made AFTER INSERT ON aws_fsx_extents
 BEGIN UPDATE aws_fsx_usage SET records=records+1; END;
CREATE TRIGGER IF NOT EXISTS aws_fsx_extent_deleted AFTER DELETE ON aws_fsx_extents
 BEGIN UPDATE aws_fsx_usage SET records=records-1;
 DELETE FROM aws_fsx_blocks WHERE id=OLD.block AND NOT EXISTS(SELECT 1 FROM aws_fsx_extents WHERE block=OLD.block); END;
CREATE TRIGGER IF NOT EXISTS aws_fsx_extent_changed AFTER UPDATE ON aws_fsx_extents
 BEGIN DELETE FROM aws_fsx_blocks WHERE id=OLD.block AND NOT EXISTS(SELECT 1 FROM aws_fsx_extents WHERE block=OLD.block); END;
CREATE TRIGGER IF NOT EXISTS aws_fsx_block_made AFTER INSERT ON aws_fsx_blocks
 BEGIN UPDATE aws_fsx_usage SET bytes=bytes+NEW.cost; END;
CREATE TRIGGER IF NOT EXISTS aws_fsx_block_deleted AFTER DELETE ON aws_fsx_blocks
 BEGIN UPDATE aws_fsx_usage SET bytes=bytes-OLD.cost; END`

// fsxFits refuses more files than the simulator keeps, with those that a copy
// is about to add. All that adds files or blocks asks it, so nothing else can
// find the store too full.
func fsxFits(tx *sql.Tx, more int64) error {
	var bytes, records int64
	err := tx.QueryRow("SELECT bytes,records FROM aws_fsx_usage").Scan(&bytes, &records)
	if err == nil && (bytes > fsxMaxData || records+more > fsxMaxRecords) {
		return &ObjectRefusal{Message: fmt.Sprintf("The simulator keeps at most %d MiB in %d files and blocks for Amazon FSx, with snapshots and backups.", fsxMaxData>>20, fsxMaxRecords)}
	}
	return err
}

// fsxCopyFiles gives a new resource the files that another one has of a volume,
// or a new volume an empty root directory when the other one has none. A backup
// names the volumes of its trees; a volume has a tree of its own, without one.
func fsxCopyFiles(q *request, tx *sql.Tx, from, fromVolume, to, toVolume string) error {
	var source, tree int64
	err := tx.QueryRow("SELECT id FROM aws_fsx_trees WHERE owner=? AND volume=?", from, fromVolume).Scan(&source)
	if errors.Is(err, sql.ErrNoRows) && toVolume != "" {
		return nil // a volume of an earlier release
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// A copy refers to the blocks that exist. It takes the only connection for
	// as long as it runs, so one that does not fit never begins.
	var more int64
	if err := tx.QueryRow("SELECT max(1,(SELECT count(*) FROM aws_fsx_files WHERE tree=?)+(SELECT count(*) FROM aws_fsx_extents WHERE tree=?))", source, source).Scan(&more); err != nil {
		return err
	}
	if err := fsxFits(tx, more); err != nil {
		if full, ok := errors.AsType[*ObjectRefusal](err); ok {
			return Failure("ServiceLimitExceeded", full.Message)
		}
		return err
	}
	if err := tx.QueryRow("INSERT INTO aws_fsx_trees(owner,volume) VALUES(?,?) RETURNING id", to, toVolume).Scan(&tree); err != nil {
		return err
	}
	now := q.now().UnixNano()
	if source == 0 {
		_, err = tx.Exec("INSERT INTO aws_fsx_files VALUES(?,?,0,x'',?,0,?,0,0,?,?,?,NULL)", tree, fsxRootFile, nfsFolder, 0o755, now, now, now)
	} else if _, err = tx.Exec("INSERT INTO aws_fsx_files SELECT ?,id,parent,name,kind,size,mode,uid,gid,atime,mtime,ctime,verifier FROM aws_fsx_files WHERE tree=?", tree, source); err == nil {
		_, err = tx.Exec("INSERT INTO aws_fsx_extents SELECT ?,file,place,block FROM aws_fsx_extents WHERE tree=?", tree, source)
	}
	return err
}

// fsxRootPath is the path of a new root volume. AWS documents /fsx. Here the
// path admits the clients, as that of a Storage Gateway file share does, so it
// has a random part that only somebody who may describe the volume knows.
func fsxRootPath() string {
	return "/" + fsxRootName + "-" + newID("hex:32", "")
}

// fsxSecret is the random part of the path of a root volume, or empty for one
// of an earlier release, which has none.
func fsxSecret(root row) string {
	secret, _ := strings.CutPrefix(fsxPath(root), "/"+fsxRootName+"-")
	if raw, err := hex.DecodeString(secret); err != nil || len(raw) != 16 {
		return ""
	}
	return secret
}

func fsxParent(volume row) any {
	return lookupPath(volume.Document, "OpenZFSConfiguration.ParentVolumeId")
}

// fsxPorts runs every second, and all others wait for the store meanwhile, so
// it reads the documents only of a file system that can get a port: its root
// volume keeps files, which one of an earlier release does not. An open port
// needs none, because the path of a root volume never changes.
func fsxPorts(e *Engine, _ *binding) ([]portTarget, error) {
	arns, err := dgStrings(e.store.db, `SELECT arn FROM aws_catalog_resources s WHERE service='fsx' AND kind='fileSystem' AND EXISTS(
		SELECT 1 FROM aws_catalog_resources v JOIN aws_fsx_trees t ON t.owner=v.id AND t.volume=''
		WHERE v.service='fsx' AND v.region=s.region AND v.kind='volume' AND v.parent=s.id AND v.name=?) ORDER BY rowid`, fsxRootName)
	if err != nil {
		return nil, err
	}
	var targets []portTarget
	for _, arn := range arns {
		if open := e.cfg.Ports.open[arn]; open != nil { // written by this goroutine only
			targets = append(targets, open.target)
			continue
		}
		if len(e.cfg.Ports.open) >= portMaxOpen {
			continue
		}
		system, err := findARN(e.store.db, "fsx", arn)
		if errors.Is(err, sql.ErrNoRows) {
			continue // deleted meanwhile
		} else if err != nil {
			return nil, err
		}
		roots, err := listWhere(e.store.db, "service='fsx' AND region=? AND kind='volume' AND parent=? AND name=?", system.Region, system.ID, fsxRootName)
		if err != nil {
			return nil, err
		}
		root := slices.IndexFunc(roots, func(v row) bool { return fsxParent(v) == nil })
		if root < 0 || fsxSecret(roots[root]) == "" {
			continue
		}
		export := nfsExport{path: fsxPath(roots[root]), secret: fsxSecret(roots[root]), run: func(s *nfsSession, user nfsUser, operation func(*nfsTx) error) error {
			return fsxRun(s, system, user, operation)
		}}
		// The ID in the ARN is random, so no later file system has it.
		targets = append(targets, portTarget{id: system.ARN, protocol: "nfs", region: system.Region, resource: system.ARN,
			action: "fsx:DescribeFileSystems", serve: func(c *portClient) { serveNFS(c, export) }})
	}
	return targets, nil
}

// fsxView adds to the answer about an OpenZFS file system or volume what
// depends on its port: a file system is AVAILABLE while clients can use it. As
// in AWS, the answer to a creation comes before that.
func (q *request) fsxView(r row, doc map[string]any) {
	zfs, ok := doc["OpenZFSConfiguration"].(map[string]any)
	if !ok || q.op.Kind == Create || q.op.Kind == Delete {
		return
	}
	system, reason := r.ARN, ""
	if r.Kind == "volume" {
		system = q.fsxARN("fileSystem", r.Parent)
		if _, _, bad := fsxExports(zfs); bad != nil {
			doc["Lifecycle"], reason = "MISCONFIGURED", bad.Error()
		}
	}
	if _, open := q.e.cfg.Ports.endpoint(system); reason == "" && open {
		doc["Lifecycle"] = "AVAILABLE"
		if r.Kind == "fileSystem" {
			zfs = maps.Clone(zfs)
			doc["OpenZFSConfiguration"], zfs["EndpointIpAddress"] = zfs, portAddress
		}
	} else if reason == "" {
		reason = "No NFS port is open for the file system. A standalone simulator with sign-in opens one within a second, unless too many are open or an earlier release created the file system."
	}
	if r.Kind == "volume" {
		delete(doc, "LifecycleTransitionReason")
		if reason != "" {
			doc["LifecycleTransitionReason"] = map[string]any{"Message": reason}
		}
	}
}

// fsxExport is what the NFS exports of a volume give this computer, the only
// client that can reach it.
type fsxExport struct {
	write, crosses, squashes, squashesRoot bool
	uid, gid                               uint32 // of squashed users
}

// fsxOptions are the options of exports(5) that work here, or that ask for what
// is always so. All others are refused: a client would rely on them in vain.
var fsxOptions = map[string]func(*fsxExport){
	"rw": func(e *fsxExport) { e.write = true }, "ro": func(e *fsxExport) { e.write = false },
	"crossmnt": func(e *fsxExport) { e.crosses = true }, "nocrossmnt": func(e *fsxExport) { e.crosses = false },
	"all_squash": func(e *fsxExport) { e.squashes = true }, "no_all_squash": func(e *fsxExport) { e.squashes = false },
	"root_squash": func(e *fsxExport) { e.squashesRoot = true }, "no_root_squash": func(e *fsxExport) { e.squashesRoot = false },
	"sync": func(*fsxExport) {}, "async": func(*fsxExport) {}, "no_subtree_check": func(*fsxExport) {}, "insecure": func(*fsxExport) {},
}

// fsxExports reads the NFS exports of a volume and reports whether they admit
// this computer. Of several entries an address comes before a network, and that
// before the wildcard; of those alike the first one counts:
// https://linux.die.net/man/5/exports
func fsxExports(zfs map[string]any) (export fsxExport, admits bool, err error) {
	best := 0
	for _, item := range refItems(zfs, "NfsExports[].ClientConfigurations[]") {
		entry := item.(map[string]any)
		e := fsxExport{squashesRoot: true, uid: nfsNobody, gid: nfsNobody} // and read-only, unless rw is given
		for _, option := range refValues(entry, "Options[]") {
			name, number, _ := strings.Cut(option, "=")
			id, bad := strconv.ParseUint(number, 10, 31)
			switch set := fsxOptions[option]; {
			case set != nil:
				set(&e)
			case name == "anonuid" && bad == nil:
				e.uid = uint32(id)
			case name == "anongid" && bad == nil:
				e.gid = uint32(id)
			default:
				return e, false, Failure("BadRequest", "The simulator does not support the NFS export option "+strconv.Quote(option)+".")
			}
		}
		clients, self, rank := dataText(entry["Clients"]), netip.MustParseAddr(portAddress), 0
		address, one := netip.ParseAddr(clients)
		network, several := netip.ParsePrefix(clients)
		switch {
		case clients == "*":
			rank = 1
		case several == nil && network.Contains(self):
			rank = 2
		case one == nil && address == self:
			rank = 3
		case one != nil && several != nil:
			return e, false, Failure("BadRequest", "Clients must be *, an IP address or a CIDR range.")
		}
		if rank > best {
			best, export, admits = rank, e, true
		}
	}
	return export, admits, nil
}

// fsxVolume is a volume or a snapshot that the port of its file system serves.
// A snapshot is below its volume and has the exports of it.
type fsxVolume struct {
	row
	tree     int64
	above    *fsxVolume
	export   fsxExport
	admits   bool
	snapshot bool
}

// fsxTx is the nfsStore of an OpenZFS file system. The high half of the ID of a
// file is the Seq of its volume or snapshot, the other half its number.
type fsxTx struct {
	*nfsTx
	user    nfsUser
	volumes map[int64]*fsxVolume
}

func fsxRun(s *nfsSession, served row, user nfsUser, operation func(*nfsTx) error) error {
	return s.client.owned(served, func(tx *sql.Tx, system row) error {
		t := &fsxTx{nfsTx: &nfsTx{nfsSession: s, tx: tx, now: time.Now(), most: fsxMaxData, links: true}, user: user, volumes: map[int64]*fsxVolume{}}
		t.nfsStore = t
		volumes, err := list(tx, system.Service, system.Region, "volume", system.ID)
		if err != nil {
			return err
		}
		known := map[any]*fsxVolume{}
		for _, r := range volumes { // a volume comes after the one above it
			v := &fsxVolume{row: r, above: known[fsxParent(r)]}
			var bad error
			v.export, v.admits, bad = fsxExports(r.Document["OpenZFSConfiguration"].(map[string]any))
			if !v.admits && bad == nil && v.above != nil {
				// "If an IP address is permitted to mount a parent volume, it is
				// also automatically permitted to mount any of the child volumes."
				v.export, v.admits = v.above.export, v.above.admits
			}
			known[r.ID], t.volumes[r.Seq] = v, v
		}
		snapshots, err := listRegion(tx, system.Service, system.Region, "snapshot")
		if err != nil {
			return err
		}
		for _, r := range snapshots {
			if v := known[r.Document["VolumeId"]]; v != nil {
				t.volumes[r.Seq] = &fsxVolume{row: r, above: v, export: v.export, admits: v.admits, snapshot: true}
			}
		}
		return operation(t.nfsTx)
	})
}

func (v *fsxVolume) file(number int64) int64 { return v.Seq<<32 | number }

// of returns the volume of an ID and the number of the file in it.
func (t *fsxTx) of(id int64) (*fsxVolume, int64, error) {
	v := t.volumes[id>>32]
	if v == nil {
		return nil, 0, nfsStale
	}
	number := id & math.MaxUint32
	if !v.admits || !v.export.crosses && (v.snapshot || number == fsxControlFile || number == fsxSnapshotsFile) {
		return nil, 0, nfsAccess
	}
	if v.tree == 0 {
		if err := t.tx.QueryRow("SELECT id FROM aws_fsx_trees WHERE owner=? AND volume=''", v.ID).Scan(&v.tree); err != nil {
			return nil, 0, err
		}
	}
	return v, number, nil
}

func (t *fsxTx) root(path string) (*nfsFile, error) {
	var mounted *fsxVolume
	path = t.export.path + strings.TrimRight(path, "/")
	for _, v := range t.volumes {
		if below := fsxPath(v.row); !v.snapshot && strings.HasPrefix(path+"/", below+"/") && (mounted == nil || len(below) > len(fsxPath(mounted.row))) {
			mounted = v
		}
	}
	if mounted == nil {
		return nil, nfsNoEntry
	}
	f, err := t.directory(mounted.file(fsxRootFile))
	for _, name := range strings.FieldsFunc(path[len(fsxPath(mounted.row)):], func(c rune) bool { return c == '/' }) {
		if err != nil {
			return nil, err
		}
		if f, err = t.child(f, name); err == nil && f == nil {
			err = nfsNoEntry
		} else if err == nil && !f.dir {
			err = nfsNotDirectory
		}
	}
	return f, err
}

func (t *fsxTx) caller(f *nfsFile) nfsUser {
	export, user := t.volumes[f.fs].export, t.user
	if export.squashes {
		return nfsUser{uid: export.uid, gid: export.gid}
	}
	if !export.squashesRoot {
		return user
	}
	if user.uid == 0 {
		user.uid = export.uid
	}
	if user.gid == 0 {
		user.gid = export.gid
	}
	user.groups = slices.DeleteFunc(slices.Clone(user.groups), func(gid uint32) bool { return gid == 0 })
	return user
}

func (t *fsxTx) change(f *nfsFile, _ bool) error {
	v, number := t.volumes[f.fs], f.id&math.MaxUint32
	if !v.export.write || v.snapshot || lookupPath(v.Document, "OpenZFSConfiguration.ReadOnly") == true || number < fsxFirstFile && number != fsxRootFile {
		return nfsReadOnly
	}
	return nil
}

const fsxColumns = "id,parent,kind,size,mode,uid,gid,atime,mtime,ctime"

// stat reads the file that a condition selects in the tree of a volume, or nil.
func (t *fsxTx) stat(v *fsxVolume, where string, args ...any) (*nfsFile, error) {
	if err := t.inTime(); err != nil {
		return nil, err
	}
	f := &nfsFile{fs: v.Seq}
	var kind uint32
	var times [3]int64
	err := t.tx.QueryRow("SELECT "+fsxColumns+" FROM aws_fsx_files WHERE tree=? AND "+where, append([]any{v.tree}, args...)...).
		Scan(&f.id, &f.parent, &kind, &f.size, &f.mode, &f.uid, &f.gid, &times[0], &times[1], &times[2])
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.dir, f.link = kind == nfsFolder, kind == nfsLink
	f.atime, f.mtime, f.ctime = time.Unix(0, times[0]), time.Unix(0, times[1]), time.Unix(0, times[2])
	if f.dir {
		if err := t.tx.QueryRow("SELECT count(*) FROM aws_fsx_files WHERE tree=? AND parent=? AND kind=2", v.tree, f.id).Scan(&f.folders); err != nil {
			return nil, err
		}
	}
	switch {
	case f.id != fsxRootFile:
		f.parent = v.file(f.parent)
	case v.snapshot:
		f.parent = v.above.file(fsxSnapshotsFile)
	default:
		f.folders += len(t.below(v, false))
	}
	f.id = v.file(f.id)
	return f, nil
}

func (t *fsxTx) file(id int64) (*nfsFile, error) {
	v, number, err := t.of(id)
	if err != nil {
		return nil, err
	}
	made, err := time.Parse(time.RFC3339Nano, dataText(v.Document["CreationTime"]))
	f := &nfsFile{id: id, parent: v.file(fsxRootFile), fs: v.Seq, dir: true, mode: 0o755, atime: made, mtime: made, ctime: made}
	switch number {
	case fsxMountFile:
		if v.above == nil { // The root volume is mounted in no other; the ID is forged.
			return nil, nfsStale
		}
		f.parent, f.fs = v.above.file(fsxRootFile), v.above.Seq
		return f, err
	case fsxControlFile:
		f.folders = 1
		return f, err
	case fsxSnapshotsFile:
		f.parent, f.folders = v.file(fsxControlFile), len(t.below(v, true))
		return f, err
	}
	f, err = t.stat(v, "id=?", number)
	if err == nil && f == nil {
		err = nfsStale
	}
	return f, err
}

// below returns the volumes that are mounted in a volume, or its snapshots, by
// their names.
func (t *fsxTx) below(v *fsxVolume, snapshots bool) map[string]*fsxVolume {
	below := map[string]*fsxVolume{}
	for _, volume := range t.volumes {
		if volume.above == v && volume.snapshot == snapshots {
			below[dataText(volume.Document["Name"])] = volume
		}
	}
	return below
}

func (t *fsxTx) child(dir *nfsFile, name string) (*nfsFile, error) {
	switch {
	case len(name) > nfsNameBytes:
		return nil, nfsNameTooLong
	case name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00"):
		return nil, nfsInvalid
	}
	v, number, err := t.of(dir.id)
	if err != nil {
		return nil, err
	}
	switch {
	case number == fsxControlFile && name == "snapshot":
		return t.file(v.file(fsxSnapshotsFile))
	case number == fsxSnapshotsFile:
		if snapshot := t.below(v, true)[name]; snapshot != nil {
			return t.file(snapshot.file(fsxRootFile))
		}
	case number == fsxRootFile && !v.snapshot:
		if name == fsxControlName {
			return t.file(v.file(fsxControlFile))
		}
		if volume := t.below(v, false)[name]; volume != nil {
			// Without crossmnt "an empty directory" is all that a client sees.
			return t.file(volume.file(map[bool]int64{true: fsxRootFile, false: fsxMountFile}[v.export.crosses]))
		}
	}
	return t.stat(v, "parent=? AND name=?", number, []byte(name))
}

func (t *fsxTx) entries(dir *nfsFile) (entries []nfsEntry, complete bool, err error) {
	v, number, err := t.of(dir.id)
	if err != nil {
		return nil, false, err
	}
	var mounted map[string]*fsxVolume
	switch {
	case number == fsxControlFile:
		return []nfsEntry{{v.file(fsxSnapshotsFile), "snapshot"}}, true, nil
	case number == fsxRootFile && !v.snapshot || number == fsxSnapshotsFile:
		mounted = t.below(v, number == fsxSnapshotsFile)
	}
	for name, volume := range mounted {
		entries = append(entries, nfsEntry{volume.file(fsxMountFile), name})
	}
	rows, err := t.tx.Query("SELECT id,name FROM aws_fsx_files WHERE tree=? AND parent=?", v.tree, number)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name []byte
		if err := errors.Join(t.inTime(), rows.Scan(&id, &name)); err != nil {
			return nil, false, err
		}
		if mounted[string(name)] == nil { // A snapshot can bring back a file where a volume is mounted now.
			entries = append(entries, nfsEntry{v.file(id), string(name)})
		}
	}
	slices.SortFunc(entries, func(a, b nfsEntry) int { return cmp.Compare(a.id, b.id) })
	return entries, true, rows.Err()
}

func (t *fsxTx) read(f *nfsFile, offset, count int64) ([]byte, error) {
	v, number, err := t.of(f.id)
	if err != nil {
		return nil, err
	}
	out := make([]byte, min(count, f.size-offset)) // at most nfsTransfer; what no block holds is zero
	rows, err := t.tx.Query("SELECT place,data FROM aws_fsx_extents JOIN aws_fsx_blocks ON id=block WHERE tree=? AND file=? AND place BETWEEN ? AND ?",
		v.tree, number, offset/fsxBlock, (offset+int64(len(out))-1)/fsxBlock)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var place int64
		var data []byte
		if err := errors.Join(t.inTime(), rows.Scan(&place, &data)); err != nil {
			return nil, err
		}
		if at := place*fsxBlock - offset; at >= 0 {
			copy(out[at:], data)
		} else if -at < int64(len(data)) {
			copy(out, data[-at:])
		}
	}
	return out, rows.Err()
}

// replace gives one place of a file a new block, which change makes of the
// present data; nil keeps what is there, also a hole. The former block goes
// with its last reference.
func (t *fsxTx) replace(f *nfsFile, place int64, change func([]byte) []byte) error {
	v, number, err := t.of(f.id)
	if err != nil {
		return err
	}
	var data []byte
	err = t.tx.QueryRow("SELECT data FROM aws_fsx_extents JOIN aws_fsx_blocks ON id=block WHERE tree=? AND file=? AND place=?", v.tree, number, place).Scan(&data)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if data = change(data); data == nil {
		return nil
	}
	var block int64
	if err := t.tx.QueryRow("INSERT INTO aws_fsx_blocks(cost,data) VALUES(?,?) RETURNING id", max(len(data), fsxSector), data).Scan(&block); err != nil {
		return err
	}
	_, err = t.tx.Exec("INSERT INTO aws_fsx_extents VALUES(?,?,?,?) ON CONFLICT DO UPDATE SET block=excluded.block", v.tree, number, place, block)
	return errors.Join(err, fsxFits(t.tx, 0), t.inTime())
}

func (t *fsxTx) write(f *nfsFile, offset int64, data []byte, _ bool) (bool, error) {
	if err := t.change(f, false); err != nil {
		return false, err
	}
	for len(data) > 0 {
		at := int(offset % fsxBlock)
		piece := data[:min(len(data), fsxBlock-at)]
		if err := t.replace(f, offset/fsxBlock, func(block []byte) []byte {
			if grow := at + len(piece) - len(block); grow > 0 {
				block = append(block, make([]byte, grow)...)
			}
			copy(block[at:], piece)
			return block
		}); err != nil {
			return false, err
		}
		data, offset = data[len(piece):], offset+int64(len(piece))
		f.size = max(f.size, offset)
	}
	f.mtime = t.now
	return true, t.store(f)
}

func (t *fsxTx) commit(id int64) (*nfsFile, error) { return t.file(id) }

func (t *fsxTx) save(f *nfsFile, size *uint64) error {
	if err := t.change(f, false); err != nil {
		return err
	}
	if size == nil {
		return t.store(f)
	}
	end := int64(*size)
	if end < f.size {
		v, number, err := t.of(f.id)
		if err != nil {
			return err
		}
		place, rest := end/fsxBlock, int(end%fsxBlock)
		if rest > 0 {
			if err := t.replace(f, place, func(block []byte) []byte {
				if rest >= len(block) {
					return nil
				}
				return block[:rest]
			}); err != nil {
				return err
			}
			place++
		}
		if _, err := t.tx.Exec("DELETE FROM aws_fsx_extents WHERE tree=? AND file=? AND place>=?", v.tree, number, place); err != nil {
			return err
		}
	}
	f.size = end
	return t.store(f)
}

// store keeps the attributes of a file that changed now.
func (t *fsxTx) store(f *nfsFile) error {
	v, number, err := t.of(f.id)
	if err != nil {
		return err
	}
	f.ctime = t.now
	return exactlyOne(t.tx.Exec("UPDATE aws_fsx_files SET size=?,mode=?,uid=?,gid=?,atime=?,mtime=?,ctime=? WHERE tree=? AND id=?",
		f.size, f.mode, f.uid, f.gid, f.atime.UnixNano(), f.mtime.UnixNano(), f.ctime.UnixNano(), v.tree, number))
}

// touch notes that the names in a directory changed.
func (t *fsxTx) touch(dir *nfsFile) error {
	dir.mtime = t.now
	return t.store(dir)
}

func (t *fsxTx) blank(dir *nfsFile, _ string, kind uint32) (*nfsFile, error) {
	mode := map[uint32]uint32{nfsRegular: 0o644, nfsFolder: 0o755, nfsLink: 0o777}[kind]
	return &nfsFile{fs: dir.fs, dir: kind == nfsFolder, link: kind == nfsLink, mode: mode}, nil
}

func (t *fsxTx) make(dir *nfsFile, name string, f *nfsFile, size uint64, verifier []byte) (*nfsFile, error) {
	if err := t.change(dir, false); err != nil {
		return nil, err
	}
	v, above, err := t.of(dir.id)
	if err != nil {
		return nil, err
	}
	var number int64
	if err := t.tx.QueryRow("UPDATE aws_fsx_usage SET next=next+1 WHERE next<4294967295 RETURNING next").Scan(&number); err != nil {
		return nil, err
	}
	kind := nfsRegular
	switch {
	case f.dir:
		kind = nfsFolder
	case f.link:
		kind = nfsLink
	}
	if _, err := t.tx.Exec("INSERT INTO aws_fsx_files VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)", v.tree, number, above, []byte(name), kind, int64(size),
		f.mode, f.uid, f.gid, f.atime.UnixNano(), f.mtime.UnixNano(), t.now.UnixNano(), verifier); err != nil {
		return nil, err
	}
	dir.folders += map[bool]int{true: 1}[f.dir]
	if err := errors.Join(t.touch(dir), fsxFits(t.tx, 0)); err != nil {
		return nil, err
	}
	return t.file(v.file(number))
}

func (t *fsxTx) verifier(f *nfsFile) (made []byte, err error) {
	v, number, err := t.of(f.id)
	if err != nil {
		return nil, err
	}
	err = t.tx.QueryRow("SELECT verifier FROM aws_fsx_files WHERE tree=? AND id=?", v.tree, number).Scan(&made)
	return made, err
}

// loose checks that a file can lose its name: .zfs keeps it, and so does the
// place where a volume is mounted.
func (t *fsxTx) loose(dir, f *nfsFile) error {
	if err := t.change(dir, true); err != nil {
		return err
	}
	if f.id&math.MaxUint32 < fsxFirstFile {
		return nfsAccess
	}
	return nil
}

func (t *fsxTx) remove(dir *nfsFile, _ string, f *nfsFile) error {
	if err := t.loose(dir, f); err != nil {
		return err
	}
	v, number, err := t.of(f.id)
	if err != nil {
		return err
	}
	var used bool
	if err := t.tx.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_fsx_files WHERE tree=? AND parent=?)", v.tree, number).Scan(&used); err != nil {
		return err
	}
	if used {
		return nfsNotEmpty
	}
	return errors.Join(exactlyOne(t.tx.Exec("DELETE FROM aws_fsx_files WHERE tree=? AND id=?", v.tree, number)), t.touch(dir))
}

func (t *fsxTx) rename(from *nfsFile, _ string, f, to *nfsFile, newName string, old *nfsFile) error {
	if err := errors.Join(t.loose(from, f), t.change(to, false)); err != nil {
		return err
	}
	if old != nil {
		if err := t.remove(to, newName, old); err != nil {
			return err
		}
	}
	v, number, err := t.of(f.id)
	if err != nil {
		return err
	}
	if err := exactlyOne(t.tx.Exec("UPDATE aws_fsx_files SET parent=?,name=? WHERE tree=? AND id=?", to.id&math.MaxUint32, []byte(newName), v.tree, number)); err != nil {
		return err
	}
	return errors.Join(t.store(f), t.touch(from), t.touch(to))
}

func (t *fsxTx) inside(dir, f *nfsFile) (bool, error) {
	for dir.id != f.id {
		if dir.parent == 0 {
			return false, nil
		}
		var err error
		if dir, err = t.file(dir.parent); err != nil {
			return false, err
		}
	}
	return true, nil
}

func (t *fsxTx) space() (bytes, freeBytes, files, freeFiles int64, err error) {
	err = t.tx.QueryRow("SELECT bytes,records FROM aws_fsx_usage").Scan(&bytes, &files)
	return fsxMaxData, fsxMaxData - bytes, fsxMaxRecords, fsxMaxRecords - files, err
}
