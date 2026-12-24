package catalog

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// NFS version 3 (RFC 1813) and its MOUNT protocol over ONC RPC (RFC 5531) on
// one TCP port per file share. There is no port mapper, UDP or lock manager.
//
// AUTH_SYS lets a client claim any user, so it admits nobody here. What admits
// a client is the Path of the share, which holds a random part: only somebody
// who may describe the share knows it. MOUNT answers it with the handle of the
// root, and each handle carries a MAC with that random part as the key. A
// client that sends a valid handle therefore knows the Path as well, whichever
// connection it uses and also after a restart.

const (
	rpcMount = 100005
	rpcNFS   = 100003

	// Simulator limits.
	nfsTransfer = 256 << 10 // data of one READ or WRITE
	nfsListed   = 64 << 10  // the reply to one READDIR or READDIRPLUS
	rpcHead     = 4 << 10   // what every connection may send, not counted as kept
	rpcRecord   = rpcHead + nfsTransfer
	nfsReplayed = 1000 // calls whose reply is remembered
	nfsReplay   = 2 * time.Minute
	nfsClosing  = time.Second // for the end of a connection to be seen
)

// nfsStatus is why an operation failed, as RFC 1813 numbers it.
type nfsStatus uint32

func (s nfsStatus) Error() string { return fmt.Sprintf("NFS status %d", uint32(s)) }

const (
	nfsNotPermitted nfsStatus = 1
	nfsNoEntry      nfsStatus = 2
	nfsIO           nfsStatus = 5
	nfsAccess       nfsStatus = 13
	nfsExists       nfsStatus = 17
	nfsOtherDevice  nfsStatus = 18
	nfsNotDirectory nfsStatus = 20
	nfsIsDirectory  nfsStatus = 21
	nfsInvalid      nfsStatus = 22
	nfsFileTooLarge nfsStatus = 27
	nfsNoSpace      nfsStatus = 28
	nfsReadOnly     nfsStatus = 30
	nfsNameTooLong  nfsStatus = 63
	nfsNotEmpty     nfsStatus = 66
	nfsStale        nfsStatus = 70
	nfsBadHandle    nfsStatus = 10001
	nfsNotSync      nfsStatus = 10002
	nfsNotSupported nfsStatus = 10004
	nfsTooSmall     nfsStatus = 10005
	nfsServerFault  nfsStatus = 10006
	nfsTryLater     nfsStatus = 10008
)

func nfsStatusOf(err error) nfsStatus {
	var status nfsStatus
	var refusal *ObjectRefusal
	switch {
	case err == nil:
		return 0
	case errors.As(err, &status):
		return status
	case errors.Is(err, errPortGone):
		return nfsStale
	case errors.Is(err, ErrStorageGatewayRole):
		return nfsAccess
	case errors.Is(err, ErrStorageGatewayBucket), errors.Is(err, ErrStorageGatewayObject):
		return nfsIO
	case errors.As(err, &refusal):
		return nfsNoSpace
	}
	return nfsServerFault
}

// nfsUser is who a client claims to be. It only selects the permission bits of
// files; what a share may do in S3 is up to its role.
type nfsUser struct {
	uid, gid uint32
	groups   []uint32
}

func (u nfsUser) member(gid uint32) bool { return u.gid == gid || slices.Contains(u.groups, gid) }

// squash maps users to nfsnobody. RootSquash is the documented default.
// https://docs.aws.amazon.com/filegateway/latest/files3/CreatingAnNFSFileShare.html
func (u nfsUser) squash(setting string) nfsUser {
	if setting == "AllSquash" || setting != "NoSquash" && u.uid == 0 {
		return nfsUser{uid: sgwNobody, gid: sgwNobody}
	}
	return u
}

// xdrIn reads XDR (RFC 4506). short stays set after a value that is cut off or
// longer than allowed, and every later value is zero.
type xdrIn struct {
	left  []byte
	short bool
}

func (in *xdrIn) take(n int) []byte {
	if n > len(in.left) {
		in.left, in.short = nil, true
		return make([]byte, min(n, 8))
	}
	taken := in.left[:n:n]
	in.left = in.left[n:]
	return taken
}

func (in *xdrIn) u32() uint32 { return binary.BigEndian.Uint32(in.take(4)) }
func (in *xdrIn) u64() uint64 { return binary.BigEndian.Uint64(in.take(8)) }

