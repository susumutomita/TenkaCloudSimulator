package catalog

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The clusters of Amazon DocumentDB answer clients of the MongoDB wire
// protocol: OP_MSG, and OP_QUERY for the first message of older drivers.
// https://www.mongodb.com/docs/manual/reference/mongodb-wire-protocol/

const (
	// Simulator limits. hello announces those of messages, documents and
	// batches, so that drivers keep them.
	docdbMaxMessage  = 4 << 20
	docdbMaxGreeting = 16 << 10 // before the client signed in
	docdbMaxDocument = 1 << 20
	docdbMaxBatch    = 1000
	docdbMaxReply    = 3 << 20 // documents of one reply; one message holds them and one more

	docdbMaxSequences = 4 // of documents in a message; a command has one at most

	docdbReplicaSet = "rs0" // the name in the connection strings of the developer guide
	docdbAction     = "rds:ModifyDBCluster"

	docdbOpReply = 1
	docdbOpQuery = 2004
	docdbOpMsg   = 2013

	// Every driver keeps a connection that asks hello every 10 seconds and
	// never signs in. docdbMaxWatching of them may stay longer than portSignIn,
	// which leaves places to clients that want to sign in.
	docdbMaxWatching = 30
	docdbWatchIdle   = 90 * time.Second
)

// Codes of https://docs.aws.amazon.com/documentdb/latest/devguide/error-codes.html
// and, for docdbPathBlocked, docdbShutdown, docdbForgotten, docdbOldMessage and
// docdbCorrupt, of MongoDB.
const (
	docdbBadValue       = 2
	docdbUnauthorized   = 13
	docdbTypeMismatch   = 14
	docdbOverflow       = 15
	docdbBadBatch       = 16
	docdbSignInFailed   = 18
	docdbNotPermitted   = 20
	docdbNoNamespace    = 26
	docdbNoIndex        = 27
	docdbPathBlocked    = 28
	docdbTooMuch        = 39
	docdbConflict       = 40
	docdbNoCursor       = 43
	docdbExists         = 48
	docdbDollarName     = 52
	docdbBadID          = 53
	docdbNoSeed         = 54
	docdbEmptyName      = 56
	docdbNoCommand      = 59
	docdbImmutable      = 66
	docdbBadIndex       = 67
	docdbInvalidOptions = 72
	docdbBadNamespace   = 73
	docdbSameIndexKeys  = 85
	docdbSameIndexName  = 86
	docdbShutdown       = 91
	docdbBadConcern     = 96
	docdbParallelArrays = 171
	docdbForgotten      = 217
	docdbBadIndexOption = 197
	docdbMissing        = 40414
	docdbOldTransaction = 225
	docdbNoMechanism    = 301
	docdbNoRetry        = 301
	docdbUnsupported    = 303
	docdbNoStage        = 304
	docdbNoOperator     = 305
	docdbNoAccumulator  = 306
	docdbOldMessage     = 352
	docdbDuplicate      = 11000
	docdbCorrupt        = 11603
	docdbDatabaseCase   = 13297
	docdbFull           = 14031
	docdbLongKey        = 17280
	docdbTooLarge       = 17419
)

// docdbError is a refusal that a client gets with its code.
type docdbError struct {
	code    int32
	message string
	more    bsonD // further fields of a write error
}

func (e *docdbError) Error() string { return e.message }

func docdbFail(code int32, format string, args ...any) error {
	return &docdbError{code: code, message: fmt.Sprintf(format, args...)}
}

// docdbLeaving is a refusal after which the server closes the connection.
type docdbLeaving struct{ error }

func (e docdbLeaving) Unwrap() error { return e.error }

var errDocDBAway = docdbLeaving{docdbFail(docdbShutdown, "The cluster has no available instance now.")}

// docdbRelease is what an engine version tells clients.
type docdbRelease struct {
	version string
	// wire is the number that MongoDB gave the release whose API the engine has:
	// https://github.com/mongodb/specifications/blob/master/source/wireversion-featurelist/wireversion-featurelist.md
	wire int32
	// Retryable writes came with 8.0.2.
	retries bool
}

var docdbWires = map[string]int32{"3.6": 6, "4.0": 7, "5.0": 13, "8.0": 25}

