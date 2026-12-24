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
	"time"
)

// The RESP protocol of Redis OSS and Valkey, for the caches of Amazon
// ElastiCache and Amazon MemoryDB. Only arrays of bulk strings are read, which
// is what clients send; a browser cannot be made to send one.

const (
	redisMaxCommand = 1 << 20 // bytes of one command
	redisMaxArgs    = 10_000
	redisMaxQueued  = 1000    // commands between MULTI and EXEC
	redisMaxPending = 4 << 20 // bytes of these commands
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
		w.reply(string(v))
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
	signIn  func(c *portClient, user, password string) (*redisUser, error)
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
	pending int // bytes of queued
	multi   bool
	aborted bool
	watched map[string]int64 // database and key to version, 0 for no key
	ended   bool
}

// serveRedis answers commands until the client leaves.
func (end *redisEndpoint) serve(c *portClient) {
	in := bufio.NewReaderSize(c, 16<<10)
	s := &redisSession{redisEndpoint: end, c: c, out: &redisWriter{Writer: bufio.NewWriter(c)}, id: c.number}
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
	refuse := func(text string) any {
		s.aborted = s.multi
		return redisError(text)
	}
	switch {
	case command == nil:
		return refuse(fmt.Sprintf("ERR unknown command '%.128s': the simulator does not serve it", args[0]))
	case len(args) != command.arity && (command.arity > 0 || len(args) < -command.arity):
		return refuse("ERR wrong number of arguments for '" + name + "' command")
	case s.user == nil && !command.open:
		return redisError("NOAUTH Authentication required.")
	case s.user != nil && !s.user.until.IsZero() && time.Now().After(s.user.until):
		s.ended = true
		return redisError("ERR An IAM authenticated connection ends after 12 hours.")
	case s.multi && command.alone:
		return refuse("ERR Command not allowed inside a transaction")
	case command.direct != nil:
		return command.direct(s, args)
	case !s.multi:
		return s.run([][][]byte{args}, nil)[0]
	}
	for _, arg := range args {
		s.pending += len(arg)
	}
	if len(s.queued) == redisMaxQueued || s.pending > redisMaxPending {
		return refuse("ERR The simulator queues at most 1000 commands and 4 MB.")
	}
	s.queued = append(s.queued, args)
	return redisStatus("QUEUED")
}

// run executes commands in one transaction. Each reply is the command's own
// answer or refusal; when the store fails nothing is kept and all replies say so.
func (s *redisSession) run(commands [][][]byte, unless func(*redisTx) bool) []any {
	failed := func(text string) []any {
		return slices.Repeat([]any{redisError(text)}, len(commands))
	}
	// Both checks read the store, so they come before the transaction.
	if refusal := s.refused(s.user); refusal != nil {
		s.ended = true
		return failed(string(refusal.(redisError)))
	}
	var replies []any
	err := s.c.e.owned(s.cache, func(tx *sql.Tx, cache row) error {
		access, err := s.user.access(tx, cache)
		if err != nil {
			return err
		}
		t := &redisTx{redisSession: s, tx: tx, now: s.c.e.cfg.Now().UnixMilli()}
		if unless != nil && unless(t) {
			return t.err
		}
		for _, args := range commands {
			command := redisCommands[strings.ToLower(string(args[0]))]
			if refusal := access.refuses(command, args); refusal != "" {
				replies = append(replies, redisError(refusal))
				continue
			}
			if s.cluster && !redisOneSlot(command.keys(args)) {
				replies = append(replies, redisError("CROSSSLOT Keys in request don't hash to the same slot"))
				continue
			}
			replies = append(replies, command.run(t, args))
			if t.err != nil {
				return t.err
			}
		}
		return nil
	})
	switch {
	case errors.Is(err, errPortGone) || errors.Is(err, errRedisUser):
		s.ended = true
		return failed("NOAUTH " + err.Error())
	case errors.Is(err, errRedisWork):
		return failed("ERR " + err.Error())
	}
	if err != nil {
		return failed("ERR The simulator could not use its store; nothing was changed.")
	}
	return replies
}

