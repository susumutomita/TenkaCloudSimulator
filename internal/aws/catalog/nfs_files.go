package catalog

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"time"
)

// What the NFS protocol needs of the service whose files it serves: an NFS
// file share of Storage Gateway, or an OpenZFS file system of Amazon FSx.

const (
	// Of RFC 1813: MNTPATHLEN and MNTNAMLEN.
	nfsPathBytes = 1024
	nfsNameBytes = 255
	nfsNobody    = 65534 // the user and group that squashed users become

	nfsPendingCost = 1 << 10 // counted for each file with uncommitted data
)

// nfsExport is what one port serves.
type nfsExport struct {
	// path begins every path that a client can mount. It holds secret, the
	// random part that admits a client.
	path, secret string
	// run executes one operation in a transaction, with the store in its nfsTx.
	run func(s *nfsSession, user nfsUser, operation func(*nfsTx) error) error
}

// nfsFile is a file, directory or symbolic link as it is stored now.
type nfsFile struct {
	id, parent          int64 // parent is 0 for a directory that a client mounts
	fs                  int64 // the volume it is on: no file moves to another one
	dir, link           bool
	folders             int // directories in this one
	size                int64
	mode, uid, gid      uint32
	atime, mtime, ctime time.Time

	sgwObject
}

type nfsEntry struct {
	id   int64
	name string
}

// nfsStore has the files of one operation. The protocol checked the user and
// the kinds of the files; a store refuses what it cannot do, and every change
// where change does.
type nfsStore interface {
	// root returns the directory at what follows the path of the export.
	root(path string) (*nfsFile, error)
	file(id int64) (*nfsFile, error)
	// child returns the file with a name in a directory, or nil.
	child(dir *nfsFile, name string) (*nfsFile, error)
	// entries returns the names in a directory in the order of their IDs.
	// complete is false while more of them get an ID with the next call.
	entries(dir *nfsFile) (entries []nfsEntry, complete bool, err error)
	// caller is the user as whom the client accesses a file.
	caller(f *nfsFile) nfsUser
	// change refuses a change of a file, or the removal of a name from a directory.
	change(f *nfsFile, remove bool) error
	read(f *nfsFile, offset, count int64) ([]byte, error)
	// write reports whether the data is stored, as it is when stable is asked.
	write(f *nfsFile, offset int64, data []byte, stable bool) (bool, error)
	// commit stores what write kept of a file.
	commit(id int64) (*nfsFile, error)
	// save stores the attributes of a file, and its size when one is given.
	save(f *nfsFile, size *uint64) error
	// blank is a new file that make then stores. verifier returns what made it.
	blank(dir *nfsFile, name string, kind uint32) (*nfsFile, error)
	make(dir *nfsFile, name string, f *nfsFile, size uint64, verifier []byte) (*nfsFile, error)
	verifier(f *nfsFile) ([]byte, error)
	// remove deletes a file or an empty directory.
	remove(dir *nfsFile, name string, f *nfsFile) error
	// rename moves f, over old if that is a file. inside reports whether dir is
	// f or below it.
	rename(from *nfsFile, name string, f, to *nfsFile, newName string, old *nfsFile) error
	inside(dir, f *nfsFile) (bool, error)
	// space returns the bytes and the files that the store holds, and has left.
	space() (bytes, freeBytes, files, freeFiles int64, err error)
}

// nfsTx is one NFS operation in a transaction.
type nfsTx struct {
	nfsStore
	*nfsSession
	tx    *sql.Tx
	now   time.Time
	most  int64 // bytes in one file
	links bool  // the store has symbolic links; a gateway has not: https://aws.amazon.com/storagegateway/faqs/
}

// inTime returns an error once the operation has to end, which undoes it: all
// of the simulator waits for the transaction. It stands before each access to
// the store and in each loop over names.
func (t *nfsTx) inTime() error {
	if t.client.spent() {
		return nfsTryLater
	}
	return nil
}

