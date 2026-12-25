package python

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"iter"
	"maps"
	"math"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/tetratelabs/wazero/experimental/sys"
	wasisys "github.com/tetratelabs/wazero/sys"
)

const (
	maxFilesEntries = 2000
	maxFilesPath    = 1024 // bytes of a path below the directory
	// entryBytes is what an entry counts besides its name and its data.
	entryBytes = 128
)

var (
	// ErrFilesFull reports a file for which a directory in memory has no room.
	ErrFilesFull = errors.New("the directory in memory has no room for the file")
	// ErrFilesName reports a path that a file cannot have.
	ErrFilesName = errors.New("the path is not one that a file in the directory can have")
)

// Files is a directory in memory that guest code can read and write. Nothing of
// it is on the host. One run at a time may use it, and what the run leaves is
// there for the next one.
type Files struct {
	sys.UnimplementedFS
	root        *entry
	limit, used int64
	inodes      uint64 // given so far
	entries     int
	readOnly    bool
}

// entry is a file or, with children, a directory.
type entry struct {
	children map[string]*entry
	data     []byte
	inode    uint64
	modified int64 // nanoseconds
	written  bool  // by the guest
	linked   bool  // from a directory
	opened   int   // times
}

// NewFiles returns an empty directory that holds at most limit bytes.
func NewFiles(limit int64) *Files {
	f := &Files{limit: limit}
	f.root = f.newEntry(true)
	f.root.linked = true
	return f
}

// Protect refuses every change from now on, as a read-only mount does.
func (f *Files) Protect() { f.readOnly = true }

// Put writes a file and the directories above it. The guest did not write it.
func (f *Files) Put(name string, data []byte) error {
	if name == "." || !fs.ValidPath(name) || strings.ContainsRune(name, 0) || len(name) > maxFilesPath {
		return ErrFilesName
	}
	for i, c := range name {
		if c == '/' {
			if errno := f.Mkdir(name[:i], 0); errno != 0 && errno != sys.EEXIST {
				return putError(errno)
			}
		}
	}
	file, errno := f.OpenFile(name, sys.O_WRONLY|sys.O_CREAT|sys.O_TRUNC, 0)
	if errno == 0 {
		_, errno = file.Write(data)
		file.(*opened).entry.written = false
		file.Close()
	}
	return putError(errno)
}

func putError(errno sys.Errno) error {
	switch errno {
	case 0:
		return nil
	case errnoFull:
		return ErrFilesFull
	}
	return ErrFilesName
}

// Get returns the content of a file.
func (f *Files) Get(name string) ([]byte, bool) {
	e, errno := f.find(name)
	if errno != 0 || e.children != nil {
		return nil, false
	}
	return e.data, true
}

// File is a file that All returns. Written says that the guest wrote it.
type File struct {
	Data    []byte
	Written bool
}

// All returns the files with their paths, in the order of the names.
func (f *Files) All() iter.Seq2[string, File] {
	return func(yield func(string, File) bool) { f.root.walk("", yield) }
}

func (e *entry) walk(prefix string, yield func(string, File) bool) bool {
	for _, name := range slices.Sorted(maps.Keys(e.children)) {
		child := e.children[name]
		if child.children != nil {
			if !child.walk(prefix+name+"/", yield) {
				return false
			}
		} else if !yield(prefix+name, File{child.data, child.written}) {
			return false
		}
	}
	return true
}

// errnoFull is what the guest sees when there is no room. WASI of this runtime
// has no ENOSPC.
const errnoFull = sys.EIO

func (f *Files) newEntry(directory bool) *entry {
	f.inodes++
	e := &entry{inode: f.inodes, modified: time.Now().UnixNano()}
	if directory {
		e.children = map[string]*entry{}
	}
	return e
}

// clean is a path of the runtime without the slashes around it. The root is empty.
func clean(name string) string {
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}

func (f *Files) find(name string) (*entry, sys.Errno) {
	if len(name) > maxFilesPath+2 {
		return nil, sys.ENAMETOOLONG
	}
	e := f.root
	for part := range strings.SplitSeq(clean(name), "/") {
		if part == "" {
			break // the root
		}
		if e.children == nil {
			return nil, sys.ENOTDIR
		}
		if e = e.children[part]; e == nil {
			return nil, sys.ENOENT
		}
	}
	return e, 0
}

