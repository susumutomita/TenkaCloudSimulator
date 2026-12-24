package catalog

import (
	"bufio"
	"cmp"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// SFTP version 3 over the S3 objects of a Transfer Family user.
// https://datatracker.ietf.org/doc/html/draft-ietf-secsh-filexfer-02
// https://docs.aws.amazon.com/transfer/latest/userguide/transfer-file.html

const (
	// Simulator limits.
	sftpMaxPacket = 256 << 10 // what OpenSSH sends and accepts
	sftpMaxRead   = 255 << 10 // bytes of one answer to a read
	sftpMaxPath   = 4 << 10
	sftpMaxOpen   = 64   // files and directories open in one session
	sftpMaxNames  = 100  // names in one answer to a directory read
	sftpMaxGaps   = 1000 // parts of a file that arrive apart from each other

	// sftpSessionBytes is what a session may keep besides its files: the window
	// of its SSH channel, which the library fixes, a request and an answer.
	sftpSessionBytes = 2<<20 + 2*sftpMaxPacket
	// sftpFileBytes is what an open file or directory may keep besides its data:
	// its path and key, where a listing goes on, and the parts of a file.
	sftpFileBytes = 32 << 10
)

// sftpMemory counts what the sessions of one connection keep in memory. A file
// that is read is kept from its open to its close, and one that is written until
// the close stores it.
type sftpMemory struct {
	c    *portClient
	mu   sync.Mutex
	kept int
}

func (m *sftpMemory) keep(more int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.c.holds(m.kept + more) {
		return TransferFailure("The simulator keeps at most 128 MiB for all clients of its ports together. Close a file and try again.")
	}
	m.kept += more
	return nil
}

func (m *sftpMemory) free(bytes int) { _ = m.keep(-bytes) }

// transferHome is a user with the directories it starts from and is kept in.
type transferHome struct {
	TransferUser
	mappings  []transferMapping // of a LOGICAL home directory
	noSetstat bool              // ProtocolDetails.SetStatOption is ENABLE_NO_OP
}

type transferMapping struct {
	entry, bucket, key string // neither path has a last slash
	file               bool
}

// transferPlace is where a path leads.
type transferPlace struct {
	name string // the absolute path, as the client sees it
	// Without a bucket it is a directory that only lists others.
	bucket, key string
	root        bool // a directory whether or not an object has its prefix
	file        bool // a mapping of the type FILE
}

var transferUserName = regexp.MustCompile(`(?i)\$\{transfer:UserName\}`)

func transferHomeOf(server, user row) *transferHome {
	details, _ := server.Document["ProtocolDetails"].(map[string]any)
	home := &transferHome{noSetstat: details["SetStatOption"] == "ENABLE_NO_OP", TransferUser: TransferUser{Server: server.ID, Name: user.ID, Role: dataText(user.Document["Role"]), Policy: dataText(user.Document["Policy"]),
		HomeDirectory: path.Clean("/" + dataText(user.Document["HomeDirectory"])), Logical: user.Document["HomeDirectoryType"] == "LOGICAL"}}
	mappings, _ := user.Document["HomeDirectoryMappings"].([]any)
	for _, item := range mappings {
		mapping, _ := item.(map[string]any)
		target := transferUserName.ReplaceAllLiteralString(dataText(mapping["Target"]), user.ID)
		bucket, key, _ := strings.Cut(strings.Trim(target, "/"), "/")
		home.mappings = append(home.mappings, transferMapping{entry: strings.TrimSuffix(path.Clean("/"+dataText(mapping["Entry"])), "/"), bucket: bucket, key: key, file: mapping["Type"] == "FILE"})
	}
	return home
}

// absolute returns the path that a client names, which "..", "." and the home
// directory have no part in any more. It never leads above the root.
func (h *transferHome) absolute(name string) (string, error) {
	if len(name) > sftpMaxPath || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return "", TransferFailure("A path is at most 4096 bytes of UTF-8 text.")
	}
	if !strings.HasPrefix(name, "/") {
		name = h.HomeDirectory + "/" + name
	}
	return path.Clean(name), nil
}

