package catalog

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The CQL native protocol, versions 3 and 4, for Amazon Keyspaces. Each Region
// that has a keyspace answers on a port of its own, always over TLS, as the
// Region's endpoint does.
// https://github.com/apache/cassandra/blob/cassandra-3.11.2/doc/native_protocol_v4.spec

const (
	cqlPerTerm     = 256      // bytes that a word of a statement, a column or a part of its type takes at most
	cqlPerElement  = 24       // bytes that checking a byte of a collection takes at most, when its elements are small
	cqlPerOmitted  = 40       // bytes that a field takes which a literal leaves out
	cqlMaxUnsigned = 64 << 10 // bytes of a message before the client signed in
	cqlMaxMessage  = 2 << 20
	cqlMaxAnswer   = 4 << 20
	cqlMaxSkipped  = 256 << 20      // a longer message ends the connection
	cqlMaxPrepared = math.MaxUint16 // bytes of the keyspace and text of a prepared statement
	cqlPiece       = 32 << 10
	cqlMessageTime = 10 * time.Second // from the header of a message to its end
)

func keyspacesPorts(e *Engine, _ *binding) ([]portTarget, error) {
	rows, err := e.store.db.Query("SELECT DISTINCT region FROM aws_catalog_resources WHERE service='keyspaces' AND kind='keyspace' ORDER BY region")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []portTarget
	for rows.Next() {
		var region string
		if err := rows.Scan(&region); err != nil {
			return nil, err
		}
		// Every driver reads this table first, so its reader may see the port.
		resource := "arn:aws:cassandra:" + region + ":" + e.cfg.Account + ":/keyspace/system/table/local"
		targets = append(targets, portTarget{id: "keyspaces/" + region, protocol: "cql", region: region, resource: resource, action: "cassandra:Select", secure: true, serve: serveCQL})
	}
	return targets, rows.Err()
}

// cqlWriter writes the body of a message, or the rows in it. Names and values
// can repeat, so what an answer is made from does not limit it: the writer
// does. It writes nothing more after the first part that does not fit.
type cqlWriter struct {
	b       []byte
	version byte
	over    bool
	counted int // bytes that written has counted
}

func (w *cqlWriter) write(b []byte) {
	if w.over = w.over || len(w.b)+len(b) > cqlMaxAnswer; !w.over {
		w.b = append(w.b, b...)
	}
}

func (w *cqlWriter) byte(n byte) { w.write([]byte{n}) }
func (w *cqlWriter) short(n int) { w.write(binary.BigEndian.AppendUint16(nil, uint16(n))) }
func (w *cqlWriter) int(n int)   { w.write(binary.BigEndian.AppendUint32(nil, uint32(n))) }

func (w *cqlWriter) bytes(b []byte) {
	if b == nil {
		w.int(-1)
		return
	}
	w.int(len(b))
	w.write(b)
}

func (w *cqlWriter) string(s string) {
	s = strings.ToValidUTF8(s[:min(len(s), math.MaxUint16)], "")
	w.short(len(s))
	w.write([]byte(s))
}

// metadata describes columns of t, or of their own tables when there is no t;
// next is the paging state.
func (w *cqlWriter) metadata(t *cqlTable, columns []cqlColumn, next []byte, prepared bool) {
	if len(columns) == 0 && !prepared {
		w.int(4) // no metadata
		w.int(0)
		return
	}
	w.int(map[bool]int{true: 1}[t != nil] | map[bool]int{true: 2}[next != nil]) // one table for all columns, more pages
	w.int(len(columns))
	if next != nil {
		w.bytes(next)
	}
	if prepared && w.version >= 4 {
		w.int(0) // no client chooses a node by the partition key: there is one
	}
	table := func(t *cqlTable) {
		w.string(t.keyspace)
		w.string(t.name)
	}
	if t != nil {
		table(t)
	}
	for _, c := range columns {
		if w.over {
			return
		}
		if t == nil {
			table(c.at)
		}
		w.string(c.name)
		c.t.option(w)
	}
}

func (w *cqlWriter) result(r *cqlResult) {
	w.int(r.kind)
	switch r.kind {
	case 2:
		w.metadata(r.table, r.columns, r.next, false)
		w.int(r.rows)
		w.write(r.body.b)
	case 3, 5:
		for _, name := range r.names {
			w.string(name)
		}
	}
}

