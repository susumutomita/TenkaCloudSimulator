package catalog

import (
	"bufio"
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// The RESP protocol of Redis OSS and Valkey, for the caches of Amazon
// ElastiCache and Amazon MemoryDB. Only arrays of bulk strings are read, which
// is what clients send; a browser cannot be made to send one.

const (
	redisMaxCommand = 1 << 20 // bytes of one command
	redisMaxArgs    = 10_000
	redisMaxQueued  = 1000    // commands between MULTI and EXEC, and watched keys
	redisMaxKept    = 4 << 20 // bytes of both
	redisPerItem    = 48      // bytes that each argument or key takes besides its text
	redisMaxReply   = 64 << 20
	redisDatabases  = 16
)

// Replies. A string is a bulk string, nil the null, int64 an integer and
// []any an array.
type (
	redisStatus string
	redisError  string
	redisMap    []any // keys and values in turn
	redisSet    []any
	redisNone   struct{} // the null array
	redisRaw    [][]byte // written already
	redisScores struct { // members with their scores
		members [][]byte
		scores  []float64
	}
)

var redisOK = redisStatus("OK")

func redisNumber(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case f == 0 || math.Abs(f) >= 1e-5 && math.Abs(f) < 1e21:
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

type redisWriter struct {
	*bufio.Writer
	resp3 bool
}

func (w *redisWriter) head(kind byte, n int) {
	_ = w.WriteByte(kind)
	_, _ = w.WriteString(strconv.Itoa(n) + "\r\n")
}

// reply writes v. An error of the writer stays until Flush.
func (w *redisWriter) reply(v any) {
	line := func(kind, text string) { _, _ = w.WriteString(kind + text + "\r\n") }
	list := func(kind byte, n int, items []any) {
		w.head(kind, n)
		for _, item := range items {
			w.reply(item)
		}
	}
	switch v := v.(type) {
	case nil:
		line(map[bool]string{true: "_", false: "$-1"}[w.resp3], "")
	case redisNone:
		line(map[bool]string{true: "_", false: "*-1"}[w.resp3], "")
	case redisStatus:
		line("+", string(v))
	case redisError:
		line("-", strings.NewReplacer("\r", " ", "\n", " ").Replace(string(v)))
	case int64:
		line(":", strconv.FormatInt(v, 10))
	case float64:
		if w.resp3 {
			line(",", redisNumber(v))
		} else {
			w.reply(redisNumber(v))
		}
	case string:
		w.head('$', len(v))
		line(v, "")
	case []byte:
		w.head('$', len(v))
		_, _ = w.Write(v)
		line("", "")
	case redisRaw:
		for _, part := range v {
			_, _ = w.Write(part)
		}
	case []any:
		list('*', len(v), v)
	case redisSet:
		list(map[bool]byte{true: '~', false: '*'}[w.resp3], len(v), v)
	case redisMap:
		if w.resp3 {
			list('%', len(v)/2, v)
		} else {
			list('*', len(v), v)
		}
	case redisScores:
		items := make([]any, 0, 2*len(v.members))
		for i, member := range v.members {
			if w.resp3 {
				items = append(items, []any{member, v.scores[i]})
			} else {
				items = append(items, member, v.scores[i])
			}
		}
		w.reply(items)
	default:
		panic(fmt.Sprintf("no RESP type for %T", v))
	}
}

var errRedisProtocol = errors.New("the client broke the protocol")

func redisLength(in *bufio.Reader, kind byte, most int) (int, error) {
	line, err := in.ReadSlice('\n') // at most the reader's buffer
	if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
		return 0, err
	}
	n, bad := 0, len(line) < 4 || line[0] != kind || line[len(line)-2] != '\r'
	if !bad {
		n, err = strconv.Atoi(string(line[1 : len(line)-2]))
	}
	if bad || err != nil || n < 0 || n > most {
		return 0, errRedisProtocol
	}
	return n, nil
}

func redisCommandFrom(in *bufio.Reader) ([][]byte, error) {
	count, err := redisLength(in, '*', redisMaxArgs)
	if err != nil {
		return nil, err
	}
	left, args := redisMaxCommand, [][]byte{}
	for range count {
		size, err := redisLength(in, '$', left)
		if err != nil {
			return nil, err
		}
		arg := make([]byte, size+2)
		if _, err := io.ReadFull(in, arg); err != nil {
			return nil, err
		}
		if !bytes.HasSuffix(arg, []byte("\r\n")) {
			return nil, errRedisProtocol
		}
		left -= size
		args = append(args, arg[:size])
	}
	return args, nil
}

// redisUser is what a service admitted a client as.
type redisUser struct {
	name     string
	identity PortIdentity
	// The identity may connect while it is allowed action on all resources.
	action    string
	resources []string
	until     time.Time // zero for no limit
	// access reads what the user may do now, inside the transaction of a
	// command. An error means that the user is gone.
	access func(tx *sql.Tx, cache row) (*redisAccess, error)
}

// redisEndpoint is one cache behind a port.
type redisEndpoint struct {
	cache   row
	engine  string
	version string
	cluster bool // the client has to follow cluster mode
	signIn  func(c *portClient, user, credential string) (*redisUser, error)
}

type redisSession struct {
	*redisEndpoint
	c       *portClient
	out     *redisWriter
	user    *redisUser
	id      int64
	name    string
	db      int
	queued  [][][]byte
	multi   bool
	aborted bool
	watched map[redisKey]bool // whether the key existed
	touched atomic.Bool       // a watched key was written
	kept    int               // bytes of queued and watched
	ended   bool
}

// serve answers commands until the client leaves.
func (end *redisEndpoint) serve(c *portClient) {
	in := bufio.NewReaderSize(c, 16<<10)
	s := &redisSession{redisEndpoint: end, c: c, out: &redisWriter{Writer: bufio.NewWriter(c)}, id: c.number}
	defer s.unwatch()
	for !s.ended {
		args, err := redisCommandFrom(in)
		if err != nil {
			if errors.Is(err, errRedisProtocol) {
				s.out.reply(redisError("ERR Protocol error: send at most 10000 arguments and 1 MB per command, as RESP arrays of bulk strings."))
				_ = s.out.Flush()
			}
			return
		}
		if len(args) == 0 {
			continue
		}
		s.out.reply(s.answer(args))
		s.c.holds(s.kept)
		// A client that sent several commands at once reads after the last one.
		if in.Buffered() == 0 && s.out.Flush() != nil {
			return
		}
	}
	_ = s.out.Flush()
}

// answer runs one command, or queues it after MULTI.
func (s *redisSession) answer(args [][]byte) any {
	name := strings.ToLower(string(args[0]))
	command := redisCommands[name]
	refuse := func(reply any) any {
		s.aborted = s.multi
		return reply
	}
	switch {
	case command == nil:
		return refuse(redisError(fmt.Sprintf("ERR unknown command '%.128s': the simulator does not serve it", args[0])))
	case !command.takes(len(args)):
		return refuse(redisArity(args))
	case s.user == nil && !command.open:
		return redisError("NOAUTH Authentication required.")
	case s.user != nil && !s.user.until.IsZero() && time.Now().After(s.user.until):
		s.ended = true
		return redisError("ERR An IAM authenticated connection ends after 12 hours.")
	case s.multi && command.open && name != "quit":
		return refuse(redisError("ERR Command not allowed inside a transaction"))
	case s.multi && command.outside != "":
		return command.outside
	case command.direct != nil:
		return command.direct(s, args)
	case !s.multi:
		return s.transact(func(t *redisTx) { t.writer.reply(t.run(args)) })
	}
	kept := s.kept
	for _, arg := range args {
		kept += len(arg) + redisPerItem
	}
	if len(s.queued) == redisMaxQueued || kept > redisMaxKept || !s.c.holds(kept) {
		return refuse(redisError(fmt.Sprintf("ERR The simulator queues at most 1000 commands and 4 MB, and %d MB for all connections together.", portMaxHeld>>20)))
	}
	if refusal := s.permits(args); refusal != nil {
		return refuse(refusal)
	}
	s.queued, s.kept = append(s.queued, args), kept
	return redisStatus("QUEUED")
}

// permits returns the refusal of a command that the session may not run now, or nil.
func (s *redisSession) permits(args [][]byte) (refusal any) {
	if failed, bad := s.transact(func(t *redisTx) { refusal = t.refuses(args) }).(redisError); bad {
		return failed
	}
	return refusal
}

// transact answers with what run answers in one transaction. When the store
// fails or a limit ends the transaction, nothing is kept and the reply says so.
func (s *redisSession) transact(run func(*redisTx)) any {
	// Both checks read the store, so they come before the transaction.
	if refusal := s.refused(s.user); refusal != nil {
		s.ended = true
		return refusal
	}
	db := s.db
	var replies redisReplies
	err := s.c.owned(s.cache, func(tx *sql.Tx, cache row) error {
		access, err := s.user.access(tx, cache)
		if err != nil {
			return err
		}
		replies.t = &redisTx{redisSession: s, tx: tx, now: s.c.e.cfg.Now().UnixMilli(), access: access,
			writer: &redisWriter{Writer: bufio.NewWriter(&replies), resp3: s.out.resp3}}
		run(replies.t)
		_ = replies.t.writer.Flush()
		if replies.t.err == nil {
			replies.t.tell()
		}
		return replies.t.err
	})
	if err == nil {
		return replies.parts
	}
	s.db = db
	switch {
	case errors.Is(err, errPortGone) || errors.Is(err, errRedisUser):
		s.ended = true
		return redisError("NOAUTH " + err.Error())
	case errors.Is(err, errRedisLimit):
		return redisError("ERR " + err.Error())
	}
	return redisError("ERR The simulator could not use its store; nothing was changed.")
}

var (
	errRedisUser  = errors.New("the user may not use this cache")
	errRedisLimit = errors.New("nothing was changed: in the simulator, a command or EXEC")
	errRedisWork  = fmt.Errorf("%w reads and writes at most %d MB of values", errRedisLimit, redisMaxWork>>20)
	errRedisTime  = fmt.Errorf("%w takes at most %d seconds", errRedisLimit, portTransaction/time.Second)
	errRedisReply = fmt.Errorf("%w replies with at most %d MB, and the replies that clients have not read with at most %d MB", errRedisLimit, redisMaxReply>>20, portMaxHeld>>20)
)

// redisReplies is where the writer of a transaction writes to. All replies have
// to fit before anything is committed, so that a client never gets half an
// answer; one that grows too large or takes too long undoes the transaction.
type redisReplies struct {
	t     *redisTx
	parts redisRaw
	size  int
}

func (w *redisReplies) Write(p []byte) (int, error) {
	w.size += len(p)
	if w.size > redisMaxReply || !w.t.c.holds(w.t.kept+w.size) {
		w.t.fail(errRedisReply)
	}
	if w.t.over() {
		return 0, w.t.err
	}
	w.parts = append(w.parts, bytes.Clone(p))
	return len(p), nil
}

// refuses returns the error of a command that the user or the cluster mode
// does not allow, or nil.
func (t *redisTx) refuses(args [][]byte) any {
	command := redisCommands[strings.ToLower(string(args[0]))]
	if refusal := t.access.refuses(command, args, t.over); refusal != "" {
		return redisError(refusal)
	}
	if t.cluster && !redisOneSlot(command.keys(args)) {
		return redisCrossSlot
	}
	return nil
}

// run answers one command. What a command changed before it was refused is
// undone, because EXEC keeps what the other commands did.
func (t *redisTx) run(args [][]byte) any {
	if refusal := t.refuses(args); refusal != nil {
		return refusal
	}
	command := redisCommands[strings.ToLower(string(args[0]))]
	if !slices.Contains(command.categories, "write") {
		return command.run(t, args)
	}
	if !t.expired { // before the savepoint, so that a refused command leaves it done
		t.exec("DELETE FROM aws_catalog_redis WHERE expires_ms<=?", t.now) // of all caches, because one that is not used would keep its share
		t.expired = true
	}
	before, written := t.usage, len(t.written)
	t.exec("SAVEPOINT command")
	reply := command.run(t, args)
	if _, refused := reply.(redisError); refused {
		t.exec("ROLLBACK TO command")
		t.usage, t.written = before, t.written[:written]
	}
	t.exec("RELEASE command")
	return reply
}

// refused checks the credential of a user again and whether it may connect.
func (s *redisSession) refused(user *redisUser) any {
	q, err := s.c.acting(user.identity)
	if err != nil {
		return redisError("NOAUTH The credentials of the connection are no longer valid.")
	}
	for _, resource := range user.resources {
		if err := q.authorizeAction(user.action, resource); err != nil {
			return redisError("NOPERM The identity needs " + user.action + " on " + resource)
		}
	}
	return nil
}

func (s *redisSession) signInAs(user, credential string) any {
	admitted, err := s.signIn(s.c, user, credential)
	if err != nil {
		return redisError("WRONGPASS invalid username-password pair or user is disabled.")
	}
	if refusal := s.refused(admitted); refusal != nil {
		return refusal
	}
	if err := s.c.owned(s.cache, func(tx *sql.Tx, cache row) error {
		_, err := admitted.access(tx, cache)
		return err
	}); err != nil {
		return redisError("WRONGPASS " + err.Error())
	}
	s.user = admitted
	s.c.signIn(admitted.identity)
	return redisOK
}

func redisAuth(s *redisSession, args [][]byte) any {
	if len(args) > 3 {
		return redisError("ERR syntax error")
	}
	user := "default"
	if len(args) == 3 {
		user = string(args[1])
	}
	return s.signInAs(user, string(args[len(args)-1]))
}

func redisHello(s *redisSession, args [][]byte) any {
	protocol := int64(2)
	if s.out.resp3 {
		protocol = 3
	}
	if len(args) > 1 {
		version, ok := redisInt(args[1])
		if !ok || version != 2 && version != 3 {
			return redisError("NOPROTO unsupported protocol version")
		}
		protocol = version
	}
	name, named := []byte{}, false
	for i := 2; i < len(args); i++ {
		switch option := strings.ToLower(string(args[i])); {
		case option == "auth" && i+2 < len(args):
			if refusal, bad := s.signInAs(string(args[i+1]), string(args[i+2])).(redisError); bad {
				return refusal
			}
			i += 2
		case option == "setname" && i+1 < len(args):
			name, named = args[i+1], true
			i++
		default:
			return redisError("ERR Syntax error in HELLO option '" + option + "'")
		}
	}
	if s.user == nil {
		return redisError("NOAUTH HELLO must be called with the client already authenticated, otherwise the HELLO <proto> AUTH <user> <pass> option can be used to authenticate the client and select the RESP protocol version at the same time")
	}
	if named {
		if refusal := s.rename(name); refusal != nil {
			return refusal
		}
	}
	s.out.resp3 = protocol == 3
	return redisMap{"server", s.engine, "version", s.version, "proto", protocol, "id", s.id, "mode", s.mode(), "role", "master", "modules", []any{}}
}

func (s *redisSession) rename(name []byte) any {
	if len(name) > 1024 {
		return redisError("ERR The simulator keeps client names of at most 1024 bytes.")
	}
	if slices.ContainsFunc(name, func(b byte) bool { return b < '!' || b > '~' }) {
		return redisError("ERR Client names cannot contain spaces, newlines or special characters.")
	}
	s.name = string(name)
	return nil
}

func (s *redisSession) mode() string {
	if s.cluster {
		return "cluster"
	}
	return "standalone"
}

func redisQuit(s *redisSession, _ [][]byte) any {
	s.ended = true
	return redisOK
}

func redisMulti(t *redisTx, _ [][]byte) any {
	t.multi = true
	return redisOK
}

// endMulti forgets the queued commands and the watched keys.
func (s *redisSession) endMulti() {
	s.queued, s.multi, s.aborted = nil, false, false
	s.unwatch()
	s.kept = 0
}

func redisDiscard(s *redisSession, args [][]byte) any {
	if !s.multi {
		return redisError("ERR DISCARD without MULTI")
	}
	if refusal := s.permits(args); refusal != nil {
		s.aborted = true
		return refusal
	}
	s.endMulti()
	return redisOK
}

func redisExec(s *redisSession, args [][]byte) any {
	if !s.multi {
		return redisError("ERR EXEC without MULTI")
	}
	defer s.endMulti()
	var keys [][]byte
	for _, queued := range s.queued {
		keys = append(keys, redisCommands[strings.ToLower(string(queued[0]))].keys(queued)...)
	}
	if s.cluster && !redisOneSlot(keys) {
		return redisCrossSlot
	}
	if s.aborted {
		return redisError("EXECABORT Transaction discarded because of previous errors.")
	}
	s.multi = false
	return s.transact(func(t *redisTx) {
		if refusal, refused := t.refuses(args).(redisError); refused {
			t.writer.reply("EXECABORT Transaction discarded because of: " + refusal)
			return
		}
		changed := s.touched.Load()
		for key, existed := range s.watched {
			changed = changed || existed && t.look(key) == nil // it expired or was flushed
		}
		if changed {
			t.writer.reply(redisNone{})
			return
		}
		t.writer.head('*', len(s.queued))
		for _, queued := range s.queued {
			if t.over() {
				return
			}
			t.writer.reply(t.run(queued))
		}
	})
}

func redisUnwatch(s *redisTx, _ [][]byte) any {
	s.unwatch()
	s.kept = 0
	return redisOK
}

func redisSelect(s *redisTx, args [][]byte) any {
	n, ok := redisInt(args[1])
	switch {
	case !ok:
		return redisNotInteger
	case s.cluster && n != 0:
		return redisError("ERR SELECT is not allowed in cluster mode")
	case n < 0 || n >= redisDatabases:
		return redisError("ERR DB index is out of range")
	}
	s.db = redisSize(n)
	return redisOK
}

func redisClient(s *redisTx, args [][]byte) any {
	switch sub := strings.ToLower(string(args[1])); {
	case sub == "id" && len(args) == 2:
		return s.id
	case sub == "getname" && len(args) == 2 && s.name == "":
		return nil
	case sub == "getname" && len(args) == 2:
		return s.name
	case sub == "setname" && len(args) == 3:
		return redisOr(s.rename(args[2]), redisOK)
	case sub == "setinfo" && len(args) == 4:
		return redisOK // the library's name, which nothing shows
	}
	return redisError("ERR unknown subcommand '" + string(args[1]) + "' or wrong number of arguments: the simulator serves CLIENT ID, GETNAME, SETNAME and SETINFO")
}

func (s *redisSession) address() (string, int64) {
	local := s.c.LocalAddr().(*net.TCPAddr)
	return local.IP.String(), int64(local.Port)
}

func (s *redisSession) node() string { return fmt.Sprintf("%040x", s.cache.Seq) }

// redisCluster describes the one node that holds every slot. The shards that a
// cluster was created with share it.
func redisCluster(s *redisTx, args [][]byte) any {
	if !s.cluster {
		return redisError("ERR This instance has cluster support disabled")
	}
	host, port := s.address()
	last := int64(redisSlots - 1)
	switch sub := strings.ToLower(string(args[1])); {
	case sub == "slots" && len(args) == 2:
		return []any{[]any{int64(0), last, []any{host, port, s.node(), []any{}}}}
	case sub == "shards" && len(args) == 2:
		portKind := map[bool]string{true: "tls-port", false: "port"}[s.c.target.secure]
		return []any{redisMap{"slots", []any{int64(0), last}, "nodes", []any{redisMap{"id", s.node(), portKind, port, "ip", host, "endpoint", host, "role", "master", "replication-offset", int64(0), "health", "online"}}}}
	case sub == "nodes" && len(args) == 2:
		return fmt.Sprintf("%s %s:%d@0 myself,master - 0 0 1 connected 0-%d\n", s.node(), host, port, last)
	case sub == "info" && len(args) == 2:
		return fmt.Sprintf("cluster_enabled:1\r\ncluster_state:ok\r\ncluster_slots_assigned:%d\r\ncluster_slots_ok:%[1]d\r\ncluster_slots_pfail:0\r\ncluster_slots_fail:0\r\ncluster_known_nodes:1\r\ncluster_size:1\r\ncluster_current_epoch:1\r\ncluster_my_epoch:1\r\n", redisSlots)
	case sub == "myid" && len(args) == 2:
		return s.node()
	case sub == "keyslot" && len(args) == 3:
		return int64(redisSlot(args[2]))
	}
	return redisError("ERR unknown subcommand '" + string(args[1]) + "' or wrong number of arguments: the simulator serves CLUSTER SLOTS, SHARDS, NODES, INFO, MYID and KEYSLOT")
}

func redisInfo(s *redisTx, _ [][]byte) any {
	cluster := 0
	if s.cluster {
		cluster = 1
	}
	return fmt.Sprintf("# Server\r\nserver_name:%s\r\nredis_version:%s\r\nredis_mode:%s\r\n\r\n# Replication\r\nrole:master\r\nconnected_slaves:0\r\n\r\n# Cluster\r\ncluster_enabled:%d\r\n", s.engine, s.version, s.mode(), cluster)
}

func redisACL(s *redisTx, args [][]byte) any {
	if len(args) == 2 && strings.EqualFold(string(args[1]), "whoami") {
		return s.user.name
	}
	return redisError("ERR the simulator serves ACL WHOAMI only")
}

const (
	redisSlots     = 16384
	redisCrossSlot = redisError("CROSSSLOT Keys in request don't hash to the same slot")
)

// redisSlot is the CRC-16/XMODEM of the key, or of its hash tag, modulo the slots.
func redisSlot(key []byte) int {
	if _, rest, open := bytes.Cut(key, []byte("{")); open {
		if tag, _, closed := bytes.Cut(rest, []byte("}")); closed && len(tag) > 0 {
			key = tag
		}
	}
	crc := uint16(0)
	for _, b := range key {
		crc ^= uint16(b) << 8
		for range 8 {
			high := crc&0x8000 != 0
			crc <<= 1
			if high {
				crc ^= 0x1021
			}
		}
	}
	return int(crc) % redisSlots
}

func redisOneSlot(keys [][]byte) bool {
	first := -1
	for _, key := range keys {
		slot := redisSlot(key)
		if first >= 0 && slot != first {
			return false
		}
		first = slot
	}
	return true
}