// place finds where a path leads. Of the mappings of a LOGICAL home directory
// the longest decides, and nothing exists outside of them.
func (h *transferHome) place(name string) (transferPlace, error) {
	name, err := h.absolute(name)
	if err != nil {
		return transferPlace{}, err
	}
	place := transferPlace{name: name}
	inside := strings.TrimSuffix(name, "/") + "/"
	if !h.Logical {
		place.bucket, place.key, _ = strings.Cut(name[1:], "/")
		place.root = name == "/" || name == h.HomeDirectory
		return place, nil
	}
	found, depth, rest := transferMapping{}, -1, ""
	for _, mapping := range h.mappings {
		if below, ok := strings.CutPrefix(inside, mapping.entry+"/"); ok && len(mapping.entry) > depth {
			found, depth, rest = mapping, len(mapping.entry), strings.TrimSuffix(below, "/")
		}
		place.root = place.root || strings.HasPrefix(mapping.entry, inside)
	}
	if found.bucket == "" || found.file && rest != "" {
		if place.root || name == "/" {
			place.root = true
			return place, nil
		}
		return place, ErrTransferMissing
	}
	place.bucket, place.key, place.file = found.bucket, strings.Trim(found.key+"/"+rest, "/"), found.file
	place.root = place.root || rest == "" && !found.file
	return place, nil
}

// mounted returns the names in a directory that lead to a mapping, in order.
func (h *transferHome) mounted(directory string) []string {
	names := map[string]bool{}
	if h.Logical {
		for _, mapping := range h.mappings {
			if below, ok := strings.CutPrefix(mapping.entry, strings.TrimSuffix(directory, "/")+"/"); ok {
				name, _, _ := strings.Cut(below, "/")
				names[name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(names))
}

func (p transferPlace) entry(objects TransferObjects) (TransferEntry, error) {
	if p.root {
		return TransferEntry{Name: path.Base(p.name), Directory: true}, nil
	}
	if p.key == "" {
		return objects.Directory(p.bucket, "")
	}
	entry, err := objects.Head(p.bucket, p.key)
	if err == nil || p.file {
		return entry, err
	}
	directory, other := objects.Directory(p.bucket, p.key)
	if other == nil {
		return directory, nil
	}
	if errors.Is(err, ErrTransferMissing) {
		err = other
	}
	return entry, err
}

// object requires that the path can name a file.
func (p transferPlace) object() error {
	if p.root || p.key == "" {
		return TransferFailure("This path is a directory.")
	}
	return nil
}

// sftpFile is an open file or directory.
type sftpFile struct {
	place    transferPlace
	mode     byte   // 'r', 'w' or 'd'
	data     []byte // of a file
	modified time.Time
	fresh    bool       // the file must not exist when it is stored
	lost     error      // why a part could not be taken
	written  []sftpSpan // of data, apart from each other
	after    string     // the last name in a directory that leads to a mapping and was listed
	cursor   string     // where the objects of a directory go on
	listed   bool       // all of them were
	kept     int        // bytes that count until this is forgotten
}

func (f *sftpFile) keep(memory *sftpMemory, bytes int) error {
	if err := memory.keep(bytes); err != nil {
		return err
	}
	f.kept += bytes
	return nil
}

type sftpSpan struct{ from, to int }

// put stores a part of the file where it belongs, in whatever order parts come.
func (f *sftpFile) put(memory *sftpMemory, offset uint64, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	if offset > core.MaxObjectBytes || int(offset)+len(data) > core.MaxObjectBytes {
		return TransferFailure("A file is larger than the simulator's limit of 8 MiB for an S3 object.")
	}
	span := sftpSpan{int(offset), int(offset) + len(data)}
	if more := span.to - len(f.data); more > 0 {
		if err := f.keep(memory, more); err != nil {
			return err
		}
		f.data = append(f.data, make([]byte, more)...)
	}
	copy(f.data[span.from:], data)
	apart := f.written[:0]
	for _, other := range f.written {
		if other.to < span.from || other.from > span.to {
			apart = append(apart, other)
			continue
		}
		span = sftpSpan{min(span.from, other.from), max(span.to, other.to)}
	}
	if f.written = append(apart, span); len(f.written) > sftpMaxGaps {
		return TransferFailure("The parts of the file arrive too far out of order.")
	}
	return nil
}

// sftpSession is one SFTP subsystem of a connection. It answers one request
// after the other.
type sftpSession struct {
	c      *portClient
	login  sftpLogin
	memory *sftpMemory
	files  map[string]*sftpFile
	next   int
}

// serve answers until the client leaves, which is no error. What is still open
// then is forgotten: a file is stored by its close only.
func (s *sftpSession) serve(channel io.ReadWriter) error {
	defer func() {
		for handle := range s.files {
			s.forget(handle)
		}
	}()
	in := bufio.NewReaderSize(channel, 32<<10)
	for started := false; ; {
		var head [4]byte
		if _, err := io.ReadFull(in, head[:]); err != nil {
			return nil
		}
		size := binary.BigEndian.Uint32(head[:])
		if size == 0 || size > sftpMaxPacket {
			return nil
		}
		packet := make([]byte, size)
		if _, err := io.ReadFull(in, packet); err != nil {
			return nil
		}
		answer, ended := sftpVersion, error(nil)
		if started {
			answer, ended = s.answer(packet[0], packet[1:])
		} else if packet[0] != sftpInit {
			return nil
		}
		started = true
		if answer == nil {
			return nil // a request without a number has no answer
		}
		if _, err := channel.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(answer))), answer...)); err != nil || ended != nil {
			return ended
		}
	}
}