// docdbReleaseOf reads an EngineVersion. Without one, or with 8.0, the cluster
// has the newest 8.0 version, as the developer guide says.
func docdbReleaseOf(version string) (docdbRelease, bool) {
	if version == "" || version == "8.0" {
		version = "8.0.2"
	}
	parts := strings.Split(version, ".")
	if len(parts) == 2 {
		parts = append(parts, "0")
	}
	if len(parts) != 3 {
		return docdbRelease{}, false
	}
	patch, err := strconv.ParseUint(parts[2], 10, 16)
	wire, known := docdbWires[parts[0]+"."+parts[1]]
	return docdbRelease{version: strings.Join(parts, "."), wire: wire, retries: parts[0] == "8" && patch >= 2}, known && err == nil
}

// docdbPorts lists the clusters that have an instance and are not stopped. A
// port opens while they are still creating or starting, but answers only when
// docdbServing says so.
func docdbPorts(e *Engine, _ *binding) ([]portTarget, error) {
	clusters, err := listKind(e.store.db, "rds", "dbCluster")
	if err != nil {
		return nil, err
	}
	var targets []portTarget
	for _, cluster := range clusters {
		version, _ := cluster.Document["EngineVersion"].(string)
		release, known := docdbReleaseOf(version)
		if docdbEngine(cluster.Document) != "docdb" || !docdbTracked(cluster.Document) || !known {
			continue
		}
		status, err := docdbStatus(cluster.Document, e.cfg.Now())
		if err != nil || status == "stopping" || status == "stopped" {
			continue
		}
		members, err := docdbMembers(e.store.db, cluster)
		if err != nil {
			return nil, err
		}
		if len(members) > 0 {
			server := &docdbServer{cluster: cluster, release: release}
			targets = append(targets, portTarget{id: docdbPortID(cluster), protocol: "mongodb", region: cluster.Region, resource: cluster.ARN, action: docdbAction, secure: true, serve: server.serve})
		}
	}
	return targets, nil
}

func docdbPortID(cluster row) string { return cluster.ARN + "#" + strconv.FormatInt(cluster.Seq, 10) }

// docdbServing reports whether clients can use a cluster: it is available, and
// so is one of its instances, which are members.
func docdbServing(cluster row, members []row, now time.Time) (bool, error) {
	status, err := docdbStatus(cluster.Document, now)
	if err != nil || status != "available" {
		return false, err
	}
	for _, member := range members {
		if !docdbTracked(member.Document) {
			continue
		}
		if status, err := docdbStatus(member.Document, now); err != nil || status == "available" {
			return err == nil, err
		}
	}
	return false, nil
}

// docdbEndpoint returns the open port of a docdb cluster that serves clients.
// It is open only when there are members.
func (q *request) docdbEndpoint(cluster row, members []row) (int64, bool, error) {
	port, open := q.e.cfg.Ports.endpoint(docdbPortID(cluster))
	if !open || docdbEngine(cluster.Document) != "docdb" {
		return 0, false, nil
	}
	serving, err := docdbServing(cluster, members, q.now())
	return int64(port), serving, err
}

// docdbShared is what the connections of all clusters share.
type docdbShared struct {
	// mu runs one command at a time. The store has one connection anyway, and so
	// only one command at a time holds decoded documents. It guards the cursors.
	mu      sync.Mutex
	cursors map[int64]*docdbCursor
	held    int // bytes of the cursors

	salting sync.Once
	salt    []byte // gives every user name a salt, whether it exists or not

	// turns has a *sync.Mutex for the Seq of every cluster. Its holder alone
	// waits for mu, so a cluster with many clients takes one place in that line.
	turns    sync.Map
	watching atomic.Int32
}

type docdbServer struct {
	cluster row
	release docdbRelease
}

type docdbSession struct {
	*docdbServer
	c        *portClient
	in       *bufio.Reader
	proof    *docdbProof
	started  bool // a sign-in, and a connection has one
	watching bool
	request  int // bytes of the message that is being answered
}

func (server *docdbServer) serve(c *portClient) {
	s := &docdbSession{docdbServer: server, c: c}
	s.in = bufio.NewReaderSize(s, 16<<10)
	defer s.watch(false)
	for {
		m, err := s.message()
		if err != nil {
			var refusal *docdbError
			if errors.As(err, &refusal) {
				_ = s.reply(m, docdbRefusal(refusal))
			}
			return
		}
		answer, err := s.answer(&m)
		if err != nil {
			answer = docdbRefusal(err)
		}
		if !m.silent && s.reply(m, answer) != nil {
			return
		}
		s.c.holds(0)
		var leaving docdbLeaving
		if errors.As(err, &leaving) {
			return
		}
	}
}