func (in *xdrIn) bytes(most uint32) []byte {
	n := in.u32()
	if n > most {
		in.left, in.short = nil, true
		return nil
	}
	data := in.take(int(n+3) &^ 3)
	if in.short {
		return nil
	}
	return data[:n]
}

func (in *xdrIn) time() time.Time { return time.Unix(int64(in.u32()), int64(in.u32())) }

// xdrOut writes XDR.
type xdrOut struct{ data []byte }

func (out *xdrOut) u32(values ...uint32) {
	for _, v := range values {
		out.data = binary.BigEndian.AppendUint32(out.data, v)
	}
}

func (out *xdrOut) u64(values ...uint64) {
	for _, v := range values {
		out.data = binary.BigEndian.AppendUint64(out.data, v)
	}
}

func (out *xdrOut) bytes(data []byte) {
	out.u32(uint32(len(data)))
	out.data = append(append(out.data, data...), make([]byte, -len(data)&3)...)
}

func (out *xdrOut) bool(v bool) {
	out.u32(map[bool]uint32{true: 1}[v])
}

func (out *xdrOut) time(at time.Time) {
	out.u32(uint32(min(max(at.Unix(), 0), 1<<32-1)), uint32(at.Nanosecond()))
}

// attributes writes fattr3.
func (out *xdrOut) attributes(t *sgwTx, f *sgwFile) {
	kind, links := uint32(1), uint32(1)
	if f.dir {
		kind, links = 2, uint32(2+f.folders)
	}
	out.u32(kind, f.mode, links, f.uid, f.gid)
	out.u64(uint64(f.size), uint64(f.size), 0, uint64(t.share.Seq), uint64(f.id))
	out.time(f.atime)
	out.time(f.mtime)
	out.time(f.ctime)
}

// after writes post_op_attr.
func (out *xdrOut) after(t *sgwTx, f *sgwFile) {
	out.u32(1)
	out.attributes(t, f)
}

// changed writes wcc_data, without the optional attributes from before.
func (out *xdrOut) changed(t *sgwTx, f *sgwFile) {
	out.u32(0)
	out.after(t, f)
}

// changedDirectory reads a directory again after a change and writes wcc_data.
func (out *xdrOut) changedDirectory(t *sgwTx, dir *sgwFile) error {
	fresh, err := t.file(dir.id)
	if err == nil {
		out.changed(t, fresh)
	}
	return err
}

// created writes what CREATE and MKDIR return.
func (out *xdrOut) created(t *sgwTx, f, dir *sgwFile) error {
	out.u32(1)
	out.bytes(nfsHandle(t.secret, f.id))
	out.after(t, f)
	return out.changedDirectory(t, dir)
}

// nfsHandle is the file ID with its MAC.
func nfsHandle(secret string, id int64) []byte {
	handle := binary.BigEndian.AppendUint64(nil, uint64(id))
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(handle)
	return mac.Sum(handle)
}

// nfsCall is the arguments of one NFS procedure.
type nfsCall struct {
	xdrIn
	secret string
	forged bool // a handle is not one that this share gave out
}

func (in *nfsCall) handle() int64 {
	given := in.bytes(64)
	if len(given) != 8+sha256.Size {
		in.forged = true
		return 0
	}
	id := int64(binary.BigEndian.Uint64(given))
	in.forged = in.forged || !hmac.Equal(given, nfsHandle(in.secret, id))
	return id
}

func (in *nfsCall) name() string { return string(in.bytes(rpcRecord)) }

// nfsAttributes is sattr3: what a client wants to set.
type nfsAttributes struct {
	mode, uid, gid *uint32
	size           *uint64
	atime, mtime   nfsSetTime
}

type nfsSetTime struct {
	how uint32 // 0 leaves the time, 1 takes the server's and 2 the given one
	at  time.Time
}

func (in *nfsCall) attributes() (set nfsAttributes) {
	for _, member := range []**uint32{&set.mode, &set.uid, &set.gid} {
		if in.u32() != 0 {
			v := in.u32()
			*member = &v
		}
	}
	if in.u32() != 0 {
		v := in.u64()
		set.size = &v
	}
	for _, member := range []*nfsSetTime{&set.atime, &set.mtime} {
		if member.how = in.u32(); member.how == 2 {
			member.at = in.time()
		}
		in.short = in.short || member.how > 2
	}
	return set
}