const sftpInit = 1

var sftpVersion = []byte{2, 0, 0, 0, 3} // no extension is offered

// answer runs one request. An error means that the login ended.
func (s *sftpSession) answer(kind byte, body []byte) ([]byte, error) {
	var request struct {
		ID   uint32
		Rest []byte `ssh:"rest"`
	}
	if ssh.Unmarshal(body, &request) != nil {
		return nil, nil
	}
	handle := sftpRequests[kind]
	if handle == nil {
		handle = func(*sftpSession, []byte) (*sftpReply, error) {
			return nil, &TransferRefusal{sftpUnsupported, "AWS Transfer Family does not support this request for Amazon S3."}
		}
	}
	reply, err := handle(s, request.Rest)
	if err != nil || reply == nil {
		var refused *TransferRefusal
		ended := errors.Is(err, errPortGone) || errors.Is(err, errPortSignIn) || err != nil && s.c.ctx.Err() != nil
		switch {
		case err == nil:
			refused = &TransferRefusal{Message: "Success"}
		case ended:
			refused = ErrTransferDenied
		case !errors.As(err, &refused):
			log.Printf("local sftp port of %s: %v", s.c.target.resource, err)
			refused = TransferFailure("The simulator could not complete the request.")
		}
		reply = &sftpReply{101, struct {
			Code              uint32
			Message, Language string
		}{refused.Code, refused.Message, "en"}}
		if !ended {
			err = nil
		}
	}
	return append(binary.BigEndian.AppendUint32([]byte{reply.kind}, request.ID), ssh.Marshal(reply.body)...), err
}

// sftpReply is a type and, after the number of the request, a structure in the
// encoding that SSH and SFTP share.
type sftpReply struct {
	kind byte
	body any
}

type sftpNames struct {
	Count   uint32
	Entries []byte `ssh:"rest"`
}

// sftpAttributes are the size, the permissions and the times of a file.
type sftpAttributes struct {
	Flags                   uint32
	Size                    uint64
	Permissions, Read, Time uint32
}