// parent returns the directory that has, or would have, the entry of a path.
func (f *Files) parent(name string) (*entry, string, sys.Errno) {
	directory, last := path.Split(clean(name))
	if last == "" || strings.ContainsRune(last, 0) {
		return nil, "", sys.EINVAL
	}
	e, errno := f.find(directory)
	if errno == 0 && e.children == nil {
		errno = sys.ENOTDIR
	}
	return e, last, errno
}

// reserve takes room, or gives it back when it is negative.
func (f *Files) reserve(size int64) sys.Errno {
	if size > f.limit-f.used {
		return errnoFull
	}
	f.used += size
	return 0
}

func (f *Files) link(directory *entry, name string, e *entry) sys.Errno {
	if f.entries == maxFilesEntries {
		return errnoFull
	}
	if errno := f.reserve(entryBytes + int64(len(name))); errno != 0 {
		return errno
	}
	f.entries++
	directory.children[name], e.linked = e, true
	directory.modified = time.Now().UnixNano()
	return 0
}

// unlink takes an entry out of its directory. A file that is open keeps its data.
func (f *Files) unlink(directory *entry, name string) {
	e := directory.children[name]
	delete(directory.children, name)
	directory.modified, e.linked = time.Now().UnixNano(), false
	f.entries--
	f.used -= entryBytes + int64(len(name))
	f.release(e)
}

func (f *Files) release(e *entry) {
	if !e.linked && e.opened == 0 {
		f.used -= int64(len(e.data))
		e.data = nil
	}
}

func (e *entry) stat() wasisys.Stat_t {
	s := wasisys.Stat_t{Ino: e.inode, Mode: 0o644, Nlink: 1, Size: int64(len(e.data)), Atim: e.modified, Mtim: e.modified, Ctim: e.modified}
	if e.children != nil {
		s.Mode = fs.ModeDir | 0o755
	}
	return s
}

// OpenFile implements sys.FS.
func (f *Files) OpenFile(name string, flag sys.Oflag, _ fs.FileMode) (sys.File, sys.Errno) {
	e, errno := f.find(name)
	writes := flag&(sys.O_RDWR|sys.O_WRONLY) != 0
	if f.readOnly {
		if errno == sys.ENOENT && flag&sys.O_CREAT != 0 || errno == 0 && (writes || flag&sys.O_TRUNC != 0) {
			return nil, sys.EROFS
		}
	}
	switch {
	case errno == sys.ENOENT && flag&sys.O_CREAT != 0:
		if len(name) > maxFilesPath {
			return nil, sys.ENAMETOOLONG
		}
		directory, last, errno := f.parent(name)
		if errno != 0 {
			return nil, errno
		}
		e = f.newEntry(false)
		e.written = true
		if errno := f.link(directory, last, e); errno != 0 {
			return nil, errno
		}
	case errno != 0:
		return nil, errno
	case flag&sys.O_CREAT != 0 && flag&sys.O_EXCL != 0:
		return nil, sys.EEXIST
	case e.children != nil && (writes || flag&sys.O_TRUNC != 0):
		return nil, sys.EISDIR
	case e.children == nil && (flag&sys.O_DIRECTORY != 0 || strings.HasSuffix(name, "/")):
		return nil, sys.ENOTDIR
	}
	o := &opened{files: f, entry: e, writes: writes, appends: flag&sys.O_APPEND != 0}
	e.opened++
	if flag&sys.O_TRUNC != 0 {
		o.resize(0)
	}
	return o, 0
}

// Stat implements sys.FS.
func (f *Files) Stat(name string) (wasisys.Stat_t, sys.Errno) {
	e, errno := f.find(name)
	if errno != 0 {
		return wasisys.Stat_t{}, errno
	}
	return e.stat(), 0
}

// Lstat implements sys.FS. There are no symbolic links.
func (f *Files) Lstat(name string) (wasisys.Stat_t, sys.Errno) { return f.Stat(name) }

