package catalog

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// The SFTP endpoints of AWS Transfer Family servers. A client signs in as a
// service-managed user with the private key of an imported SSH public key and
// nothing else, and works on the local S3 objects that the role, the session
// policy and the home directory of the user leave to it (transfer_files.go).

// transferSchema holds the host key of a server, made when it is first needed.
// No operation returns the private key; it leaves with the server.
const transferSchema = `CREATE TABLE IF NOT EXISTS aws_transfer_host_keys(
 server TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0))`

// sftpMaxSessions is how many SFTP sessions AWS lets one connection carry.
const sftpMaxSessions = 10

// The codes of SFTP version 3 for a request that did not succeed.
const (
	sftpEOF         = 1
	sftpMissing     = 2
	sftpDenied      = 3
	sftpFailure     = 4
	sftpBadMessage  = 5
	sftpUnsupported = 8
)

// TransferRefusal is an SFTP status that says why a request did not succeed.
type TransferRefusal struct {
	Code    uint32
	Message string
}

func (r *TransferRefusal) Error() string { return r.Message }

var (
	ErrTransferMissing = &TransferRefusal{sftpMissing, "No such file or directory"}
	ErrTransferDenied  = &TransferRefusal{sftpDenied, "Permission denied"}
)

// TransferFailure is the refusal of a request for a reason of its own.
func TransferFailure(message string) *TransferRefusal { return &TransferRefusal{sftpFailure, message} }

// TransferUser is the user that an operation on S3 objects acts for.
type TransferUser struct {
	Server, Name, Role, Policy, HomeDirectory string
	Logical                                   bool // the HomeDirectoryType
}

// TransferEntry is a file, or a directory when Size and data are meaningless.
type TransferEntry struct {
	Name      string
	Directory bool
	Size      int64
	Modified  time.Time // zero for a directory without an object of its own
}

// TransferObjects are the local S3 objects of one user in one transaction.
// Every method first asks the role and the session policy of the user, and what
// may not be listed is not said to be missing. A key names a file, or a
// directory without its last slash.
type TransferObjects interface {
	Head(bucket, key string) (TransferEntry, error)
	Read(bucket, key string) ([]byte, error)
	// Readable asks whether the user may read the file, not whether it exists.
	Readable(bucket, key string) error
	// Writable reports whether the file exists.
	Writable(bucket, key string) (bool, error)
	// Write replaces a file, or with fresh only makes a new one.
	Write(bucket, key string, data []byte, fresh bool) error
	Rename(bucket, key, toBucket, toKey string) error
	Remove(bucket, key string) error
	Directory(bucket, key string) (TransferEntry, error)
	// List looks at the next names of a directory from a cursor on. It returns
	// those that are entries and the next cursor, which is empty at the end.
	List(bucket, key, cursor string, most int) ([]TransferEntry, string, error)
	MakeDirectory(bucket, key string) error
	RemoveDirectory(bucket, key string) error
}

// transferListens reports whether the simulator can serve a server. One that
// demands a password cannot be: the simulator stores none.
func transferListens(server map[string]any) bool {
	protocols, _ := server["Protocols"].([]any)
	details, _ := server["IdentityProviderDetails"].(map[string]any)
	method := details["SftpAuthenticationMethods"]
	return method != "PASSWORD" && method != "PUBLIC_KEY_AND_PASSWORD" && slices.Equal(protocols, []any{"SFTP"}) && server["Domain"] == "S3" && server["EndpointType"] == "PUBLIC" && server["IdentityProviderType"] == "SERVICE_MANAGED"
}

func transferPortID(server row) string { return server.ARN + "#" + strconv.FormatInt(server.Seq, 10) }

func transferPorts(e *Engine, _ *binding) ([]portTarget, error) {
	rows, err := listKind(e.store.db, "transfer", "server")
	if err != nil || e.cfg.TransferObjects == nil {
		return nil, err
	}
	var targets []portTarget
	for _, server := range rows {
		if transferListens(server.Document) && server.Document["Stopped"] != true {
			targets = append(targets, portTarget{id: transferPortID(server), protocol: "sftp", region: server.Region, resource: server.ARN, action: "transfer:DescribeServer",
				serve: func(c *portClient) { serveSFTP(c, server) }})
		}
	}
	return targets, nil
}

// transferState is ONLINE exactly while clients can connect.
func (e *Engine) transferState(server row) string {
	_, open := e.cfg.Ports.endpoint(transferPortID(server))
	switch {
	case open && server.Document["Stopped"] == true:
		return "STOPPING"
	case open:
		return "ONLINE"
	}
	return "OFFLINE"
}