// set changes the attributes of f that the user may change. Only root, which
// needs a share without RootSquash, gives a file to another user.
func (t *sgwTx) set(f *sgwFile, set nfsAttributes, created bool) error {
	owner := created || t.user.uid == 0 || t.user.uid == f.uid
	if set.mode != nil {
		if !owner {
			return nfsNotPermitted
		}
		f.mode = *set.mode & 0o7777
	}
	if set.uid != nil && *set.uid != f.uid {
		if t.user.uid != 0 {
			return nfsNotPermitted
		}
		f.uid = *set.uid
	}
	if set.gid != nil && *set.gid != f.gid {
		if t.user.uid != 0 && !(owner && t.user.member(*set.gid)) {
			return nfsNotPermitted
		}
		f.gid = *set.gid
	}
	for _, change := range []struct {
		set nfsSetTime
		at  *time.Time
	}{{set.atime, &f.atime}, {set.mtime, &f.mtime}} {
		switch change.set.how {
		case 1:
			if !owner && !t.may(f, 2) {
				return nfsAccess
			}
			*change.at = t.now
		case 2:
			if !owner {
				return nfsNotPermitted
			}
			*change.at = change.set.at
		}
	}
	return nil
}

// nfsOperation is a procedure whose arguments were read. It runs in a
// transaction and writes what follows the status of a success.
type nfsOperation func(t *sgwTx, out *xdrOut) error

// nfsProcedures has the procedures of RFC 1813 by number. read only reads the
// arguments: the operation it returns runs after all of them, and every handle,
// proved to be valid. void is the number of optional values, all absent, that
// follow the status of a failure. A gateway has no links and refuses to make one:
// https://aws.amazon.com/storagegateway/faqs/
var nfsProcedures = [22]struct {
	void int
	read func(*nfsCall) nfsOperation
}{
	1: {0, func(in *nfsCall) nfsOperation { // GETATTR
		id := in.handle()
		return func(t *sgwTx, out *xdrOut) error {
			f, err := t.file(id)
			if err == nil {
				out.attributes(t, f)
			}
			return err
		}
	}},
	2: {2, nfsSetAttributes},
	3: {1, nfsLookup},
	4: {1, nfsAccessible},
	5: {1, nil}, // READLINK
	6: {1, nfsRead},
	7: {2, nfsWrite},
	8: {2, nfsCreate},
	9: {2, func(in *nfsCall) nfsOperation { // MKDIR
		dir, name, set := in.handle(), in.name(), in.attributes()
		return func(t *sgwTx, out *xdrOut) error { return t.create(out, dir, name, set, true, nil) }
	}},
	10: {2, nil}, // SYMLINK
	11: {2, nil}, // MKNOD
	12: {2, nfsRemove(false)},
	13: {2, nfsRemove(true)}, // RMDIR
	14: {4, func(in *nfsCall) nfsOperation { // RENAME
		from, name, to, newName := in.handle(), in.name(), in.handle(), in.name()
		return func(t *sgwTx, out *xdrOut) error {
			source, err := t.directory(from)
			if err != nil {
				return err
			}
			target, err := t.directory(to)
			if err != nil {
				return err
			}
			if err := t.rename(source, name, target, newName); err != nil {
				return err
			}
			return errors.Join(out.changedDirectory(t, source), out.changedDirectory(t, target))
		}
	}},
	15: {3, nil}, // LINK
	16: {1, nfsReadDirectory(false)},
	17: {1, nfsReadDirectory(true)},
	18: {1, func(in *nfsCall) nfsOperation { // FSSTAT
		id := in.handle()
		return func(t *sgwTx, out *xdrOut) error {
			f, err := t.file(id)
			if err != nil {
				return err
			}
			bytes, objects, err := t.Free(t.ctx, t.tx)
			if err != nil {
				return err
			}
			out.after(t, f)
			out.u64(core.MaxStoredBytes, uint64(max(bytes, 0)), uint64(max(bytes, 0)), core.MaxObjects, uint64(max(objects, 0)), uint64(max(objects, 0)))
			out.u32(0)
			return nil
		}
	}},
	19: {1, func(in *nfsCall) nfsOperation { // FSINFO
		id := in.handle()
		return func(t *sgwTx, out *xdrOut) error {
			f, err := t.file(id)
			if err != nil {
				return err
			}
			out.after(t, f)
			out.u32(nfsTransfer, nfsTransfer, 4096, nfsTransfer, nfsTransfer, 4096, nfsListed)
			out.u64(core.MaxObjectBytes)
			out.u32(0, 1)        // times have nanoseconds
			out.u32(0x08 | 0x10) // all files have the same PATHCONF, and times can be set
			return nil
		}
	}},
	20: {1, func(in *nfsCall) nfsOperation { // PATHCONF
		id := in.handle()
		return func(t *sgwTx, out *xdrOut) error {
			f, err := t.file(id)
			if err != nil {
				return err
			}
			out.after(t, f)
			out.u32(1, sgwNameBytes)
			for _, v := range []bool{true, true, false, true} { // long names are refused, chown is restricted, and names keep their case
				out.bool(v)
			}
			return nil
		}
	}},
	21: {2, func(in *nfsCall) nfsOperation { // COMMIT
		id := in.handle()
		_, _ = in.u64(), in.u32() // always the whole file
		return func(t *sgwTx, out *xdrOut) error {
			f, err := t.commit(id)
			if err != nil {
				return err
			}
			out.changed(t, f)
			out.data = append(out.data, t.open.verifier[:]...)
			return nil
		}
	}},
}