var errSFTPEnd = &TransferRefusal{sftpEOF, "End of file"}

// attributes describes an entry. S3 knows neither an owner nor permissions.
func (e TransferEntry) attributes() sftpAttributes {
	a := sftpAttributes{Flags: 1 | 4 | 8, Permissions: 0o100644, Size: uint64(e.Size)}
	if e.Directory {
		a.Permissions, a.Size = 0o040755, 0
	}
	if !e.Modified.IsZero() {
		a.Time = uint32(e.Modified.Unix())
	}
	a.Read = a.Time
	return a
}

func (n *sftpNames) add(name, long string, attributes any) {
	n.Count++
	n.Entries = append(n.Entries, ssh.Marshal(struct{ Name, Long string }{name, long})...)
	n.Entries = append(n.Entries, ssh.Marshal(attributes)...)
}

// list adds an entry of a directory with the line that ls -l shows.
func (n *sftpNames) list(e TransferEntry) {
	a := e.attributes()
	mode, at, layout := fs.FileMode(0o644), time.Unix(int64(a.Time), 0).UTC(), "Jan _2  2006"
	if e.Directory {
		mode = fs.ModeDir | 0o755
	}
	if time.Since(at) < 180*24*time.Hour {
		layout = "Jan _2 15:04"
	}
	n.add(e.Name, fmt.Sprintf("%s   1 -        -        %8d %s %s", mode, a.Size, at.Format(layout), e.Name), a)
}

// sftpRequests has the requests that AWS supports for Amazon S3.
var sftpRequests = map[byte]func(*sftpSession, []byte) (*sftpReply, error){
	3:  sftpRequest((*sftpSession).open),
	4:  sftpRequest((*sftpSession).close),
	5:  sftpRequest((*sftpSession).read),
	6:  sftpRequest((*sftpSession).write),
	7:  sftpRequest((*sftpSession).stat), // S3 has no links to follow
	8:  sftpRequest((*sftpSession).statOpen),
	9:  sftpRequest((*sftpSession).setStat),
	10: sftpRequest((*sftpSession).setStat),
	11: sftpRequest((*sftpSession).openDirectory),
	12: sftpRequest((*sftpSession).readDirectory),
	13: sftpRequest((*sftpSession).remove),
	14: sftpRequest((*sftpSession).makeDirectory),
	15: sftpRequest((*sftpSession).removeDirectory),
	16: sftpRequest((*sftpSession).realPath),
	17: sftpRequest((*sftpSession).stat),
	18: sftpRequest((*sftpSession).rename),
}

type (
	sftpPath   struct{ Name string }
	sftpHandle struct{ Handle string }
	sftpNew    struct {
		Name       string
		Attributes []byte `ssh:"rest"` // S3 keeps none
	}
	sftpOpen struct {
		Name       string
		Flags      uint32
		Attributes []byte `ssh:"rest"`
	}
	sftpRead struct {
		Handle string
		Offset uint64
		Length uint32
	}
	sftpWrite struct {
		Handle string
		Offset uint64
		Data   []byte
	}
	sftpRename struct{ From, To string }
)

// sftpRequest decodes the body of a request for the method that serves it.
func sftpRequest[T any](serve func(*sftpSession, T) (*sftpReply, error)) func(*sftpSession, []byte) (*sftpReply, error) {
	return func(s *sftpSession, body []byte) (*sftpReply, error) {
		var request T
		if ssh.Unmarshal(body, &request) != nil {
			return nil, &TransferRefusal{sftpBadMessage, "The request is malformed."}
		}
		return serve(s, request)
	}
}

// sftpTarget is where a path of the user leads, within one transaction.
type sftpTarget struct {
	transferPlace
	home    *transferHome
	objects TransferObjects
}