// transferServers answers DescribeServer and ListServers with what is true now.
func transferServers(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	servers, _ := out["Servers"].([]any)
	if server, one := out["Server"]; one {
		servers = []any{server}
	}
	for _, item := range servers {
		view, _ := item.(map[string]any)
		server, err := findARN(q.e.store.db, "transfer", dataText(view["Arn"]))
		if errors.Is(err, sql.ErrNoRows) {
			continue // deleted since it was read
		}
		if err != nil {
			return nil, err
		}
		view["State"] = q.e.transferState(server)
		if q.op.Name != "DescribeServer" || !transferListens(server.Document) {
			continue
		}
		err = q.e.owned(server, func(tx *sql.Tx, _ row) error {
			key, err := transferHostKey(tx, server)
			if err == nil {
				view["HostKeyFingerprint"] = ssh.FingerprintSHA256(key.PublicKey())
			}
			return err
		})
		if err != nil && !errors.Is(err, errPortGone) {
			return nil, err
		}
	}
	return out, nil
}

// transferSwitch serves StartServer and StopServer. The port follows within a
// second, and a stopped server accepts no operation from then on.
func transferSwitch(q *request) (map[string]any, error) {
	id, _ := q.input["ServerId"].(string)
	if err := q.authorize(q.transferARN("server", id)); err != nil {
		return nil, err
	}
	stop := q.op.Name == "StopServer"
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		server, err := q.transferServer(tx)
		if err != nil {
			return err
		}
		if !stop && (!transferListens(server.Document) || q.e.cfg.Ports == nil || q.e.cfg.TransferObjects == nil) {
			return invalid("This server cannot come online: the simulator opens a port only on 127.0.0.1, with authentication, for an SFTP server with the domain S3, the endpoint type PUBLIC and the identity provider type SERVICE_MANAGED that demands no password.")
		}
		if (server.Document["Stopped"] == true) == stop {
			return nil
		}
		server.Document["Stopped"] = stop
		return updateRow(tx, server)
	})
}

// transferHostKey returns the key that a server proves itself with. A stored
// key that cannot be read is an error, never a reason to make another one.
func transferHostKey(tx *sql.Tx, server row) (ssh.Signer, error) {
	var stored []byte
	err := tx.QueryRow("SELECT pkcs8 FROM aws_transfer_host_keys WHERE server=?", server.ARN).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		if stored, err = x509.MarshalPKCS8PrivateKey(key); err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_transfer_host_keys(server,pkcs8) VALUES(?,?)", server.ARN, stored)); err != nil {
			return nil, err
		}
		return ssh.NewSignerFromKey(key)
	}
	if err != nil {
		return nil, err
	}
	key, err := x509.ParsePKCS8PrivateKey(stored)
	if err != nil {
		return nil, errors.New("the stored host key of a Transfer Family server is damaged")
	}
	return ssh.NewSignerFromKey(key)
}

// sftpLogin is a user of a server and the public key it proved to hold.
type sftpLogin struct {
	server     row
	user, blob string
}

// sftpLoginKey finds the login in the permissions of a connection.
type sftpLoginKey struct{}

// home reads what the user may reach, or fails when the server, the user or the
// key is gone. Every operation calls it in its own transaction.
func (l sftpLogin) home(tx *sql.Tx, server row) (*transferHome, error) {
	if !transferListens(server.Document) || server.Document["Stopped"] == true {
		return nil, errPortGone
	}
	user, err := findBy(tx, "transfer", server.Region, "user", server.ID, l.user, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errPortSignIn
	}
	if err != nil {
		return nil, err
	}
	keys, err := transferKeys(user)
	if err != nil {
		return nil, err
	}
	// AWS lets nobody in as root.
	if l.user == "root" || !slices.ContainsFunc(keys, func(key any) bool { return key.(map[string]any)["Blob"] == l.blob }) {
		return nil, errPortSignIn
	}
	return transferHomeOf(server, user), nil
}

// as runs an operation of the user in one transaction.
func (l sftpLogin) as(c *portClient, operation func(tx *sql.Tx, home *transferHome) error) error {
	return c.owned(l.server, func(tx *sql.Tx, server row) error {
		home, err := l.home(tx, server)
		if err != nil {
			return err
		}
		return operation(tx, home)
	})
}