func nfsSetAttributes(in *nfsCall) nfsOperation {
	id, set := in.handle(), in.attributes()
	var guard time.Time
	guarded := in.u32() != 0
	if guarded {
		guard = in.time()
	}
	return func(t *sgwTx, out *xdrOut) error {
		f, err := t.file(id)
		if err != nil {
			return err
		}
		if f.path == "" {
			return nfsNotPermitted // the root has the defaults of the share
		}
		if guarded && !guard.Equal(f.ctime) {
			return nfsNotSync
		}
		if set != (nfsAttributes{}) {
			if f.dir && set.size != nil {
				return nfsIsDirectory
			}
			data, err := t.content(f)
			if err != nil {
				return err
			}
			if set.size != nil {
				if err := t.accessible(f, 2); err != nil {
					return err
				}
				if *set.size > core.MaxObjectBytes {
					return nfsFileTooLarge
				}
				data, f.mtime = sgwResize(data, int64(*set.size)), t.now
			}
			if err := t.set(f, set, false); err != nil {
				return err
			}
			if err := t.put(f, data); err != nil {
				return err
			}
		}
		out.changed(t, f)
		return nil
	}
}

func nfsLookup(in *nfsCall) nfsOperation {
	id, name := in.handle(), in.name()
	return func(t *sgwTx, out *xdrOut) error {
		dir, err := t.directory(id)
		if err != nil {
			return err
		}
		if !t.may(dir, 1) {
			return nfsAccess
		}
		f := dir
		switch {
		case name == ".." && dir.parent != 0:
			f, err = t.file(dir.parent)
		case name != "." && name != "..":
			f, err = t.child(dir, name)
		}
		if err != nil {
			return err
		}
		if f == nil {
			return nfsNoEntry
		}
		out.bytes(nfsHandle(t.secret, f.id))
		out.after(t, f)
		out.after(t, dir)
		return nil
	}
}

func nfsAccessible(in *nfsCall) nfsOperation {
	id, asked := in.handle(), in.u32()
	return func(t *sgwTx, out *xdrOut) error {
		f, err := t.file(id)
		if err != nil {
			return err
		}
		const read, lookup, modify, extend, remove, execute = 1, 2, 4, 8, 16, 32
		key, granted := t.key(f.path, f.dir), uint32(0)
		if t.may(f, 4) {
			granted |= read
		}
		if t.may(f, 1) {
			granted |= map[bool]uint32{true: lookup, false: execute}[f.dir]
		}
		if t.may(f, 2) && t.allow("s3:PutObject", key) == nil {
			granted |= modify | extend
		}
		if f.dir && t.may(f, 2) && t.allow("s3:DeleteObject", key) == nil {
			granted |= remove
		}
		out.after(t, f)
		out.u32(granted & asked)
		return nil
	}
}

func nfsRead(in *nfsCall) nfsOperation {
	id, offset, count := in.handle(), in.u64(), in.u32()
	return func(t *sgwTx, out *xdrOut) error {
		f, err := t.file(id)
		if err != nil {
			return err
		}
		if f.dir {
			return nfsIsDirectory
		}
		if err := t.accessible(f, 4); err != nil {
			return err
		}
		start := int64(min(offset, uint64(f.size)))
		data, err := t.read(f, start, int64(min(count, nfsTransfer)))
		if err != nil {
			return err
		}
		if !t.keep(int64(len(data))) {
			return nfsTryLater
		}
		out.after(t, f)
		out.u32(uint32(len(data)))
		out.bool(start+int64(len(data)) == f.size)
		out.bytes(data)
		return nil
	}
}