var (
	errRedisUser = errors.New("the user may not use this cache")
	errRedisWork = fmt.Errorf("a command or EXEC reads and writes at most %d MB of values in the simulator; nothing was changed", redisMaxWork>>20)
)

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

func (s *redisSession) signInAs(user, password string) any {
	admitted, err := s.signIn(s.c, user, password)
	if err != nil {
		return redisError("WRONGPASS invalid username-password pair or user is disabled.")
	}
	if refusal := s.refused(admitted); refusal != nil {
		return refusal
	}
	if err := s.c.e.owned(s.cache, func(tx *sql.Tx, cache row) error {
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
		version, err := strconv.ParseInt(string(args[1]), 10, 64)
		if err != nil || version != 2 && version != 3 {
			return redisError("NOPROTO unsupported protocol version")
		}
		protocol = version
	}
	name, named := "", false
	for i := 2; i < len(args); i++ {
		switch option := strings.ToLower(string(args[i])); {
		case option == "auth" && i+2 < len(args):
			if refusal, bad := s.signInAs(string(args[i+1]), string(args[i+2])).(redisError); bad {
				return refusal
			}
			i += 2
		case option == "setname" && i+1 < len(args):
			name, named = string(args[i+1]), true
			i++
		default:
			return redisError("ERR Syntax error in HELLO option '" + option + "'")
		}
	}
	if s.user == nil {
		return redisError("NOAUTH HELLO must be called with the client already authenticated, otherwise the HELLO <proto> AUTH <user> <pass> option can be used to authenticate the client and select the RESP protocol version at the same time")
	}
	if named {
		s.name = name
	}
	s.out.resp3 = protocol == 3
	return redisMap{"server", s.engine, "version", s.version, "proto", protocol, "id", s.id, "mode", s.mode(), "role", "master", "modules", []any{}}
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

func (s *redisSession) endMulti() (queued [][][]byte, watched map[string]int64, aborted bool) {
	queued, watched, aborted = s.queued, s.watched, s.aborted
	s.queued, s.pending, s.watched, s.multi, s.aborted = nil, 0, nil, false, false
	return
}

func redisDiscard(s *redisSession, _ [][]byte) any {
	if !s.multi {
		return redisError("ERR DISCARD without MULTI")
	}
	s.endMulti()
	return redisOK
}

func redisExec(s *redisSession, _ [][]byte) any {
	if !s.multi {
		return redisError("ERR EXEC without MULTI")
	}
	queued, watched, aborted := s.endMulti()
	if aborted {
		return redisError("EXECABORT Transaction discarded because of previous errors.")
	}
	changed := false
	replies := s.run(queued, func(t *redisTx) bool {
		for key, version := range watched {
			changed = changed || t.stamp(key) != version
		}
		return changed
	})
	if changed {
		return redisNone{}
	}
	return replies
}

func redisUnwatch(s *redisTx, _ [][]byte) any {
	s.watched = nil
	return redisOK
}

func redisSelect(s *redisTx, args [][]byte) any {
	n, err := strconv.Atoi(string(args[1]))
	switch {
	case err != nil:
		return redisError("ERR invalid DB index")
	case s.cluster && n != 0:
		return redisError("ERR SELECT is not allowed in cluster mode")
	case n < 0 || n >= redisDatabases:
		return redisError("ERR DB index is out of range")
	}
	s.db = n
	return redisOK
}

func redisClient(s *redisTx, args [][]byte) any {
	switch sub := strings.ToLower(string(args[1])); {
	case sub == "id" && len(args) == 2:
		return s.id
	case sub == "getname" && len(args) == 2:
		return s.name
	case sub == "setname" && len(args) == 3:
		if slices.ContainsFunc(args[2], func(b byte) bool { return b < '!' || b > '~' }) {
			return redisError("ERR Client names cannot contain spaces, newlines or special characters.")
		}
		s.name = string(args[2])
		return redisOK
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

const redisSlots = 16384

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
	for _, key := range keys {
		if redisSlot(key) != redisSlot(keys[0]) {
			return false
		}
	}
	return true
}
