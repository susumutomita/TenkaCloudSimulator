package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// lateObjects are those of one transaction. What it does with a file is in the
// last part of its key.
type lateObjects struct {
	TransferObjects
	c      *portClient
	asked  int
	broken map[string]bool
}

// once is the error of the first time.
func (o *lateObjects) once(what string) error {
	if o.broken[what] {
		return nil
	}
	o.broken[what] = true
	return errors.New("broken " + what)
}

func (o *lateObjects) Head(_, key string) (TransferEntry, error) {
	o.asked++
	switch path.Base(key) {
	case "hidden": // takes all the time
		o.c.until = time.Time{}
		return TransferEntry{}, ErrTransferDenied
	case "late": // takes all the time after another file
		if o.asked == 1 {
			break
		}
		fallthrough
	case "slow":
		o.c.until = time.Time{}
		return TransferEntry{}, errors.New("interrupted")
	case "broken":
		return TransferEntry{}, o.once("file")
	}
	return TransferEntry{}, nil
}

func (o *lateObjects) List(_, _, _ string, most int) ([]TransferEntry, string, error) {
	if most == sftpMaxNames { // else it is asked whether there is any
		if err := o.once("list"); err != nil {
			return nil, "", err
		}
	}
	return []TransferEntry{{Name: "3"}, {Name: "own"}}, "", nil
}

func (*lateObjects) Writable(string, string) (bool, error) { return false, nil }

func TestTransferSFTPSessionEndsAtItsLimits(t *testing.T) {
	h := newHarness(t, transferFamily)
	server, key := h.tfServer(map[string]any{}), transferKey(t, "ssh-ed25519")
	file := func(entry, key string) any {
		return map[string]any{"Entry": entry, "Target": "/files/" + key, "Type": "FILE"}
	}
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "kate", "Role": transferRole, "SshPublicKeyBody": key, "HomeDirectoryType": "LOGICAL",
		"HomeDirectoryMappings": []any{map[string]any{"Entry": "/", "Target": "/files"}, file("/d/1", "hidden"), file("/d/2", "hidden"), file("/d/3", "late"), file("/d/4", "late"), file("/d/5", "broken"),
			file("/hidden/3", "hidden"), file("/slow/1", "slow")}}), 200, "")
	row, err := findARN(h.db, "transfer", "arn:aws:transfer:us-east-1:000000000000:server/"+server)
	if err != nil {
		t.Fatal(err)
	}
	ports, err := NewLocalPorts()
	if err != nil {
		t.Fatal(err)
	}
	c, transactions, broken := &portClient{e: h.engine, turn: make(chan struct{}, 1), ctx: context.Background()}, 0, map[string]bool{}
	h.engine.cfg.Ports = ports
	h.engine.cfg.TransferObjects = func(context.Context, *sql.Tx, TransferUser) (TransferObjects, error) {
		transactions++
		return &lateObjects{c: c, broken: broken}, nil
	}
	s := &sftpSession{c: c, login: sftpLogin{server: row, user: "kate", blob: strings.Fields(key)[1]}, memory: &sftpMemory{c: c}, files: map[string]*sftpFile{}}
	if err := s.memory.keep(sftpSessionBytes); err != nil {
		t.Fatal(err)
	}
	refused := func(err error, message string) {
		t.Helper()
		if refusal := (*TransferRefusal)(nil); !errors.As(err, &refusal) || !strings.Contains(refusal.Message, message) {
			t.Fatalf("%v is no refusal with %q", err, message)
		}
	}
	open := func() string {
		t.Helper()
		if _, err := s.open(sftpOpen{Name: "/d/3", Flags: 2 | 8 | 16}); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(s.next)
	}

	// A listing leaves the store whenever its time is over, and goes on there.
	// A file that takes all of it alone fails, and so does the store, without
	// the loss of a name. A mapping hides the object of its name.
	for i, directory := range []struct {
		path    string
		answers []string
	}{{"/d", []string{"3 in 3", "broken file", "4 5 in 1", "broken list", "own in 1", "End of file"}}, {"/hidden", []string{"own in 2"}}, {"/slow", []string{"The request took longer"}}} {
		if _, err := s.openDirectory(sftpPath{directory.path}); err != nil {
			t.Fatal(err)
		}
		for _, want := range directory.answers {
			transactions = 0
			reply, err := s.readDirectory(sftpHandle{fmt.Sprint(i + 1)})
			got := fmt.Sprint(err)
			if err == nil {
				got = ""
				for rest := reply.body.(sftpNames).Entries; len(rest) > 0; {
					var entry struct {
						Name, Long string
						Attributes [24]byte
						Rest       []byte `ssh:"rest"`
					}
					if err := ssh.Unmarshal(rest, &entry); err != nil {
						t.Fatal(err)
					}
					got, rest = got+entry.Name+" ", entry.Rest
				}
				got += fmt.Sprintf("in %d", transactions)
			}
			if !strings.HasPrefix(got, want) {
				t.Fatalf("%s lists %q, want %q", directory.path, got, want)
			}
		}
	}

	// The session of a client that left ends.
	left, cancel := context.WithCancel(c.ctx)
	cancel()
	c.ctx = left
	if _, err := s.answer(17, ssh.Marshal(struct {
		ID   uint32
		Path string
	}{1, "/slow/1"})); err == nil {
		t.Fatal("a client that left is still served")
	}
	c.ctx = context.Background()

	apart := open()
	for i := range uint64(sftpMaxGaps + 1) {
		_, err = s.write(sftpWrite{Handle: apart, Offset: 2 * i, Data: []byte{1}})
	}
	refused(err, "out of order")
	full := open()
	held := ports.held
	ports.held = portMaxHeld
	_, err = s.write(sftpWrite{Handle: full, Data: []byte{1}})
	refused(err, "128 MiB")
	_, err = s.openDirectory(sftpPath{"/d"})
	refused(err, "128 MiB")
	ports.held = held
	_, err = s.close(sftpHandle{full})
	refused(err, "128 MiB")
	for len(s.files) < sftpMaxOpen {
		open()
	}
	_, err = s.openDirectory(sftpPath{"/d"})
	refused(err, "at most 64")
	for handle := range s.files {
		s.forget(handle)
	}
	if s.memory.kept != sftpSessionBytes {
		t.Fatalf("%d bytes are kept for nothing", s.memory.kept-sftpSessionBytes)
	}

	// Nobody signs in to a server that demands a password.
	expect(t, h.tf("UpdateServer", map[string]any{"ServerId": server, "IdentityProviderDetails": map[string]any{"SftpAuthenticationMethods": "PASSWORD"}}), 200, "")
	if targets, err := transferPorts(h.engine, nil); err != nil || len(targets) != 0 {
		t.Fatalf("ports %v: %v", targets, err)
	}
	if _, err := s.stat(sftpPath{"/"}); !errors.Is(err, errPortGone) {
		t.Fatalf("a login outlived its server: %v", err)
	}
}