func nfsWrite(in *nfsCall) nfsOperation {
	id, offset, count, stable, data := in.handle(), in.u64(), in.u32(), in.u32(), in.bytes(nfsTransfer)
	in.short = in.short || stable > 2
	return func(t *sgwTx, out *xdrOut) error {
		if int(count) != len(data) {
			return nfsInvalid
		}
		f, err := t.file(id)
		if err != nil {
			return err
		}
		if err := t.accessible(f, 2); err != nil {
			return err
		}
		if err := t.write(f, offset, data, stable != 0); err != nil {
			return err
		}
		out.changed(t, f)
		out.u32(count, map[bool]uint32{true: 2}[stable != 0]) // FILE_SYNC or UNSTABLE
		out.data = append(out.data, t.open.verifier[:]...)
		return nil
	}
}

func nfsCreate(in *nfsCall) nfsOperation {
	const guarded, exclusive = 1, 2
	dir, name, how := in.handle(), in.name(), in.u32()
	var set nfsAttributes
	var verifier []byte
	switch how {
	case exclusive:
		verifier = in.take(8)
	case 0, guarded:
		set = in.attributes()
	default:
		in.short = true
	}
	return func(t *sgwTx, out *xdrOut) error {
		return t.create(out, dir, name, set, false, func(f *sgwFile) error {
			var made []byte
			if err := t.tx.QueryRow("SELECT verifier FROM aws_storagegateway_files WHERE id=?", f.id).Scan(&made); err != nil {
				return err
			}
			if f.dir || how == guarded || how == exclusive && subtle.ConstantTimeCompare(made, verifier) != 1 {
				return nfsExists
			}
			if set.size == nil { // the other attributes are only for a new file
				return nil
			}
			if err := t.accessible(f, 2); err != nil {
				return err
			}
			if *set.size > core.MaxObjectBytes {
				return nfsFileTooLarge
			}
			data, err := t.content(f)
			if err != nil {
				return err
			}
			f.mtime = t.now
			return t.put(f, sgwResize(data, int64(*set.size)))
		}, verifier...)
	}
}

// create makes a file or directory and writes the reply. existing decides on a
// file that has the name already; without it the name is refused.
func (t *sgwTx) create(out *xdrOut, id int64, name string, set nfsAttributes, folder bool, existing func(*sgwFile) error, verifier ...byte) error {
	dir, err := t.directory(id)
	if err != nil {
		return err
	}
	if !t.may(dir, 1) {
		return nfsAccess
	}
	f, err := t.child(dir, name)
	if err != nil {
		return err
	}
	if f != nil {
		if existing == nil {
			return nfsExists
		}
		if err := existing(f); err != nil {
			return err
		}
		return out.created(t, f, dir)
	}
	if err := t.renames(dir, nil); err != nil {
		return err
	}
	var data []byte
	if set.size != nil && !folder {
		if *set.size > core.MaxObjectBytes {
			return nfsFileTooLarge
		}
		data = make([]byte, *set.size)
	}
	f = &sgwFile{path: path.Join(dir.path, name), dir: folder, atime: t.now, mtime: t.now}
	t.defaults(f)
	f.uid, f.gid = t.user.uid, t.user.gid
	if err := t.set(f, set, true); err != nil {
		return err
	}
	if err := errors.Join(t.put(f, data), t.vacate(dir.id, name)); err != nil {
		return err
	}
	if f.id, err = t.id(dir.id, name); err != nil {
		return err
	}
	if err := exactlyOne(t.tx.Exec("UPDATE aws_storagegateway_files SET verifier=? WHERE id=?", verifier, f.id)); err != nil {
		return err
	}
	if f, err = t.file(f.id); err != nil {
		return err
	}
	return out.created(t, f, dir)
}