func (t *nfsTx) directory(id int64) (*nfsFile, error) {
	f, err := t.file(id)
	if err == nil && !f.dir {
		err = nfsNotDirectory
	}
	return f, err
}

// may reports whether the mode of a file gives its user the read (4), write
// (2) and search (1) bits.
func (t *nfsTx) may(f *nfsFile, bits uint32) bool {
	user, shift := t.caller(f), 0
	switch {
	case user.uid == 0:
		return bits&1 == 0 || f.dir || f.mode&0o111 != 0
	case user.uid == f.uid:
		shift = 6
	case user.member(f.gid):
		shift = 3
	}
	return f.mode>>shift&bits == bits
}

// accessible checks that the user may read (4) or write (2) the data of a file.
// As on other NFS servers the owner always can, because a client checks the
// mode only when it opens a file.
func (t *nfsTx) accessible(f *nfsFile, bits uint32) error {
	switch {
	case f.dir:
		return nfsIsDirectory
	case f.link:
		return nfsInvalid
	case t.caller(f).uid != f.uid && !t.may(f, bits):
		return nfsAccess
	}
	return nil
}

// renames checks that the user may add or remove a name in a directory. In one
// with the sticky bit only the owners may remove an existing file.
func (t *nfsTx) renames(dir, existing *nfsFile) error {
	if !t.may(dir, 3) || existing != nil && dir.mode&0o1000 != 0 && !slices.Contains([]uint32{0, dir.uid, existing.uid}, t.caller(dir).uid) {
		return nfsAccess
	}
	return nil
}