func docdbRefusal(err error) []byte {
	var refusal *docdbError
	if !errors.As(err, &refusal) {
		refusal = &docdbError{code: 1, message: "The simulator could not use its store; nothing was changed."}
	}
	answer, _ := bsonEncode(bsonD{{"ok", 0.0}, {"errmsg", refusal.message}, {"code", refusal.code}}, docdbMaxMessage)
	return answer
}

// watch takes or returns one of the places for connections that only ask hello.
func (s *docdbSession) watch(on bool) {
	watching := &s.c.e.docdb.watching
	switch {
	case on == s.watching:
	case !on:
		watching.Add(-1)
		s.watching = false
	case watching.Add(1) > docdbMaxWatching:
		watching.Add(-1)
	default:
		s.watching = true
	}
}

// Read lets a connection that only asks hello wait for longer than portClient
// lets one that did not sign in.
func (s *docdbSession) Read(p []byte) (int, error) {
	if !s.watching {
		return s.c.Read(p)
	}
	if err := s.c.Conn.SetReadDeadline(time.Now().Add(docdbWatchIdle)); err != nil {
		return 0, err
	}
	return s.c.Conn.Read(p)
}

// docdbMessage is a command that is not decoded yet, and what its reply needs.
type docdbMessage struct {
	id     int32
	old    bool // OP_QUERY
	silent bool // the client expects no reply
	body   []byte
}

var docdbCRC = crc32.MakeTable(crc32.Castagnoli)