func nfsRemove(folder bool) func(*nfsCall) nfsOperation {
	return func(in *nfsCall) nfsOperation {
		id, name := in.handle(), in.name()
		return func(t *sgwTx, out *xdrOut) error {
			dir, err := t.directory(id)
			if err != nil {
				return err
			}
			f, err := t.child(dir, name)
			switch {
			case err != nil:
				return err
			case f == nil:
				return nfsNoEntry
			case f.dir && !folder:
				return nfsIsDirectory
			case !f.dir && folder:
				return nfsNotDirectory
			}
			if err := t.renames(dir, f); err != nil {
				return err
			}
			if err := t.remove(f); err != nil {
				return err
			}
			if err := t.retain(dir); err != nil {
				return err
			}
			return out.changedDirectory(t, dir)
		}
	}
}

// nfsReadDirectory lists a directory. The cookie of an entry is its file ID
// after the places of "." and "..", so that it stays valid whatever changes.
func nfsReadDirectory(plus bool) func(*nfsCall) nfsOperation {
	return func(in *nfsCall) nfsOperation {
		id, cookie, _, most := in.handle(), in.u64(), in.u64(), in.u32()
		if plus {
			most = in.u32() // the former limit is a hint for the names alone
		}
		return func(t *sgwTx, out *xdrOut) error {
			dir, err := t.directory(id)
			if err != nil {
				return err
			}
			if !t.may(dir, 4) {
				return nfsAccess
			}
			listed, complete, err := t.entries(dir)
			if err != nil {
				return err
			}
			above := dir.parent
			if above == 0 {
				above = dir.id
			}
			listed = append([]sgwEntry{{dir.id, "."}, {above, ".."}}, listed...)
			start := len(out.data) - 4 // the status counts as well
			out.after(t, dir)
			out.u64(0)
			const end = 8 // no more entries, and whether the directory ends
			limit, some := start+int(min(most, nfsListed)), false
			for i, entry := range listed {
				place := uint64(entry.id) + 2
				if i < 2 {
					place = uint64(i) + 1
				}
				if place <= cookie {
					continue
				}
				size := len(out.data)
				out.u32(1)
				out.u64(uint64(entry.id))
				out.bytes([]byte(entry.name))
				out.u64(place)
				if plus {
					if err := out.entry(t, dir, entry, i); err != nil {
						return err
					}
				}
				if len(out.data)+end > limit {
					if !some {
						return nfsTooSmall
					}
					out.data = out.data[:size]
					out.u32(0, 0)
					return nil
				}
				some = true
			}
			if len(out.data)+end > limit {
				return nfsTooSmall
			}
			out.u32(0)
			out.bool(complete)
			return nil
		}
	}
}

// entry writes the attributes and the handle of a directory entry, or neither
// when the role may not read them.
func (out *xdrOut) entry(t *sgwTx, dir *sgwFile, entry sgwEntry, place int) (err error) {
	f := dir
	switch {
	case place == 1:
		f, err = t.file(entry.id)
	case place > 1:
		f, err = t.child(dir, entry.name)
	}
	if err == nfsAccess || err == nil && f == nil {
		out.u32(0, 0)
		return nil
	}
	if err != nil {
		return err
	}
	out.after(t, f)
	out.u32(1)
	out.bytes(nfsHandle(t.secret, f.id))
	return nil
}

// nfsOnce are the procedures that can fail when the same call runs twice:
// SETATTR, CREATE, MKDIR, REMOVE, RMDIR and RENAME.
var nfsOnce = []uint32{2, 8, 9, 12, 13, 14}

// nfsReplies remembers the last successful calls of nfsOnce. A client whose
// connection ended before the reply sends the call again on a new connection,
// with the same transaction ID.
type nfsReplies struct {
	mu   sync.Mutex
	last []nfsReplied // the newest at the end
}

type nfsReplied struct {
	call  string          // the ID, the procedure, the user and the arguments
	by    context.Context // of the connection
	at    time.Time
	reply string
	read  bool // by the client, as its next WRITE suggests
}

func (r *nfsReplies) add(replied nfsReplied) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last = append(r.last, replied)
	r.last = slices.Delete(r.last, 0, max(len(r.last)-nfsReplayed, 0))
}

// wrote notes that a connection writes to a file, as a sign that the client has
// read the replies to its calls that made or changed the file. Only for a new
// file is that certain, because the reply gave its handle: a client that writes
// to a known file without waiting for the reply has its call run again.
func (r *nfsReplies) wrote(by context.Context, handle string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.last {
		known := &r.last[i]
		known.read = known.read || known.by == by && (strings.Contains(known.call, handle) || strings.Contains(known.reply, handle))
	}
}