func (s *sftpSession) on(name string, operation func(sftpTarget) error) error {
	return s.login.as(s.c, func(tx *sql.Tx, home *transferHome) error {
		place, err := home.place(name)
		if err != nil {
			return err
		}
		// No statement outlasts the time of the transaction or the connection.
		ctx, cancel := context.WithDeadline(s.c.ctx, s.c.until)
		defer cancel()
		objects, err := s.c.e.cfg.TransferObjects(ctx, tx, home.TransferUser)
		if err != nil {
			return err
		}
		err = operation(sftpTarget{place, home, objects})
		if refused := (*TransferRefusal)(nil); err != nil && !errors.As(err, &refused) && s.c.spent() {
			return TransferFailure("The request took longer than the simulator allows. Nothing was changed.")
		}
		return err
	})
}

// still is on for an open file, which has to be where it was.
func (s *sftpSession) still(f *sftpFile, operation func(sftpTarget) error) error {
	return s.on(f.place.name, func(t sftpTarget) error {
		if t.transferPlace != f.place {
			return TransferFailure("The home directory of this user changed after this was opened.")
		}
		return operation(t)
	})
}

// file returns an open file, after the login was checked as for any other
// request. One that is read must still be allowed to be read, although its data
// is already here. What is written or listed is asked for when that happens.
func (s *sftpSession) file(handle, modes string) (*sftpFile, error) {
	f := s.files[handle]
	var err error
	if f != nil && f.mode == 'r' {
		err = s.still(f, func(t sftpTarget) error { return t.objects.Readable(t.bucket, t.key) })
	} else {
		err = s.login.as(s.c, func(*sql.Tx, *transferHome) error { return nil })
	}
	if err == nil && (f == nil || strings.IndexByte(modes, f.mode) < 0) {
		err = TransferFailure("The handle is not open for this request.")
	}
	return f, err
}

// opens keeps a file or directory open if the path can be opened.
func (s *sftpSession) opens(f *sftpFile, name string, check func(sftpTarget) error) (*sftpReply, error) {
	if len(s.files) >= sftpMaxOpen {
		return nil, TransferFailure("The simulator keeps at most 64 files and directories open in a session.")
	}
	err := f.keep(s.memory, sftpFileBytes)
	if err == nil {
		err = s.on(name, func(t sftpTarget) error {
			f.place = t.transferPlace
			return check(t)
		})
	}
	if err != nil {
		s.memory.free(f.kept)
		return nil, err
	}
	s.next++
	handle := strconv.Itoa(s.next)
	s.files[handle] = f
	return &sftpReply{102, struct{ Handle string }{handle}}, nil
}

func (s *sftpSession) forget(handle string) {
	if f := s.files[handle]; f != nil {
		s.memory.free(f.kept)
		delete(s.files, handle)
	}
}

func (s *sftpSession) open(request sftpOpen) (*sftpReply, error) {
	const reads, writes, appends, creates, truncates, exclusive = 1, 2, 4, 8, 16, 32
	has := func(flag uint32) bool { return request.Flags&flag != 0 }
	partly := &TransferRefusal{sftpUnsupported, "AWS Transfer Family does not support random access writes to S3 objects. Write the whole file."}
	if has(writes) {
		if has(reads) || has(appends) {
			return nil, partly
		}
		f := &sftpFile{mode: 'w', fresh: !has(truncates) || has(exclusive)}
		return s.opens(f, request.Name, func(t sftpTarget) error {
			if err := t.object(); err != nil {
				return err
			}
			exists, err := t.objects.Writable(t.bucket, t.key)
			switch {
			case err != nil:
				return err
			case exists && has(exclusive):
				return TransferFailure("The file exists already.")
			case exists && f.fresh:
				return partly
			case !exists && !has(creates):
				return ErrTransferMissing
			}
			return nil
		})
	}
	if !has(reads) {
		return nil, &TransferRefusal{sftpBadMessage, "A file is opened to be read or written."}
	}
	f := &sftpFile{mode: 'r'}
	return s.opens(f, request.Name, func(t sftpTarget) error {
		if err := t.object(); err != nil {
			return err
		}
		entry, err := t.objects.Head(t.bucket, t.key)
		if err != nil {
			return err
		}
		if err := f.keep(s.memory, int(entry.Size)); err != nil {
			return err
		}
		f.modified = entry.Modified
		f.data, err = t.objects.Read(t.bucket, t.key)
		return err
	})
}