// cqlReader reads the body of a message. After a value that does not fit, err
// is set and every further value is empty.
type cqlReader struct {
	b   []byte
	err error
}

var errCQLMessage = cqlProtocolError("The message is damaged.")

// fail keeps the first error.
func (r *cqlReader) fail(err error) {
	if r.err == nil {
		r.err = err
	}
	r.b = nil
}

func (r *cqlReader) take(n int) []byte {
	if n < 0 || n > len(r.b) {
		r.fail(errCQLMessage)
		return nil
	}
	taken := r.b[:n:n]
	r.b = r.b[n:]
	return taken
}

func (r *cqlReader) number(width int) (n int) {
	for _, b := range r.take(width) {
		n = n<<8 | int(b)
	}
	return n
}

func (r *cqlReader) byte() int      { return r.number(1) }
func (r *cqlReader) short() int     { return r.number(2) }
func (r *cqlReader) int() int       { return int(int32(r.number(4))) }
func (r *cqlReader) string() string { return string(r.take(r.short())) }

// value reads what the protocol calls [value]: -1 is null, -2 is not set.
func (r *cqlReader) value() cqlBound {
	n := r.int()
	if n < -2 {
		r.fail(errCQLMessage)
	}
	if n < 0 {
		return cqlBound{unset: n == -2}
	}
	return cqlBound{data: r.take(n)}
}

func (r *cqlReader) stringMap() map[string]string {
	out := map[string]string{}
	for n := r.short(); n > 0 && r.err == nil; n-- {
		name := r.string()
		out[name] = r.string()
	}
	return out
}

// cqlOptions are the parameters of QUERY and EXECUTE.
type cqlOptions struct {
	level  int
	values []cqlBound
	names  []string // of the values, when the client names them
	page   int
	state  []byte
}

func (r *cqlReader) options(markers int) (o cqlOptions) {
	o.level = r.short()
	flags := r.byte()
	if flags&0x80 != 0 {
		r.fail(errCQLMessage)
	}
	if flags&0x01 != 0 {
		o.values, o.names = r.values(flags&0x40 != 0, markers)
	}
	if flags&0x04 != 0 {
		o.page = r.int()
	}
	if flags&0x08 != 0 {
		o.state = r.value().data
	}
	if flags&0x10 != 0 {
		r.short() // serial consistency: one node gives SERIAL to every condition
	}
	if flags&0x20 != 0 {
		r.take(8) // the driver's time, which counts for tables with client-side timestamps only
	}
	return o
}

// values reads the values of a statement, which has the given number of bind
// markers.
func (r *cqlReader) values(named bool, markers int) (values []cqlBound, names []string) {
	n := r.short()
	if n > markers {
		r.fail(cqlMarkers(markers, n))
	}
	for ; n > 0 && r.err == nil; n-- {
		if named {
			names = append(names, r.string())
		}
		values = append(values, r.value())
	}
	return values, names
}

func cqlMarkers(markers, values int) error {
	return cqlInvalid("There were %d markers(?) in CQL but %d bound variables", markers, values)
}

var cqlLevels = []string{"ANY", "ONE", "TWO", "THREE", "QUORUM", "ALL", "LOCAL_QUORUM", "EACH_QUORUM", "SERIAL", "LOCAL_SERIAL", "LOCAL_ONE"}

// cqlLevel refuses the consistency levels that Amazon Keyspaces refuses.
func cqlLevel(level int, allowed ...string) error {
	name := fmt.Sprint(level)
	if level < len(cqlLevels) {
		name = cqlLevels[level]
	}
	if !slices.Contains(allowed, name) {
		return cqlInvalid("Consistency level %s is not supported for this operation. Supported consistency levels are: %s", name, strings.Join(allowed, ", "))
	}
	return nil
}

// cqlConn is the connection. While a message arrives it has to be complete at
// a time, so that no client keeps memory by sending it slowly.
type cqlConn struct {
	*portClient
	by time.Time // zero between messages
}