// find returns the reply to an equal call of another connection than by. IDs
// can repeat, but a client does not go on with a file before it has the reply:
// after a later change of the place by one of the two connections, this call is
// a new one.
func (r *nfsReplies) find(by context.Context, call, place string) (nfsReplied, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := map[context.Context]bool{}
	for _, known := range slices.Backward(r.last) {
		if known.call == call {
			return known, !known.read && known.by != by && !changed[by] && !changed[known.by] && time.Since(known.at) < nfsReplay
		}
		if strings.Contains(known.call, place) {
			changed[known.by] = true
		}
	}
	return nfsReplied{}, false
}

// nfsPlace is the start of the arguments of a call: the file that it changes,
// or the directory and the name for a procedure of nfsOnce but SETATTR.
func nfsPlace(procedure uint32, args []byte) string {
	in := xdrIn{left: args}
	in.bytes(64)
	if procedure != 2 {
		in.bytes(rpcRecord)
	}
	return string(args[:len(args)-len(in.left)])
}

// repeated returns the reply to a call that ran already, when the connection
// that sent it ended. An open one means that two clients chose the same ID. The
// simulator sees the end of a connection only when it reads from it again, so
// this waits a moment without holding up the share.
func (s *sgwSession) repeated(call, place string) []byte {
	replies := &s.client.e.cfg.StorageGatewayFiles.replies
	known, found := replies.find(s.ctx, call, place)
	if found && known.by.Err() == nil {
		s.open.mu.Unlock()
		select {
		case <-known.by.Done():
		case <-s.ctx.Done():
		case <-time.After(nfsClosing):
		}
		s.open.mu.Lock()
		known, found = replies.find(s.ctx, call, place)
	}
	if !found || known.by.Err() == nil {
		return nil
	}
	return []byte(known.reply)
}

// rpcCall reads one record, which can come in several fragments. keep declares
// how long the record is so far. When too much is kept already, the rest is
// read and dropped: whole is false, and the head is enough for a reply.
func rpcCall(in io.Reader, keep func(int64) bool) (record []byte, whole bool, err error) {
	whole = true
	for length := 0; ; {
		var head [4]byte
		if _, err := io.ReadFull(in, head[:]); err != nil {
			return nil, false, err
		}
		size := binary.BigEndian.Uint32(head[:])
		last := size>>31 == 1
		size &= 1<<31 - 1
		if size == 0 && !last || int(size) > rpcRecord-length {
			return nil, false, errors.New("the RPC record is empty or too long")
		}
		length += int(size)
		start, end := len(record), length
		if whole = whole && (length <= rpcHead || keep(int64(length))); !whole {
			end = max(start, rpcHead)
		}
		record = append(record, make([]byte, end-start)...)
		if _, err := io.ReadFull(in, record[start:]); err != nil {
			return nil, false, err
		}
		if _, err := io.CopyN(io.Discard, in, int64(size)-int64(end-start)); err != nil {
			return nil, false, err
		}
		if last {
			return record, whole, nil
		}
	}
}

func serveNFS(c *portClient, share row) {
	s := sgwJoin(c, share)
	defer func() {
		c.cancel() // first, for a client that sends its last call again
		s.leave()
	}()
	// The share acts through its role. No identity of the simulator stands
	// behind the client, and nothing can take it for one.
	nobody := PortIdentity{Context: provider.WithLiveCredential(c.ctx, func(context.Context) (context.Context, error) { return nil, errPortSignIn })}
	in := bufio.NewReaderSize(c, 64<<10)
	for {
		call, whole, err := rpcCall(in, s.keep)
		if err != nil {
			return
		}
		reply := s.answer(call, whole, func() { c.signIn(nobody) })
		if reply == nil {
			return
		}
		binary.BigEndian.PutUint32(reply, 1<<31|uint32(len(reply)-4))
		if _, err := c.Write(reply); err != nil {
			return
		}
		s.keep(0)
	}
}