// Mkdir implements sys.FS.
func (f *Files) Mkdir(name string, _ fs.FileMode) sys.Errno {
	if len(name) > maxFilesPath {
		return sys.ENAMETOOLONG
	}
	if _, errno := f.find(name); errno == 0 {
		return sys.EEXIST
	}
	if f.readOnly {
		return sys.EROFS
	}
	directory, last, errno := f.parent(name)
	if errno != 0 {
		return errno
	}
	return f.link(directory, last, f.newEntry(true))
}

// Rmdir implements sys.FS.
func (f *Files) Rmdir(name string) sys.Errno { return f.remove(name, true) }

// Unlink implements sys.FS.
func (f *Files) Unlink(name string) sys.Errno { return f.remove(name, false) }

func (f *Files) remove(name string, directories bool) sys.Errno {
	e, errno := f.find(name)
	switch {
	case errno != 0:
		return errno
	case f.readOnly:
		return sys.EROFS
	case e.children != nil && !directories:
		return sys.EISDIR
	case e.children == nil && directories:
		return sys.ENOTDIR
	case len(e.children) > 0:
		return sys.ENOTEMPTY
	}
	directory, last, errno := f.parent(name)
	if errno == 0 {
		f.unlink(directory, last)
	}
	return errno
}

// Rename implements sys.FS.
func (f *Files) Rename(from, to string) sys.Errno {
	e, errno := f.find(from)
	if errno != 0 {
		return errno
	}
	if f.readOnly {
		return sys.EROFS
	}
	if len(to) > maxFilesPath {
		return sys.ENAMETOOLONG
	}
	source, old, errno := f.parent(from)
	if errno != 0 {
		return errno
	}
	target, name, errno := f.parent(to)
	if errno != 0 {
		return errno
	}
	if e.children != nil && strings.HasPrefix(clean(to)+"/", clean(from)+"/") && clean(to) != clean(from) {
		return sys.EINVAL // a directory below itself
	}
	there := target.children[name]
	switch {
	case there == e:
		return 0
	case there == nil:
	case there.children != nil && e.children == nil:
		return sys.EISDIR
	case there.children == nil && e.children != nil:
		return sys.ENOTDIR
	case len(there.children) > 0:
		return sys.ENOTEMPTY
	}
	if errno := f.reserve(int64(len(name) - len(old))); errno != 0 {
		return errno
	}
	if there != nil {
		f.unlink(target, name)
	}
	delete(source.children, old)
	target.children[name] = e
	source.modified = time.Now().UnixNano()
	target.modified = source.modified
	e.markWritten()
	return 0
}

// markWritten notes that the files below have a path that the guest gave them.
func (e *entry) markWritten() {
	e.written = e.children == nil
	for _, child := range e.children {
		child.markWritten()
	}
}

// Utimens implements sys.FS.
func (f *Files) Utimens(name string, _, modified int64) sys.Errno {
	e, errno := f.find(name)
	if errno == 0 && f.readOnly {
		return sys.EROFS
	}
	if errno == 0 && modified != sys.UTIME_OMIT {
		e.modified = modified
	}
	return errno
}

// Chmod implements sys.FS. Everything can be read and written.
func (f *Files) Chmod(name string, _ fs.FileMode) sys.Errno {
	_, errno := f.find(name)
	return errno
}

// opened is an open file or directory.
type opened struct {
	sys.UnimplementedFile
	files           *Files
	entry           *entry
	writes, appends bool
	closed          bool
	offset          int64
	list            []sys.Dirent // what Readdir has not returned yet
	listed          bool
}

func (o *opened) Dev() (uint64, sys.Errno)          { return 0, 0 }
func (o *opened) Ino() (wasisys.Inode, sys.Errno)   { return o.entry.inode, 0 }
func (o *opened) IsDir() (bool, sys.Errno)          { return o.entry.children != nil, 0 }
func (o *opened) IsAppend() bool                    { return o.appends }
func (o *opened) SetAppend(enable bool) sys.Errno   { o.appends = enable; return 0 }
func (o *opened) Stat() (wasisys.Stat_t, sys.Errno) { return o.entry.stat(), 0 }
func (o *opened) Sync() sys.Errno                   { return 0 }
func (o *opened) Datasync() sys.Errno               { return 0 }
func (o *opened) Truncate(size int64) sys.Errno {
	return o.change(func() sys.Errno { return o.resize(size) })
}
func (o *opened) Utimens(_, modified int64) sys.Errno {
	if o.files.readOnly {
		return sys.EROFS
	}
	if modified != sys.UTIME_OMIT {
		o.entry.modified = modified
	}
	return 0
}