// sshConn reads for a client that signs in while the read already waits. That
// read still has the deadline of the sign-in, which no longer applies.
type sshConn struct{ *portClient }

func (c sshConn) Read(p []byte) (int, error) {
	signed := c.signed.Load()
	n, err := c.portClient.Read(p)
	if !signed && c.signed.Load() && errors.Is(err, os.ErrDeadlineExceeded) {
		return c.portClient.Read(p)
	}
	return n, err
}

// serveSFTP serves one SSH connection. Only the SFTP subsystem exists: no
// command, shell, forwarding or other authentication than a public key.
func serveSFTP(c *portClient, server row) {
	config := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-TenkaCloudSimulator",
		PublicKeyCallback: func(client ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			login := sftpLogin{server: server, user: client.User(), blob: base64.StdEncoding.EncodeToString(key.Marshal())}
			if err := login.as(c, func(*sql.Tx, *transferHome) error { return nil }); err != nil {
				return nil, errPortSignIn
			}
			// The client has yet to prove that it holds this key, and may offer
			// others. Only the permissions of the key it proves are returned.
			return &ssh.Permissions{ExtraData: map[any]any{sftpLoginKey{}: login}}, nil
		},
	}
	err := c.owned(server, func(tx *sql.Tx, current row) error {
		key, err := transferHostKey(tx, current)
		if err != nil {
			return err
		}
		config.AddHostKey(key)
		if banner, _ := current.Document["PreAuthenticationLoginBanner"].(string); banner != "" {
			config.BannerCallback = func(ssh.ConnMetadata) string { return banner + "\r\n" }
		}
		return nil
	})
	if err != nil {
		return
	}
	conn, channels, requests, err := ssh.NewServerConn(sshConn{c}, config)
	if err != nil {
		return
	}
	login, ok := conn.Permissions.ExtraData[sftpLoginKey{}].(sftpLogin)
	if !ok {
		return
	}
	// The login is checked again in the transaction of every operation, not here.
	c.signIn(PortIdentity{Context: c.ctx, Principal: "arn:aws:transfer:" + server.Region + ":" + c.e.cfg.Account + ":user/" + server.ID + "/" + login.user})
	go ssh.DiscardRequests(requests)

	memory := &sftpMemory{c: c}
	var serving sync.WaitGroup
	sessions := make(chan struct{}, sftpMaxSessions)
	faults := make(chan string, sftpMaxSessions)
	for offered := range channels {
		if offered.ChannelType() != "session" {
			_ = offered.Reject(ssh.Prohibited, "only SFTP sessions are served")
			continue
		}
		select {
		case sessions <- struct{}{}:
		default:
			_ = offered.Reject(ssh.ResourceShortage, "a connection carries at most 10 sessions")
			continue
		}
		if memory.keep(sftpSessionBytes) != nil {
			<-sessions
			_ = offered.Reject(ssh.ResourceShortage, "the simulator keeps too much for its clients already")
			continue
		}
		channel, requests, err := offered.Accept()
		if err != nil {
			memory.free(sftpSessionBytes)
			<-sessions
			continue
		}
		serving.Add(1)
		go func() {
			defer serving.Done()
			defer func() { memory.free(sftpSessionBytes); <-sessions }()
			defer func() {
				if fault := recover(); fault != nil {
					select {
					case faults <- fmt.Sprintf("%v\n%s", fault, debug.Stack()):
					default:
					}
					_ = conn.Close()
				}
			}()
			if serveSFTPChannel(&sftpSession{c: c, login: login, memory: memory, files: map[string]*sftpFile{}}, channel, requests) != nil {
				_ = conn.Close()
			}
		}()
	}
	c.cancel() // the client left, and nobody waits for what its sessions still do
	serving.Wait()
	select {
	case fault := <-faults:
		panic(fault) // reported by the port, which ends this connection only
	default:
	}
}

// serveSFTPChannel waits for the client to ask for SFTP. An error means that
// the login ended.
func serveSFTPChannel(s *sftpSession, channel ssh.Channel, requests <-chan *ssh.Request) error {
	defer channel.Close()
	for request := range requests {
		var subsystem struct{ Name string }
		if request.Type != "subsystem" || ssh.Unmarshal(request.Payload, &subsystem) != nil || subsystem.Name != "sftp" {
			_ = request.Reply(false, nil)
			continue
		}
		_ = request.Reply(true, nil)
		go ssh.DiscardRequests(requests)
		err := s.serve(channel)
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{}))
		return err
	}
	return nil
}