// answer returns the reply to one call, after four bytes for the record mark,
// or nil when the record is no call. signIn is called once the client proved
// that it knows the Path of the share.
func (s *sgwSession) answer(record []byte, whole bool, signIn func()) []byte {
	s.open.mu.Lock()
	defer s.open.mu.Unlock()
	in := &nfsCall{xdrIn: xdrIn{left: record}, secret: s.secret}
	xid, kind, version := in.u32(), in.u32(), in.u32()
	program, programVersion, procedure := in.u32(), in.u32(), in.u32()
	flavor, credential := in.u32(), &xdrIn{left: in.bytes(400)}
	_, _ = in.u32(), in.bytes(400) // the verifier of the call
	if in.short || kind != 0 {
		return nil
	}
	out := &xdrOut{}
	out.u32(0, xid, 1)
	if version != 2 {
		out.u32(1, 0, 2, 2)
		return out.data
	}
	user, machine := nfsUser{uid: sgwNobody, gid: sgwNobody}, []byte(nil)
	switch flavor {
	case 0: // AUTH_NONE
	case 1: // AUTH_SYS
		_, machine = credential.u32(), credential.bytes(255)
		user = nfsUser{uid: credential.u32(), gid: credential.u32()}
		groups := credential.u32()
		credential.short = credential.short || groups > 16
		for range min(groups, 16) {
			user.groups = append(user.groups, credential.u32())
		}
	default:
		credential.short = true
	}
	if credential.short {
		out.u32(1, 1, 1) // AUTH_BADCRED
		return out.data
	}
	const unavailable, mismatch, unknown, garbage = 1, 2, 3, 4
	out.u32(0, 0, 0)
	switch {
	case program != rpcMount && program != rpcNFS:
		out.u32(unavailable)
	case programVersion != 3:
		out.u32(mismatch, 3, 3)
	case procedure == 0:
		out.u32(0)
	case program == rpcMount:
		if procedure > 5 {
			out.u32(unknown)
			break
		}
		var path []byte
		if procedure == 1 || procedure == 3 {
			path = in.bytes(sgwPathBytes)
		}
		if in.short {
			out.u32(garbage)
			break
		}
		out.u32(0)
		switch procedure {
		case 1: // MNT
			s.mount(path, user, out, signIn)
		case 2, 5: // DUMP and EXPORT tell nobody what is exported
			out.u32(0)
		} // UMNT and UMNTALL return nothing
	case procedure >= uint32(len(nfsProcedures)):
		out.u32(unknown)
	default:
		called, args := nfsProcedures[procedure], in.left
		var status nfsStatus = nfsNotSupported
		done := len(out.data)
		if called.read != nil {
			operation := called.read(in)
			if in.short && whole {
				out.u32(garbage)
				break
			}
			run := func() nfsStatus {
				out.u32(0, 0)
				return nfsStatusOf(s.run(user, func(t *sgwTx) error { return operation(t, out) }))
			}
			if !in.forged {
				signIn()
			}
			switch {
			case in.forged:
				status = nfsBadHandle
			case in.short:
				status = nfsNoSpace // to keep the arguments
			case slices.Contains(nfsOnce, procedure):
				call := fmt.Sprint(xid, procedure, machine, user) + string(args[:len(args)-len(in.left)])
				if reply := s.repeated(call, nfsPlace(procedure, args)); reply != nil {
					return reply
				}
				if status = run(); status == 0 {
					s.client.e.cfg.StorageGatewayFiles.replies.add(nfsReplied{call: call, by: s.ctx, at: time.Now(), reply: string(out.data)})
				}
			default:
				if status = run(); procedure == 7 {
					s.client.e.cfg.StorageGatewayFiles.replies.wrote(s.ctx, nfsPlace(2, args))
				}
			}
		}
		if status != 0 {
			out.data = out.data[:done]
			out.u32(0, uint32(status))
			out.u32(make([]uint32, called.void)...)
		}
	}
	return out.data
}

// mount gives a client that names the exact Path the handle of the root.
func (s *sgwSession) mount(path []byte, user nfsUser, out *xdrOut, signIn func()) {
	if subtle.ConstantTimeCompare(path, []byte(dataText(s.share.Document["Path"]))) != 1 {
		out.u32(uint32(nfsAccess))
		return
	}
	var root int64
	err := s.run(user, func(t *sgwTx) (err error) {
		root, err = t.id(0, "")
		return err
	})
	switch status := nfsStatusOf(err); status {
	case 0:
		signIn()
		out.u32(0)
		out.bytes(nfsHandle(s.secret, root))
		out.u32(1, 1) // AUTH_SYS
	case nfsAccess, nfsIO:
		out.u32(uint32(status))
	default:
		out.u32(uint32(nfsServerFault))
	}
}