func (o *opened) Close() sys.Errno {
	if !o.closed {
		o.closed = true
		o.entry.opened--
		o.files.release(o.entry)
	}
	return 0
}

func (o *opened) Read(buffer []byte) (int, sys.Errno) {
	n, errno := o.Pread(buffer, o.offset)
	o.offset += int64(n)
	return n, errno
}

func (o *opened) Pread(buffer []byte, offset int64) (int, sys.Errno) {
	switch {
	case o.entry.children != nil:
		return 0, sys.EISDIR
	case offset < 0:
		return 0, sys.EINVAL
	case offset >= int64(len(o.entry.data)):
		return 0, 0
	}
	return copy(buffer, o.entry.data[offset:]), 0
}

// position is an int64 for the runtime. With that name in it, go vet would take
// Seek for a wrong io.Seeker.
type position = int64

// Seek implements sys.File.
func (o *opened) Seek(offset position, whence int) (int64, sys.Errno) {
	switch whence {
	case io.SeekCurrent:
		if offset > 0 && o.offset > math.MaxInt64-offset {
			return 0, sys.EINVAL
		}
		offset += o.offset
	case io.SeekEnd:
		if offset > math.MaxInt64-int64(len(o.entry.data)) {
			return 0, sys.EINVAL
		}
		offset += int64(len(o.entry.data))
	}
	if offset < 0 || o.entry.children != nil && offset != 0 {
		return 0, sys.EINVAL
	}
	o.offset, o.list, o.listed = offset, nil, false
	return offset, 0
}

func (o *opened) Write(data []byte) (int, sys.Errno) {
	at := o.offset
	if o.appends {
		at = int64(len(o.entry.data))
	}
	n, errno := o.Pwrite(data, at)
	if errno == 0 {
		o.offset = at + int64(n)
	}
	return n, errno
}

func (o *opened) Pwrite(data []byte, offset int64) (int, sys.Errno) {
	errno := o.change(func() sys.Errno {
		if offset < 0 || offset > math.MaxInt64-int64(len(data)) {
			return sys.EINVAL
		}
		if end := offset + int64(len(data)); end > int64(len(o.entry.data)) {
			if errno := o.resize(end); errno != 0 {
				return errno
			}
		}
		copy(o.entry.data[offset:], data)
		return 0
	})
	if errno != 0 {
		return 0, errno
	}
	return len(data), 0
}

// change makes a change of the content.
func (o *opened) change(work func() sys.Errno) sys.Errno {
	if o.entry.children != nil {
		return sys.EISDIR
	}
	if !o.writes {
		return sys.EBADF
	}
	errno := work()
	if errno == 0 {
		o.entry.written, o.entry.modified = true, time.Now().UnixNano()
	}
	return errno
}

// resize cuts the content or adds zeros, after it has found room for them.
func (o *opened) resize(size int64) sys.Errno {
	if size < 0 {
		return sys.EINVAL
	}
	was := int64(len(o.entry.data))
	if errno := o.files.reserve(size - was); errno != 0 {
		return errno
	}
	if size > was {
		o.entry.data = append(o.entry.data, make([]byte, size-was)...)
	} else {
		o.entry.data = bytes.Clone(o.entry.data[:size]) // which lets go of the rest
	}
	return 0
}

// Readdir implements sys.File.
func (o *opened) Readdir(n int) ([]sys.Dirent, sys.Errno) {
	if o.entry.children == nil {
		return nil, sys.ENOTDIR
	}
	if !o.listed {
		o.listed = true
		for _, name := range slices.Sorted(maps.Keys(o.entry.children)) {
			child := o.entry.children[name]
			o.list = append(o.list, sys.Dirent{Name: name, Ino: child.inode, Type: child.stat().Mode.Type()})
		}
	}
	if n <= 0 || n > len(o.list) {
		n = len(o.list)
	}
	next := o.list[:n:n]
	o.list = o.list[n:]
	return next, 0
}