// close stores a written file as one object. A file that lacks a part, or lost
// one to a refused write, is not stored.
func (s *sftpSession) close(request sftpHandle) (*sftpReply, error) {
	defer s.forget(request.Handle)
	f, err := s.file(request.Handle, "rwd")
	if err != nil || f.mode != 'w' {
		return nil, err
	}
	if f.lost != nil {
		return nil, f.lost
	}
	if len(f.data) > 0 && !slices.Equal(f.written, []sftpSpan{{0, len(f.data)}}) {
		return nil, TransferFailure("The file was closed before all its parts arrived. Nothing was stored.")
	}
	return nil, s.still(f, func(t sftpTarget) error { return t.objects.Write(t.bucket, t.key, f.data, f.fresh) })
}

func (s *sftpSession) read(request sftpRead) (*sftpReply, error) {
	f, err := s.file(request.Handle, "r")
	if err != nil {
		return nil, err
	}
	if request.Offset >= uint64(len(f.data)) {
		return nil, errSFTPEnd
	}
	data := f.data[request.Offset:]
	return &sftpReply{103, struct{ Data []byte }{data[:min(len(data), int(request.Length), sftpMaxRead)]}}, nil
}

func (s *sftpSession) write(request sftpWrite) (*sftpReply, error) {
	f, err := s.file(request.Handle, "w")
	if err != nil {
		return nil, err
	}
	if f.lost == nil {
		f.lost = f.put(s.memory, request.Offset, request.Data)
	}
	return nil, f.lost
}

func (s *sftpSession) stat(request sftpPath) (*sftpReply, error) {
	var entry TransferEntry
	err := s.on(request.Name, func(t sftpTarget) (err error) {
		entry, err = t.entry(t.objects)
		return err
	})
	return &sftpReply{105, entry.attributes()}, err
}

func (s *sftpSession) statOpen(request sftpHandle) (*sftpReply, error) {
	f, err := s.file(request.Handle, "rwd")
	if err != nil {
		return nil, err
	}
	entry := TransferEntry{Directory: f.mode == 'd', Size: int64(len(f.data)), Modified: f.modified}
	if f.mode == 'w' {
		entry.Modified = time.Now()
	}
	return &sftpReply{105, entry.attributes()}, nil
}

// setStat ignores the attributes only where the server is configured to.
func (s *sftpSession) setStat(sftpNew) (*sftpReply, error) {
	return nil, s.login.as(s.c, func(_ *sql.Tx, home *transferHome) error {
		if home.noSetstat {
			return nil
		}
		return &TransferRefusal{sftpUnsupported, "Amazon S3 keeps no permissions, owners or times. Set SetStatOption of the server to ENABLE_NO_OP to have them ignored."}
	})
}

func (s *sftpSession) openDirectory(request sftpPath) (*sftpReply, error) {
	f := &sftpFile{mode: 'd'}
	return s.opens(f, request.Name, func(t sftpTarget) error {
		if t.bucket == "" {
			f.listed = true
			if !t.home.Logical {
				return &TransferRefusal{sftpDenied, "The simulator does not list the buckets of the account. Name one."}
			}
			return nil
		}
		// Nothing is listed yet, but whether the user may is known.
		if _, _, err := t.objects.List(t.bucket, t.key, "", 0); err != nil {
			return err
		}
		entry, err := t.entry(t.objects)
		if err == nil && !entry.Directory {
			err = TransferFailure("This path is a file.")
		}
		return err
	})
}

