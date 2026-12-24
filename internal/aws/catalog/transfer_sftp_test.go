package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// lateObjects takes all the time that a transaction has for every file.
type lateObjects struct {
	TransferObjects
	c *portClient
}

func (o lateObjects) Head(_, key string) (TransferEntry, error) {
	o.c.until = time.Time{}
	switch key {
	case "hidden":
		return TransferEntry{}, ErrTransferDenied
	case "slow":
		return TransferEntry{}, errors.New("interrupted")
	}
	return TransferEntry{}, nil
}

func (lateObjects) Writable(string, string) (bool, error) { return false, nil }

func TestTransferSFTPSessionEndsAtItsLimits(t *testing.T) {
	h := newHarness(t, transferFamily)
	server, key := h.tfServer(map[string]any{}), transferKey(t, "ssh-ed25519")
	file := func(entry, key string) any {
		return map[string]any{"Entry": entry, "Target": "/files/" + key, "Type": "FILE"}
	}
	expect(t, h.tf("CreateUser", map[string]any{"ServerId": server, "UserName": "kate", "Role": transferRole, "SshPublicKeyBody": key, "HomeDirectoryType": "LOGICAL",
		"HomeDirectoryMappings": []any{file("/d/1", "hidden"), file("/d/2", "hidden"), file("/d/3", "seen"), file("/slow", "slow")}}), 200, "")
	row, err := findARN(h.db, "transfer", "arn:aws:transfer:us-east-1:000000000000:server/"+server)
	if err != nil {
		t.Fatal(err)
	}
	ports, err := NewLocalPorts()
	if err != nil {
		t.Fatal(err)
	}
	c, transactions := &portClient{e: h.engine, turn: make(chan struct{}, 1), ctx: context.Background()}, 0
	h.engine.cfg.Ports = ports
	h.engine.cfg.TransferObjects = func(context.Context, *sql.Tx, TransferUser) (TransferObjects, error) {
		transactions++
		return lateObjects{c: c}, nil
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
	if _, err := s.openDirectory(sftpPath{"/d"}); err != nil {
		t.Fatal(err)
	}
	transactions = 0
	reply, err := s.readDirectory(sftpHandle{"1"})
	if err != nil || reply.body.(sftpNames).Count != 1 || transactions != 3 {
		t.Fatalf("listed %v in %d transactions: %v", reply, transactions, err)
	}
	_, err = s.readDirectory(sftpHandle{"1"})
	refused(err, "End of file")
	_, err = s.stat(sftpPath{"/slow"})
	refused(err, "longer than")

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