// set changes the attributes of f that the user may change. Only root, which
// needs an export that does not squash it, gives a file to another user.
func (t *nfsTx) set(f *nfsFile, set nfsAttributes, created bool) error {
	user := t.caller(f)
	owner := created || user.uid == 0 || user.uid == f.uid
	if set.mode != nil {
		if !owner {
			return nfsNotPermitted
		}
		f.mode = *set.mode & 0o7777
	}
	if set.uid != nil && *set.uid != f.uid {
		if user.uid != 0 {
			return nfsNotPermitted
		}
		f.uid = *set.uid
	}
	if set.gid != nil && *set.gid != f.gid {
		if user.uid != 0 && !(owner && user.member(*set.gid)) {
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

// resizes checks a new size of a file and returns it, or nil when none is set.
func (t *nfsTx) resizes(f *nfsFile, set nfsAttributes) (*uint64, error) {
	if set.size == nil {
		return nil, nil
	}
	if err := t.accessible(f, 2); err != nil {
		return nil, err
	}
	if *set.size > uint64(t.most) {
		return nil, nfsFileTooLarge
	}
	f.mtime = t.now
	return set.size, nil
}

// create makes a file and writes the reply. existing decides on one that has
// the name already; without it the name is refused.
func (t *nfsTx) create(out *xdrOut, id int64, name string, set nfsAttributes, kind uint32, content, verifier []byte, existing func(*nfsFile) error) error {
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
	if f, err = t.blank(dir, name, kind); err != nil {
		return err
	}
	user := t.caller(dir)
	f.uid, f.gid, f.atime, f.mtime = user.uid, user.gid, t.now, t.now
	if err := t.set(f, set, true); err != nil {
		return err
	}
	var size uint64
	if set.size != nil && kind == nfsRegular {
		if size = *set.size; size > uint64(t.most) {
			return nfsFileTooLarge
		}
	}
	if f, err = t.make(dir, name, f, size, verifier); err != nil {
		return err
	}
	if content != nil {
		if _, err := t.write(f, 0, content, true); err != nil {
			return err
		}
	}
	return out.created(t, f, dir)
}

// move gives a file another name, which can be the one of a file or an empty
// directory that it replaces.
func (t *nfsTx) move(from *nfsFile, name string, to *nfsFile, newName string) error {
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
	if from.fs != to.fs {
		return nfsOtherDevice
	}
	if f.dir {
		if inside, err := t.inside(to, f); err != nil {
			return err
		} else if inside {
			return nfsInvalid
		}
	}
	if old != nil && old.id == f.id {
		return nil
	}
	if old != nil && old.dir != f.dir {
		return nfsExists
	}
	return t.rename(from, name, f, to, newName, old)
}

// nfsServer has what the NFS ports of one engine share.
type nfsServer struct {
	mu      sync.Mutex
	open    map[string]*nfsOpen // by the ID of the port, while clients are connected
	replies nfsReplies
}

type nfsOpen struct {
	clients int        // guarded by nfsServer.mu
	mu      sync.Mutex // held during each call
	pending map[int64]nfsPending
	// verifier changes when pending data is lost, which tells the clients to
	// write it again.
	verifier [8]byte
}

// nfsPending is a file with uncommitted data. It counts for the connection
// that wrote to it last, and is lost when that connection ends: a client that
// did not commit may have been stopped in the middle of the file, which must
// not become an object. base is the ETag of the object that the data changes:
// it is never stored over another one. A rename stores the same object again,
// which has the ETag copied when the first one was uploaded in parts.
type nfsPending struct {
	data   []byte
	base   string
	copied string
	at     time.Time
	by     *nfsSession
}

func (p nfsPending) cost() int64 { return int64(cap(p.data)) + nfsPendingCost }

// nfsSession is one connection.
type nfsSession struct {
	client *portClient
	ctx    context.Context
	export nfsExport
	open   *nfsOpen

	counting sync.Mutex
	pending  int64 // bytes of its pending files
	more     int64 // of the call that it makes
}

// keep declares that the simulator keeps the pending files of the session and
// some more bytes for it. It is false when all clients keep too much.
func (s *nfsSession) keep(more int64) bool {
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
func (s *nfsSession) release(bytes int64) {
	s.counting.Lock()
	defer s.counting.Unlock()
	s.pending -= bytes
	s.client.holds(int(s.pending + s.more))
}

func nfsJoin(c *portClient, export nfsExport) *nfsSession {
	server := &c.e.nfs
	server.mu.Lock()
	defer server.mu.Unlock()
	open := server.open[c.target.id]
	if open == nil {
		open = &nfsOpen{pending: map[int64]nfsPending{}}
		_, _ = rand.Read(open.verifier[:]) // never fails
		if server.open == nil {
			server.open = map[string]*nfsOpen{}
		}
		server.open[c.target.id] = open
	}
	open.clients++
	return &nfsSession{client: c, ctx: c.ctx, export: export, open: open}
}

func (s *nfsSession) leave() {
	server := &s.client.e.nfs
	server.mu.Lock()
	defer server.mu.Unlock()
	if s.open.clients--; s.open.clients == 0 {
		delete(server.open, s.client.target.id)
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
func (o *nfsOpen) forget(id int64) bool {
	p, held := o.pending[id]
	if held {
		p.by.release(p.cost())
		delete(o.pending, id)
	}
	return held
}

func (o *nfsOpen) lose(id int64) {
	if o.forget(id) {
		_, _ = rand.Read(o.verifier[:])
	}
}

// mount gives a client that names a path of the export the handle of its
// directory. A client that does not know the secret part costs no transaction.
func (s *nfsSession) mount(path []byte, user nfsUser, out *xdrOut, signIn func()) {
	known := min(len(path), len(s.export.path))
	if subtle.ConstantTimeCompare(path[:known], []byte(s.export.path)) != 1 {
		out.u32(uint32(nfsAccess))
		return
	}
	var root *nfsFile
	err := s.export.run(s, user, func(t *nfsTx) (err error) {
		root, err = t.root(string(path[known:]))
		return err
	})
	switch status := nfsStatusOf(err); status {
	case 0:
		signIn()
		out.u32(0)
		out.bytes(nfsHandle(s.export.secret, root.id))
		out.u32(1, 1) // AUTH_SYS
	case nfsNoEntry, nfsAccess, nfsIO, nfsNotDirectory, nfsInvalid, nfsNameTooLong: // the same numbers in both protocols
		out.u32(uint32(status))
	default:
		out.u32(uint32(nfsServerFault))
	}
}