func (s *sftpSession) readDirectory(request sftpHandle) (*sftpReply, error) {
	f, err := s.file(request.Handle, "d")
	if err != nil {
		return nil, err
	}
	names := &sftpNames{}
	// A name that cannot be seen is left out, so one answer can take several
	// transactions. Each goes on where the one before had to end.
	for names.Count == 0 && err == nil {
		before := *f
		// The time of a transaction is over, and it passed a name. One that did
		// not fails, as the next would come no further.
		over := func() bool { return f.after != before.after && s.c.spent() }
		err = s.still(f, func(t sftpTarget) error {
			err := t.list(f, names, over)
			if refused := (*TransferRefusal)(nil); err != nil && !errors.As(err, &refused) && over() {
				return nil // the time ended in a statement
			}
			return err
		})
		if err != nil {
			*f = before // the names of this transaction reach nobody
		}
	}
	return &sftpReply{104, *names}, err
}

// list adds the next names of an open directory, first those that lead to a
// mapping, until it is over.
func (t sftpTarget) list(f *sftpFile, names *sftpNames, over func() bool) error {
	mounted := t.home.mounted(t.name)
	at, listed := slices.BinarySearch(mounted, f.after)
	if listed {
		at++
	}
	for _, name := range mounted[at:] {
		if names.Count == sftpMaxNames || over() {
			return nil
		}
		var entry TransferEntry
		place, err := t.home.place(path.Join(t.name, name))
		if err == nil {
			entry, err = place.entry(t.objects)
		}
		if refused := (*TransferRefusal)(nil); err == nil {
			entry.Name = name
			names.list(entry)
		} else if !errors.As(err, &refused) {
			return err // else a mapping to a file that is not there
		}
		f.after = strings.Clone(name)
	}
	switch {
	case names.Count > 0:
		return nil
	case f.listed:
		return errSFTPEnd
	case over():
		return nil
	}
	entries, cursor, err := t.objects.List(t.bucket, t.key, f.cursor, sftpMaxNames)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if _, hidden := slices.BinarySearch(mounted, entry.Name); !hidden {
			names.list(entry)
		}
	}
	f.cursor, f.listed = cursor, cursor == ""
	return nil
}

func (s *sftpSession) remove(request sftpPath) (*sftpReply, error) {
	return nil, s.on(request.Name, func(t sftpTarget) error {
		if err := t.object(); err != nil {
			return err
		}
		return t.objects.Remove(t.bucket, t.key)
	})
}

func (s *sftpSession) rename(request sftpRename) (*sftpReply, error) {
	return nil, s.on(request.From, func(t sftpTarget) error {
		to, err := t.home.place(request.To)
		if err != nil {
			return err
		}
		if err := cmp.Or(t.object(), to.object()); err != nil {
			return err
		}
		return t.objects.Rename(t.bucket, t.key, to.bucket, to.key)
	})
}

func (s *sftpSession) makeDirectory(request sftpNew) (*sftpReply, error) {
	return nil, s.on(request.Name, func(t sftpTarget) error {
		if t.file || t.object() != nil {
			return TransferFailure("The path exists already.")
		}
		return t.objects.MakeDirectory(t.bucket, t.key)
	})
}

func (s *sftpSession) removeDirectory(request sftpPath) (*sftpReply, error) {
	return nil, s.on(request.Name, func(t sftpTarget) error {
		if t.file || t.object() != nil {
			return &TransferRefusal{sftpDenied, "A mapping, a home directory or a bucket is not removed."}
		}
		return t.objects.RemoveDirectory(t.bucket, t.key)
	})
}

// realPath names a path as the user sees it, whether or not it exists.
func (s *sftpSession) realPath(request sftpPath) (*sftpReply, error) {
	names := &sftpNames{}
	err := s.login.as(s.c, func(_ *sql.Tx, home *transferHome) error {
		name, err := home.absolute(request.Name)
		names.add(name, name, struct{ Flags uint32 }{})
		return err
	})
	return &sftpReply{104, *names}, err
}