func (c *cqlConn) Read(p []byte) (int, error) {
	if c.by.IsZero() {
		return c.portClient.Read(p)
	}
	if err := c.SetReadDeadline(c.by); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

type cqlSession struct {
	c        *cqlConn
	in       *bufio.Reader
	out      *bufio.Writer
	started  bool
	signed   bool
	nonce    string               // that the SigV4 plugin has to sign
	keyspace string               // in use
	terms    int                  // that the statements of this message may still have
	kept     int                  // bytes of this message and its answer
	looked   time.Duration        // that this message read the schema
	types    map[string]*cqlTypes // of the keyspaces that this message names
}

var (
	errCQLKept   = &cqlError{code: 0x1001, text: fmt.Sprintf("The simulator keeps at most %d MB of messages, schemas and answers for all clients together; nothing was changed.", portMaxHeld>>20)}
	errCQLAnswer = cqlInvalid("An answer has at most %d MB in the simulator; nothing was changed.", cqlMaxAnswer>>20)
	errCQLTime   = cqlInvalid("One statement or batch takes at most %d seconds in the simulator; nothing was changed.", portTransaction/time.Second)
)

// keep counts bytes that stay in memory until the client has read the answer.
func (s *cqlSession) keep(bytes int) error {
	if s.kept += bytes; !s.c.holds(s.kept) {
		return errCQLKept
	}
	return nil
}

// written checks an answer, whole or so far, which a transaction does before it
// commits.
func (s *cqlSession) written(w *cqlWriter) error {
	if w.over {
		return errCQLAnswer
	}
	more := len(w.b) - w.counted
	w.counted = len(w.b)
	return s.keep(2 * more) // rows are copied into the message
}

// parse reads a statement of the message.
func (s *cqlSession) parse(text string) (*cqlStatement, error) {
	before, most := s.terms, min(len(text), s.terms)
	if err := s.keep(most * cqlPerTerm); err != nil {
		return nil, err
	}
	stmt, left, err := cqlParse(text, s.terms)
	if err != nil {
		return nil, err
	}
	s.terms = left
	return stmt, s.keep((before - left - most) * cqlPerTerm)
}

// owned is the transaction of a statement or a batch on t. The handler asks
// late in every loop, and an error undoes everything.
func (s *cqlSession) owned(t *cqlTable, change func(*sql.Tx) error) error {
	err := s.c.owned(t.row, func(tx *sql.Tx, _ row) error { return change(tx) })
	if errors.Is(err, errPortGone) {
		return cqlInvalid("unconfigured table: it was deleted meanwhile")
	}
	return err
}

// look reads a part of the schema in a transaction of its own, so the store is
// free between two parts. All of them together have the time of one statement;
// the wait for the store does not count. What read decodes is in memory for one
// client of all ports at a time; what it leaves there has to be counted. types
// gives those of a keyspace.
func (s *cqlSession) look(read func(tx querier, types func(keyspace string) *cqlTypes) error) error {
	return s.c.inTurn(func(begin func()) error {
		tx, err := s.c.e.store.db.BeginTx(s.c.ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		begin()
		began := time.Now()
		s.c.until = began.Add(portTransaction - s.looked)
		defer func() { s.looked += time.Since(began) }()
		if err := s.late(); err != nil {
			return err
		}
		return read(tx, func(keyspace string) *cqlTypes {
			types := s.types[keyspace]
			if types == nil {
				types = &cqlTypes{keyspace: keyspace, keep: s.keep, made: map[string]*cqlType{}}
				s.types[keyspace] = types
			}
			types.load = func(name string) (row, error) {
				if err := s.late(); err != nil {
					return row{}, err
				}
				return s.stored(tx, "type", keyspace, name)
			}
			return types
		})
	})
}

// stored reads a table or a type of which the statement keeps the names. They
// are counted before they are read; the parts of data types are when they are
// made.
func (s *cqlSession) stored(tx querier, kind, keyspace, name string) (row, error) {
	var size int
	err := tx.QueryRow("SELECT octet_length(document) FROM aws_catalog_resources WHERE service='keyspaces' AND region=? AND kind=? AND parent=? AND name=?", s.c.target.region, kind, keyspace, name).Scan(&size)
	if err == nil {
		err = s.keep(size)
	}
	if err != nil {
		return row{}, err
	}
	return findBy(tx, "keyspaces", s.c.target.region, kind, keyspace, name, "name")
}

// names returns the keys of the resources of a kind in the Region, in their
// order: a keyspace, and a table or a type in it.
func (s *cqlSession) names(kind string) (names [][]string, err error) {
	switch kind {
	case "node":
		return [][]string{{"local"}}, nil
	case "keyspace":
		names = [][]string{{"system"}, {"system_schema"}, {"system_schema_mcs"}}
	case "table":
		for name := range cqlSystemTables {
			names = append(names, strings.Split(name, "."))
		}
	}
	err = s.look(func(tx querier, _ func(string) *cqlTypes) error {
		rows, err := tx.Query("SELECT parent, name FROM aws_catalog_resources WHERE service='keyspaces' AND region=? AND kind=?", s.c.target.region, kind)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			name := make([]string, 2)
			if err := rows.Scan(&name[0], &name[1]); err != nil {
				return err
			}
			if kind == "keyspace" { // it has no parent
				name = name[1:]
			}
			names = append(names, name)
		}
		return rows.Err()
	})
	slices.SortFunc(names, slices.Compare)
	return names, err
}

// late ends a transaction whose time is over.
func (s *cqlSession) late() error {
	if s.c.spent() {
		return errCQLTime
	}
	return nil
}

// cqlMessage is a request or a response.
type cqlMessage struct {
	version, opcode byte
	stream          []byte
	body            []byte
}

const (
	cqlOpError         = 0x00
	cqlOpStartup       = 0x01
	cqlOpReady         = 0x02
	cqlOpAuthenticate  = 0x03
	cqlOpOptions       = 0x05
	cqlOpSupported     = 0x06
	cqlOpQuery         = 0x07
	cqlOpResult        = 0x08
	cqlOpPrepare       = 0x09
	cqlOpExecute       = 0x0A
	cqlOpRegister      = 0x0B
	cqlOpBatch         = 0x0D
	cqlOpAuthChallenge = 0x0E
	cqlOpAuthResponse  = 0x0F
	cqlOpAuthSuccess   = 0x10
)

func cqlProtocolError(format string, args ...any) *cqlError {
	return &cqlError{code: 0x000A, text: fmt.Sprintf(format, args...)}
}

var errCQLSignIn = &cqlError{code: 0x0100, text: "The credentials are not valid in this simulator."}

// serveCQL answers one message after the other until the client leaves or
// breaks the protocol.
func serveCQL(c *portClient) {
	conn := &cqlConn{portClient: c}
	s := &cqlSession{c: conn, in: bufio.NewReaderSize(conn, 16<<10), out: bufio.NewWriter(c)}
	for {
		s.reset()
		m, err := s.receive()
		w := &cqlWriter{version: m.version}
		opcode := byte(cqlOpError)
		if err == nil {
			opcode, err = s.answer(m, w)
		}
		if err != nil {
			var known *cqlError
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || m.stream == nil || c.ctx.Err() != nil {
				return
			}
			known = cqlFailure(err)
			opcode, w = cqlOpError, &cqlWriter{}
			w.int(known.code)
			w.string(known.text)
			w.write(known.after)
			if known.code == 0x000A || known.code == 0x0100 {
				_ = s.send(m, opcode, w.b)
				return
			}
		}
		if s.send(m, opcode, w.b) != nil {
			return
		}
	}
}

// reset forgets the last message, whose answer was sent.
func (s *cqlSession) reset() {
	s.terms, s.kept, s.looked, s.types = cqlMaxTerms, 0, 0, map[string]*cqlTypes{}
	s.c.holds(0)
}

func (s *cqlSession) send(m *cqlMessage, opcode byte, body []byte) error {
	head := append([]byte{0x80 | m.version, 0}, m.stream...)
	_, _ = s.out.Write(binary.BigEndian.AppendUint32(append(head, opcode), uint32(len(body))))
	_, _ = s.out.Write(body)
	return s.out.Flush()
}

// cqlFailure is what a client is told about an error.
func cqlFailure(err error) *cqlError {
	var known *cqlError
	var f *fault
	switch {
	case errors.As(err, &known):
		return known
	case errors.As(err, &f) && f.kind == "denied":
		return &cqlError{code: 0x2100, text: "The identity may not run this statement. " + f.message}
	case errors.As(err, &f) && f.kind != "internal":
		return cqlInvalid("%s", f.message)
	}
	return &cqlError{text: "The simulator could not use its store; nothing was changed."}
}

// cqlAllow authorizes an action and names it when the identity may not do it.
func cqlAllow(q *request, action, arn string) error {
	err := q.authorizeAction("cassandra:"+action, arn)
	var f *fault
	if errors.As(err, &f) && f.kind == "denied" {
		return &cqlError{code: 0x2100, text: "The identity needs cassandra:" + action + " on " + arn}
	}
	return err
}

// receive reads one message. A returned message without a stream cannot be
// answered.
func (s *cqlSession) receive() (*cqlMessage, error) {
	m := &cqlMessage{version: 4}
	head := make([]byte, 9)
	if _, err := io.ReadFull(s.in, head[:1]); err != nil {
		return m, err
	}
	version := head[0]
	if version < 3 {
		// These versions have another header, so the stream is not known.
		m.stream = []byte{0, 0}
		return m, cqlProtocolError("Invalid or unsupported protocol version (%d); supported versions are (3/v3, 4/v4)", version)
	}
	if _, err := io.ReadFull(s.in, head[1:]); err != nil {
		return m, err
	}
	m.stream, m.opcode = head[2:4], head[4]
	size := int64(binary.BigEndian.Uint32(head[5:]))
	if size > cqlMaxSkipped || !s.signed && size > cqlMaxUnsigned {
		return m, cqlProtocolError("The simulator reads messages of at most %d bytes, and of %d bytes before the client signed in.", cqlMaxMessage, cqlMaxUnsigned)
	}
	var refused error
	if size > cqlMaxMessage {
		refused = cqlInvalid("The simulator reads messages of at most %d bytes.", cqlMaxMessage)
	}
	// What arrived is counted, not what the header says: the message, and the
	// values as they are stored.
	var body bytes.Buffer
	if s.signed { // until then the client has less time
		s.c.by = time.Now().Add(cqlMessageTime)
	}
	for size > 0 && refused == nil {
		n, err := io.CopyN(&body, s.in, min(size, cqlPiece))
		if err != nil {
			return m, io.ErrUnexpectedEOF
		}
		size -= n
		refused = s.keep(2 * int(n))
	}
	if refused != nil {
		// Reading the message to its end keeps the connection, as Cassandra does.
		body, s.kept = bytes.Buffer{}, 0
		s.c.holds(0)
		if _, err := io.CopyN(io.Discard, s.in, size); err != nil {
			return m, io.ErrUnexpectedEOF
		}
	}
	s.c.by = time.Time{}
	if refused != nil {
		return m, refused
	}
	m.body = body.Bytes()
	if version > 4 {
		return m, cqlProtocolError("Invalid or unsupported protocol version (%d); supported versions are (3/v3, 4/v4)", version&0x7f)
	}
	m.version = version
	flags := head[1]
	if flags&0x04 != 0 && version == 4 { // a payload for custom query handlers, of which there are none
		r := &cqlReader{b: m.body}
		for n := r.short(); n > 0 && r.err == nil; n-- {
			r.string()
			r.value()
		}
		if r.err != nil {
			return m, r.err
		}
		m.body, flags = r.b, flags&^0x04
	}
	if flags&0x02 != 0 {
		return m, cqlInvalid("The simulator does not trace requests.")
	}
	if flags != 0 {
		return m, cqlProtocolError("The simulator does not support the flags 0x%02x: it offers no compression.", flags)
	}
	return m, nil
}

func (s *cqlSession) answer(m *cqlMessage, w *cqlWriter) (byte, error) {
	r := &cqlReader{b: m.body}
	switch {
	case m.opcode == cqlOpOptions:
		w.short(3)
		for _, option := range [][]string{{"CQL_VERSION", cqlVersion}, {"COMPRESSION"}, {"PROTOCOL_VERSIONS", "3/v3", "4/v4"}} {
			w.string(option[0])
			w.short(len(option) - 1)
			for _, value := range option[1:] {
				w.string(value)
			}
		}
		return cqlOpSupported, nil
	case m.opcode == cqlOpStartup && !s.started:
		options := r.stringMap()
		if r.err != nil || !strings.HasPrefix(options["CQL_VERSION"], "3.") {
			return 0, cqlProtocolError("STARTUP needs CQL_VERSION; the simulator has %s.", cqlVersion)
		}
		if options["COMPRESSION"] != "" {
			return 0, cqlProtocolError("The simulator offers no compression.")
		}
		s.started = true
		w.string("org.apache.cassandra.auth.PasswordAuthenticator")
		return cqlOpAuthenticate, nil
	case m.opcode == cqlOpAuthResponse && s.started && !s.signed:
		return s.signIn(r.value().data, w)
	case !s.signed:
		return 0, cqlProtocolError("The client has to sign in first.")
	}
	q, err := s.c.caller()
	if err != nil {
		return 0, errCQLSignIn
	}
	switch m.opcode {
	case cqlOpRegister:
		for n := r.short(); n > 0 && r.err == nil; n-- {
			if event := r.string(); !slices.Contains([]string{"TOPOLOGY_CHANGE", "STATUS_CHANGE", "SCHEMA_CHANGE"}, event) {
				return 0, cqlProtocolError("There is no event %.100q.", event)
			}
		}
		return cqlOpReady, r.err // the documentation says that no event is ever sent
	case cqlOpPrepare:
		return cqlOpResult, s.prepare(q, string(r.take(r.int())), r, w)
	}
	var out *cqlResult
	switch m.opcode {
	case cqlOpQuery:
		text := string(r.take(r.int()))
		out, err = s.run(q, s.keyspace, text, r)
	case cqlOpExecute:
		id := r.take(r.short())
		keyspace, text, known := cqlPrepared(id)
		if !known {
			return 0, cqlUnprepared(id)
		}
		out, err = s.run(q, keyspace, text, r)
	case cqlOpBatch:
		out, err = s.batch(q, r)
	default:
		return 0, cqlProtocolError("The simulator does not know the message 0x%02x.", m.opcode)
	}
	if err != nil {
		return 0, err
	}
	if w.result(out); w.over {
		return 0, errCQLAnswer
	}
	if out.read { // a write is stored by now, and its answer small
		if err := s.keep(len(w.b) - len(out.body.b)); err != nil {
			return 0, err
		}
	}
	return cqlOpResult, nil
}

// The identifier of a prepared statement is the statement itself with the
// keyspace it was prepared in, so nothing is kept for it and it stays valid.
func cqlPrepared(id []byte) (keyspace, text string, known bool) {
	return strings.Cut(string(id), "\x00")
}

func cqlUnprepared(id []byte) *cqlError {
	w := &cqlWriter{}
	w.short(len(id))
	return &cqlError{code: 0x2500, text: "The statement was not prepared here.", after: append(w.b, id...)}
}

func (s *cqlSession) prepare(q *request, text string, r *cqlReader, w *cqlWriter) error {
	if r.err != nil {
		return r.err
	}
	stmt, err := s.parse(text)
	if err != nil {
		return err
	}
	if !slices.Contains([]string{"SELECT", "INSERT", "UPDATE", "DELETE", "BATCH"}, stmt.verb) {
		return cqlInvalid("The simulator prepares SELECT, INSERT, UPDATE, DELETE and BATCH only.")
	}
	id := s.keyspace + "\x00" + text
	if len(id) > cqlMaxPrepared {
		return cqlInvalid("The simulator prepares statements of at most %d bytes.", cqlMaxPrepared-len(s.keyspace)-1)
	}
	p, err := s.planner(q, s.keyspace).plan(stmt, make([]cqlColumn, stmt.markers))
	if err != nil {
		return err
	}
	w.int(4)
	w.short(len(id))
	w.write([]byte(id))
	w.metadata(p.at, p.marks, nil, true)
	w.metadata(p.at, p.answer, nil, false)
	return s.written(w)
}

func (s *cqlSession) planner(q *request, keyspace string) *cqlPlanner {
	return &cqlPlanner{s: s, q: q, keyspace: keyspace, tables: map[string]*cqlTable{}}
}

// env gives the bind markers their values.
func (s *cqlSession) env(marks []cqlColumn, values []cqlBound, names []string) (*cqlEnv, error) {
	env := &cqlEnv{values: values, now: s.c.e.cfg.Now()}
	if names != nil {
		env.values = nil
		of := map[string]cqlBound{}
		for i, name := range names {
			of[name] = values[i]
		}
		for _, mark := range marks {
			value, given := of[mark.name]
			if !given {
				return nil, cqlInvalid("There is no value for the bind marker %s.", mark.name)
			}
			env.values = append(env.values, value)
		}
	}
	if len(env.values) != len(marks) {
		return nil, cqlMarkers(len(marks), len(values))
	}
	size, kept := 0, 0
	for i, mark := range marks {
		n := len(env.values[i].data)
		if size += n; mark.t.items != nil {
			n *= cqlPerElement
		}
		kept += n
	}
	if size > cqlMaxMessage { // a name can stand for many markers
		return nil, cqlInvalid("The values of all bind markers have at most %d bytes in the simulator.", cqlMaxMessage)
	}
	return env, s.keep(kept)
}

// run runs one statement; r still holds its options.
func (s *cqlSession) run(q *request, keyspace, text string, r *cqlReader) (*cqlResult, error) {
	if r.err != nil {
		return nil, r.err
	}
	stmt, err := s.parse(text)
	if err != nil {
		return nil, err
	}
	o := r.options(stmt.markers)
	if r.err != nil {
		return nil, r.err
	}
	switch stmt.verb {
	case "USE":
		return s.use(q, stmt.keyspace)
	case "SELECT", "INSERT", "UPDATE", "DELETE", "BATCH":
	default:
		return cqlChangeSchema(s, q, stmt, keyspace)
	}
	p, err := s.planner(q, keyspace).plan(stmt, make([]cqlColumn, stmt.markers))
	if err != nil {
		return nil, err
	}
	env, err := s.env(p.marks, o.values, o.names)
	if err != nil {
		return nil, err
	}
	if stmt.verb == "SELECT" {
		if err := cqlLevel(o.level, "ONE", "LOCAL_ONE", "LOCAL_QUORUM"); err != nil {
			return nil, err
		}
		return p.read(s, q, env, o.page, o.state)
	}
	if err := cqlLevel(o.level, "LOCAL_QUORUM"); err != nil {
		return nil, err
	}
	parts := []*cqlPlan{p}
	if stmt.verb == "BATCH" {
		parts = p.parts
	}
	changes := []*cqlChange{}
	for _, part := range parts {
		change, err := part.change(env)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	return s.write(changes, stmt.verb != "BATCH" || stmt.unlogged, env.now)
}

func (s *cqlSession) write(changes []*cqlChange, unlogged bool, now time.Time) (*cqlResult, error) {
	if len(changes) == 0 {
		return &cqlResult{kind: 1}, nil
	}
	if err := cqlBatch(changes, unlogged); err != nil {
		return nil, err
	}
	return cqlWrite(s, changes, now.Unix())
}

// batch runs a BATCH message, whose statements have values of their own.
func (s *cqlSession) batch(q *request, r *cqlReader) (*cqlResult, error) {
	kind, count := r.byte(), r.short()
	if kind > 1 {
		return nil, cqlInvalid("The simulator does not write counters.")
	}
	if count > cqlMaxLogged || kind == 1 && count > cqlMaxUnlogged {
		return nil, cqlInvalid("A batch has at most %d statements, or %d when it is unlogged.", cqlMaxLogged, cqlMaxUnlogged)
	}
	planner := s.planner(q, s.keyspace)
	changes := []*cqlChange{}
	now := s.c.e.cfg.Now()
	for range count {
		text := ""
		if planner.keyspace = s.keyspace; r.byte() == 0 {
			text = string(r.take(r.int()))
		} else {
			id := r.take(r.short())
			known := false
			if planner.keyspace, text, known = cqlPrepared(id); !known {
				return nil, cqlUnprepared(id)
			}
		}
		if r.err != nil {
			return nil, r.err
		}
		stmt, err := s.parse(text)
		if err != nil {
			return nil, err
		}
		values, _ := r.values(false, stmt.markers)
		if r.err != nil {
			return nil, r.err
		}
		if !slices.Contains([]string{"INSERT", "UPDATE", "DELETE"}, stmt.verb) {
			return nil, cqlInvalid("A batch has INSERT, UPDATE and DELETE statements only.")
		}
		p, err := planner.plan(stmt, make([]cqlColumn, stmt.markers))
		if err != nil {
			return nil, err
		}
		env, err := s.env(p.marks, values, nil)
		if err != nil {
			return nil, err
		}
		env.now = now
		change, err := p.change(env)
		if err != nil {
			return nil, err
		}
		changes = append(changes, change)
	}
	level := r.short()
	if flags := r.byte(); flags&^0x30 != 0 {
		return nil, cqlProtocolError("The simulator does not support the batch flags 0x%02x.", flags)
	}
	if r.err != nil {
		return nil, r.err
	}
	if err := cqlLevel(level, "LOCAL_QUORUM"); err != nil {
		return nil, err
	}
	return s.write(changes, kind == 1, now)
}

func (s *cqlSession) use(q *request, keyspace string) (*cqlResult, error) {
	if err := cqlAllow(q, "Select", q.keyspacesTableARN("system_schema", "keyspaces")); err != nil {
		return nil, err
	}
	names, err := s.names("keyspace")
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(names, func(name []string) bool { return name[0] == keyspace }) {
		return nil, cqlInvalid("Keyspace '%.100s' does not exist", keyspace)
	}
	s.keyspace = keyspace
	return &cqlResult{kind: 3, names: []string{keyspace}}, nil
}

// signIn verifies the answer to AUTHENTICATE: SASL PLAIN, or the first of the
// two messages of the SigV4 plugin of Amazon Keyspaces.
func (s *cqlSession) signIn(token []byte, w *cqlWriter) (byte, error) {
	var identity PortIdentity
	var err error
	parts := strings.Split(string(token), "\x00")
	switch {
	case s.nonce != "":
		identity, err = s.sigV4(string(token))
	case string(token) == "SigV4\x00\x00":
		s.nonce = hex.EncodeToString(cqlRandom(16))
		w.bytes([]byte("nonce=" + s.nonce))
		return cqlOpAuthChallenge, nil
	case len(parts) == 3 && parts[0] == "" && parts[1] != "":
		identity, err = s.c.password(parts[1], parts[2])
	default:
		err = errPortSignIn
	}
	if err != nil {
		return 0, errCQLSignIn
	}
	s.signed = true
	s.c.signIn(identity)
	w.bytes(nil)
	return cqlOpAuthSuccess, nil
}

// sigV4 verifies the signature of the nonce that this connection was sent. The
// plugin signs a time with milliseconds, which PortIdentities.Signed does not
// read, so the signature is computed here from the secret, which the client
// proves to know. A session token in the answer is not compared.
// https://github.com/aws/aws-sigv4-auth-cassandra-python-driver-plugin
func (s *cqlSession) sigV4(answer string) (PortIdentity, error) {
	fields := map[string]string{}
	for _, field := range strings.Split(answer, ",") {
		name, value, _ := strings.Cut(field, "=")
		fields[name] = value
	}
	at, err := time.Parse("2006-01-02T15:04:05.000Z", fields["amzdate"])
	if age := s.c.e.cfg.Now().Sub(at); err != nil || age > 15*time.Minute || age < -5*time.Minute {
		return PortIdentity{}, errPortSignIn
	}
	secret, identity, err := s.c.e.cfg.Ports.identities.Key(s.c.ctx, fields["access_key"])
	if err != nil {
		return PortIdentity{}, err
	}
	hash := func(text string) string {
		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:])
	}
	scope := at.Format("20060102") + "/" + s.c.target.region + "/cassandra/aws4_request"
	canonical := "PUT\n/authenticate\nX-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + url.QueryEscape(fields["access_key"]+"/"+scope) +
		"&X-Amz-Date=" + url.QueryEscape(fields["amzdate"]) + "&X-Amz-Expires=900\nhost:cassandra\n\nhost\n" + hash(s.nonce)
	sum := []byte("AWS4" + secret)
	for _, part := range append(strings.Split(scope, "/"), "AWS4-HMAC-SHA256\n"+fields["amzdate"]+"\n"+scope+"\n"+hash(canonical)) {
		mac := hmac.New(sha256.New, sum)
		mac.Write([]byte(part))
		sum = mac.Sum(nil)
	}
	signature, err := hex.DecodeString(fields["signature"])
	if err != nil || secret == "" || !hmac.Equal(signature, sum) {
		return PortIdentity{}, errPortSignIn
	}
	return identity, nil
}