// message reads one message. The connection ends after an error, and the
// client is told a docdbError.
func (s *docdbSession) message() (docdbMessage, error) {
	var head [16]byte
	if _, err := io.ReadFull(s.in, head[:]); err != nil {
		return docdbMessage{}, err
	}
	word := func(b []byte) int32 { return int32(binary.LittleEndian.Uint32(b)) }
	m := docdbMessage{id: word(head[4:]), old: word(head[12:]) == docdbOpQuery}
	size, most := int(word(head[:]))-len(head), docdbMaxGreeting
	if s.c.signed.Load() {
		most = docdbMaxMessage
	}
	if size < 5 || size > most {
		return m, docdbFail(docdbCorrupt, "A message is larger than the simulator allows, or has no valid size.")
	}
	if s.request = size; !s.c.holds(size) {
		return m, errDocDBHeld
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(s.in, body); err != nil {
		return m, err
	}
	switch word(head[12:]) {
	case docdbOpQuery:
		// flags, the name of the collection, documents to skip and to return
		name, rest, _ := bytes.Cut(body[4:], []byte{0})
		if !bytes.HasSuffix(name, []byte(".$cmd")) || len(rest) < 8 {
			return m, errDocDBOldMessage
		}
		m.body = rest[8:]
		return m, nil
	case docdbOpMsg:
	default:
		return m, docdbFail(docdbCorrupt, "The simulator reads OP_MSG only, without compression.")
	}
	flags := binary.LittleEndian.Uint32(body)
	if flags&0xfffc != 0 {
		return m, docdbFail(docdbCorrupt, "The message has flags that OP_MSG does not define.")
	}
	m.silent = flags&2 != 0
	if m.body = body[4:]; flags&1 != 0 { // a checksum of everything before it
		end := len(body) - 4
		if end < 4 {
			return m, errBSON
		}
		m.body = body[4:end]
		if crc32.Update(crc32.Checksum(head[:], docdbCRC), docdbCRC, body[:end]) != binary.LittleEndian.Uint32(body[end:]) {
			return m, docdbFail(docdbCorrupt, "The checksum of the message does not match.")
		}
	}
	return m, nil
}

var errDocDBOldMessage = docdbLeaving{docdbFail(docdbOldMessage, "OP_QUERY is served only for hello and isMaster.")}

var errDocDBHeld = docdbFail(docdbTooMuch, "The simulator keeps too much for its clients now. Send less at once, or read the replies first.")

// docdbSections joins the sections of a message: the one body, and sequences
// of documents that take the place of an array in it.
func docdbSections(in []byte) (bsonD, error) {
	var body bsonD
	var sequences bsonD
	for len(in) > 0 {
		kind := in[0]
		in = in[1:]
		switch {
		case kind == 0 && body == nil:
			d, size, err := bsonDocument(in, 1-docdbEnvelope)
			if err != nil {
				return nil, err
			}
			body, in = d, in[size:]
		case kind == 1 && len(in) >= 5:
			size := int(int32(binary.LittleEndian.Uint32(in)))
			if size < 5 || size > len(in) {
				return nil, errBSON
			}
			name, rest, found := bytes.Cut(in[4:size], []byte{0})
			if !found || len(sequences) == docdbMaxSequences || sequences.index(string(name)) >= 0 {
				return nil, errBSON
			}
			list := []any{}
			for len(rest) > 0 {
				d, size, err := bsonDocument(rest, 3-docdbEnvelope) // as in a list of the body
				if err != nil {
					return nil, err
				}
				list, rest = append(list, d), rest[size:]
			}
			sequences, in = append(sequences, bsonE{string(name), list}), in[size:]
		default:
			return nil, errBSON
		}
	}
	for _, sequence := range sequences {
		if body.index(sequence.name) >= 0 {
			return nil, errBSON
		}
	}
	if len(body) == 0 {
		return nil, errBSON
	}
	return append(body, sequences...), nil
}

func (d bsonD) first() string {
	if len(d) == 0 {
		return ""
	}
	return d[0].name
}

func (s *docdbSession) reply(m docdbMessage, answer []byte) error {
	extra := []byte{0, 0, 0, 0, 0} // no flags, and one body
	kind := uint32(docdbOpMsg)
	if m.old {
		// flags, a cursor, the first document and the number of documents
		extra, kind = append(make([]byte, 16), 1, 0, 0, 0), docdbOpReply
	}
	out := make([]byte, 0, 16+len(extra)+len(answer))
	for _, word := range []uint32{uint32(cap(out)), 0, uint32(m.id), kind} {
		out = binary.LittleEndian.AppendUint32(out, word)
	}
	_, err := s.c.Write(append(append(out, extra...), answer...))
	return err
}

var docdbHello = map[string]bool{"hello": true, "isMaster": true, "ismaster": true}

// answer runs one command and returns its encoded reply.
func (s *docdbSession) answer(m *docdbMessage) ([]byte, error) {
	// Who did not sign in sends little and must not delay who did.
	if s.c.signed.Load() {
		shared := &s.c.e.docdb
		turn, _ := shared.turns.LoadOrStore(s.cluster.Seq, &sync.Mutex{})
		turn.(*sync.Mutex).Lock()
		defer turn.(*sync.Mutex).Unlock()
		shared.mu.Lock()
		defer shared.mu.Unlock()
	}
	read := docdbSections
	if m.old {
		read = func(in []byte) (bsonD, error) { d, _, err := bsonDocument(in, 1); return d, err }
	}
	d, err := read(m.body)
	if errors.Is(err, errBSON) {
		return nil, docdbLeaving{err}
	}
	if err != nil {
		return nil, err // nested too deeply, but the whole message was read
	}
	if m.old && !docdbHello[d.first()] {
		return nil, errDocDBOldMessage
	}
	m.body = nil
	fields := docdbFieldsOf(d.first(), d)
	greeting, err := s.greet(fields)
	if err != nil {
		return nil, err
	}
	if greeting == nil {
		return s.command(fields)
	}
	return bsonEncode(greeting, docdbMaxMessage)
}

// greet answers what a client asks before it signs in, or returns nil.
func (s *docdbSession) greet(fields *docdbFields) (bsonD, error) {
	switch name := fields.of; {
	case docdbHello[name]:
		return s.hello(fields)
	case name == "buildInfo" || name == "buildinfo":
		version := []any{}
		for _, part := range strings.Split(s.release.version, ".") {
			n, _ := strconv.ParseInt(part, 10, 32)
			version = append(version, int32(n))
		}
		return bsonD{{"version", s.release.version}, {"versionArray", append(version, int32(0))}, {"bits", int32(64)}, {"maxBsonObjectSize", int32(docdbMaxDocument)}, {"ok", 1.0}}, nil
	case name == "saslStart":
		return s.saslStart(fields)
	case name == "saslContinue":
		return s.saslContinue(fields)
	case name == "ping" && !s.c.signed.Load():
		return bsonD{{"ok", 1.0}}, nil
	}
	return nil, nil
}

func (s *docdbSession) command(fields *docdbFields) ([]byte, error) {
	command := docdbCommands[fields.of]
	switch {
	case command.run == nil:
		return nil, docdbFail(docdbNoCommand, "no such command: '%.128s'. The simulator does not serve it.", fields.of)
	case !s.c.signed.Load():
		return nil, docdbFail(docdbUnauthorized, "command %s requires authentication", fields.of)
	}
	if err := s.permitted(s.c.identity); err != nil {
		return nil, docdbLeaving{err}
	}
	return s.run(command, fields)
}

// permitted checks a credential again and whether it may use the cluster. AWS
// has no IAM action for connections to a cluster: whoever may modify it can set
// the password of its primary user, and so that action admits a client here.
func (s *docdbSession) permitted(identity PortIdentity) error {
	q, err := s.c.acting(identity)
	if err != nil {
		return docdbFail(docdbUnauthorized, "The credentials of the connection are no longer valid.")
	}
	if err := q.authorizeAction(docdbAction, s.cluster.ARN); err != nil {
		return docdbFail(docdbUnauthorized, "not authorized: the identity needs %s on %s", docdbAction, s.cluster.ARN)
	}
	return nil
}

// inCluster runs change in a transaction in which the cluster serves clients.
func (s *docdbSession) inCluster(change func(*sql.Tx) error) error {
	err := s.c.owned(s.cluster, func(tx *sql.Tx, current row) error {
		members, err := docdbMembers(tx, current)
		if err != nil {
			return err
		}
		if serving, err := docdbServing(current, members, s.c.e.cfg.Now()); err != nil || !serving {
			return errors.Join(err, errDocDBAway)
		}
		return change(tx)
	})
	if errors.Is(err, errPortGone) {
		return errDocDBAway
	}
	return err
}

func (s *docdbSession) hello(f *docdbFields) (bsonD, error) {
	if err := s.inCluster(func(*sql.Tx) error { return nil }); err != nil {
		return nil, err
	}
	// Drivers describe themselves and offer what a server may ignore. These two
	// a server must refuse when it does not have them.
	if docdbField[bool](f, "loadBalanced") {
		return nil, docdbFail(docdbUnsupported, "Feature not supported: load balancer mode")
	}
	if docdbField[string](f, "apiVersion") != "" {
		return nil, docdbFail(docdbUnsupported, "Feature not supported: the Stable API")
	}
	s.watch(!s.c.signed.Load())
	mechanisms := bsonD(nil)
	if f.any("saslSupportedMechs") != nil { // the same for every name
		mechanisms = bsonD{{"saslSupportedMechs", []any{docdbMechanism}}}
	}
	me, primary := s.c.raw.LocalAddr().String(), "isWritablePrimary"
	if f.of != "hello" {
		primary = "ismaster"
	}
	return append(mechanisms, bsonD{{"helloOk", true}, {primary, true}, {"secondary", false}, {"setName", docdbReplicaSet}, {"setVersion", int32(1)}, {"hosts", []any{me}}, {"primary", me}, {"me", me},
		{"maxBsonObjectSize", int32(docdbMaxDocument)}, {"maxMessageSizeBytes", int32(docdbMaxMessage)}, {"maxWriteBatchSize", int32(docdbMaxBatch)},
		{"localTime", bsonDate(s.c.e.cfg.Now().UnixMilli())}, {"logicalSessionTimeoutMinutes", int32(30)}, {"connectionId", int32(s.c.number)},
		{"minWireVersion", int32(0)}, {"maxWireVersion", s.release.wire}, {"readOnly", false}, {"ok", 1.0}}...), nil
}

// docdbProof is a SCRAM conversation (RFC 5802). The password is the secret
// access key of an access key ID; what it proves is computed for each sign-in
// and never stored.
type docdbProof struct {
	known    bool
	identity PortIdentity
	salted   []byte
	nonce    string // the client's and the server's
	header   string // base64
	signed   string // the messages that both sides sign, without the last one
	short    bool   // the client skips the empty last exchange
	complete bool
}

// docdbMechanism is the only one. SCRAM-SHA-1 would compute an MD5 of the
// secret, and AWS documents users without it.
// https://docs.aws.amazon.com/documentdb/latest/devguide/scram-sha-256-auth.html
const docdbMechanism = "SCRAM-SHA-256"

const docdbIterations = 4096 // the least that RFC 5802 allows; nothing derived is stored

var errDocDBSignIn = docdbLeaving{docdbFail(docdbSignInFailed, "Authentication failed.")}

// docdbOption returns the value of an attribute such as "r=" in a SCRAM message.
func docdbOption(message, name string) (string, bool) {
	for _, part := range strings.Split(message, ",") {
		if value, found := strings.CutPrefix(part, name); found {
			return value, true
		}
	}
	return "", false
}

func (s *docdbSession) saslStart(f *docdbFields) (bsonD, error) {
	mechanism, payload := docdbField[string](f, "mechanism"), docdbField[bsonBinary](f, "payload").data
	options := f.document("options")
	p := &docdbProof{short: docdbField[bool](options, "skipEmptyExchange")}
	if err := cmp.Or(f.err, options.done()); err != nil {
		return nil, err
	}
	switch {
	case s.c.signed.Load():
		return nil, docdbFail(docdbNotPermitted, "The connection is already authenticated.")
	case mechanism != docdbMechanism:
		return nil, docdbFail(docdbNoMechanism, "The simulator supports "+docdbMechanism+" only, not '%.64s'.", mechanism)
	}
	header, bare := "", ""
	for _, start := range []string{"n,,", "y,,"} { // no channel binding and no other identity
		if rest, found := strings.CutPrefix(payload, start); found {
			header, bare = start, rest
		}
	}
	user, named := docdbOption(bare, "n=")
	nonce, given := docdbOption(bare, "r=")
	if !named || !given || nonce == "" || s.started {
		return nil, errDocDBSignIn
	}
	s.started = true
	user = strings.NewReplacer("=2C", ",", "=3D", "=").Replace(user)
	random := make([]byte, 24)
	_, _ = rand.Read(random)
	shared := &s.c.e.docdb
	shared.salting.Do(func() {
		shared.salt = make([]byte, 32)
		_, _ = rand.Read(shared.salt)
	})
	sign := func(purpose string) []byte {
		mac := hmac.New(sha256.New, shared.salt)
		_, _ = mac.Write([]byte(purpose + "\x00" + user))
		return mac.Sum(nil)
	}
	salt := sign("salt")[:16]
	secret, identity, err := s.c.e.cfg.Ports.identities.Key(s.c.ctx, user)
	if p.known, p.identity = err == nil, identity; !p.known {
		// The answers are the same as for a user that exists. The time is not
		// quite, because only an access key that exists is looked up further; an
		// access key ID is no secret.
		secret = hex.EncodeToString(sign("unknown"))
	}
	if p.salted, err = pbkdf2.Key(sha256.New, secret, salt, docdbIterations, sha256.Size); err != nil {
		return nil, err
	}
	p.nonce = nonce + base64.StdEncoding.EncodeToString(random)
	p.header = base64.StdEncoding.EncodeToString([]byte(header))
	first := fmt.Sprintf("r=%s,s=%s,i=%d", p.nonce, base64.StdEncoding.EncodeToString(salt), docdbIterations)
	p.signed = bare + "," + first
	s.proof = p
	return p.step(first, false), nil
}

func (p *docdbProof) step(payload string, done bool) bsonD {
	return bsonD{{"conversationId", int32(1)}, {"done", done}, {"payload", bsonBinary{data: payload}}, {"ok", 1.0}}
}

func (s *docdbSession) saslContinue(f *docdbFields) (bsonD, error) {
	p, payload := s.proof, docdbField[bsonBinary](f, "payload").data
	switch {
	case p == nil || f.number("conversationId", 0) != 1 || f.err != nil:
		return nil, errDocDBSignIn
	case p.complete: // the empty last exchange
		s.proof = nil
		return p.step("", true), nil
	}
	s.proof = nil
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		_, _ = h.Write([]byte(text))
		return h.Sum(nil)
	}
	unproven, proof, _ := strings.Cut(payload, ",p=")
	header, _ := docdbOption(unproven, "c=")
	nonce, _ := docdbOption(unproven, "r=")
	given, err := base64.StdEncoding.DecodeString(proof)
	client := mac(p.salted, "Client Key")
	stored := sha256.Sum256(client)
	want := mac(stored[:], p.signed+","+unproven)
	subtle.XORBytes(want, want, client)
	if !hmac.Equal(want, given) || err != nil || nonce != p.nonce || header != p.header || !p.known {
		return nil, errDocDBSignIn
	}
	if err := s.permitted(p.identity); err != nil {
		return nil, docdbLeaving{err}
	}
	s.c.signIn(p.identity)
	s.watch(false)
	if p.complete = true; !p.short {
		s.proof = p
	}
	return p.step("v="+base64.StdEncoding.EncodeToString(mac(mac(p.salted, "Server Key"), p.signed+","+unproven)), p.short), nil
}
