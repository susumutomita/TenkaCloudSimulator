package catalog

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// redisCommand is one command as Redis declares it: a negative arity is a
// minimum, and the keys are the arguments first to last in steps.
type redisCommand struct {
	arity             int
	first, last, step int
	categories        []string
	// run answers inside a transaction, alone or as part of an EXEC.
	run func(*redisTx, [][]byte) any
	// direct answers outside a transaction instead: what every user may send, and
	// EXEC and DISCARD, which ask for the user's permission themselves.
	direct  func(*redisSession, [][]byte) any
	open    bool       // allowed before signing in
	outside redisError // the answer after MULTI, which stays open
}

func (c *redisCommand) takes(args int) bool {
	return args == c.arity || c.arity < 0 && args >= -c.arity
}

func redisArity(args [][]byte) any {
	return redisError("ERR wrong number of arguments for '" + strings.ToLower(string(args[0])) + "' command")
}

// redisInt reads an integer as Redis writes one.
func redisInt(text []byte) (int64, bool) {
	n, err := strconv.ParseInt(string(text), 10, 64)
	return n, err == nil && strconv.FormatInt(n, 10) == string(text)
}

// redisSize is a number that counts or finds elements. No value has as many
// as the largest one.
func redisSize(n int64) int {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(n)
}

func (c *redisCommand) keys(args [][]byte) [][]byte {
	if c.first == 0 {
		return nil
	}
	last := c.last
	if last < 0 {
		last += len(args)
	}
	var keys [][]byte
	for i := c.first; i <= last; i += c.step {
		keys = append(keys, args[i])
	}
	return keys
}

var redisCommands map[string]*redisCommand

func init() {
	type tx = func(*redisTx, [][]byte) any
	redisCommands = map[string]*redisCommand{
		"auth":    {arity: -2, categories: []string{"fast", "connection"}, direct: redisAuth, open: true},
		"hello":   {arity: -1, categories: []string{"fast", "connection"}, direct: redisHello, open: true},
		"quit":    {arity: -1, categories: []string{"fast", "connection"}, direct: redisQuit, open: true},
		"exec":    {arity: 1, categories: []string{"slow", "transaction"}, direct: redisExec},
		"discard": {arity: 1, categories: []string{"fast", "transaction"}, direct: redisDiscard},
	}
	add := func(name string, arity int, keys [3]int, categories string, run tx) {
		redisCommands[name] = &redisCommand{arity: arity, first: keys[0], last: keys[1], step: keys[2], categories: strings.Fields(categories), run: run}
	}
	none, one, all := [3]int{}, [3]int{1, 1, 1}, [3]int{1, -1, 1}

	add("multi", 1, none, "fast transaction", redisMulti)
	add("watch", -2, all, "fast transaction", redisWatch)
	redisCommands["multi"].outside = "ERR MULTI calls can not be nested"
	redisCommands["watch"].outside = "ERR WATCH inside MULTI is not allowed"
	add("unwatch", 1, none, "fast transaction", redisUnwatch)
	add("ping", -1, none, "fast connection", func(_ *redisTx, a [][]byte) any {
		switch len(a) {
		case 1:
			return redisStatus("PONG")
		case 2:
			return a[1]
		}
		return redisArity(a)
	})
	add("echo", 2, none, "fast connection", func(_ *redisTx, a [][]byte) any { return a[1] })
	add("select", 2, none, "fast connection", redisSelect)
	add("client", -2, none, "slow connection", redisClient)
	add("cluster", -2, none, "slow", redisCluster)
	add("command", -1, none, "slow connection", redisCommandList)
	add("info", -1, none, "slow dangerous", redisInfo)
	add("acl", -2, none, "slow", redisACL)
	// One node answers reads and writes, so both say what is so already.
	add("readonly", 1, none, "fast connection", func(*redisTx, [][]byte) any { return redisOK })
	add("readwrite", 1, none, "fast connection", func(*redisTx, [][]byte) any { return redisOK })

	remove := func(t *redisTx, a [][]byte) any {
		return redisCount(a[1:], t.remove)
	}
	add("del", -2, all, "keyspace write slow", remove)
	add("unlink", -2, all, "keyspace write fast", remove)
	add("exists", -2, all, "keyspace read fast", func(t *redisTx, a [][]byte) any {
		return redisCount(a[1:], func(key []byte) bool { return t.look(t.key(key)) != nil })
	})
	add("type", 2, one, "keyspace read fast", func(t *redisTx, a [][]byte) any {
		if v := t.look(t.key(a[1])); v != nil {
			return redisStatus(v.kind)
		}
		return redisStatus("none")
	})
	add("rename", 3, [3]int{1, 2, 1}, "keyspace write slow", redisRename)
	add("dbsize", 1, none, "keyspace read fast", func(t *redisTx, _ [][]byte) any {
		n := int64(0)
		t.scan(0, -1, func(int64, []byte, string) { n++ })
		return n
	})
	add("keys", 2, none, "keyspace read slow dangerous", func(t *redisTx, a [][]byte) any {
		found, matches := []any{}, redisMatcher(string(a[1]), t.over)
		t.scan(0, -1, func(_ int64, key []byte, _ string) {
			if matches(string(key)) {
				found = append(found, key)
			}
		})
		return found
	})
	add("scan", -2, none, "keyspace read slow", redisScan)
	flush := func(everything bool) tx {
		return func(t *redisTx, a [][]byte) any {
			if len(a) > 2 || len(a) == 2 && !strings.EqualFold(string(a[1]), "sync") && !strings.EqualFold(string(a[1]), "async") {
				return redisSyntax
			}
			t.flush(everything)
			return redisOK
		}
	}
	add("flushdb", -1, none, "keyspace write slow dangerous", flush(false))
	add("flushall", -1, none, "keyspace write slow dangerous", flush(true))
	for name, unit := range map[string]struct {
		scale    int64
		absolute bool
	}{"expire": {1000, false}, "pexpire": {1, false}, "expireat": {1000, true}, "pexpireat": {1, true}} {
		add(name, -3, one, "keyspace write fast", redisExpire(unit.scale, unit.absolute))
	}
	add("persist", 2, one, "keyspace write fast", func(t *redisTx, a [][]byte) any {
		v := t.get(a[1])
		if v == nil || v.expires == 0 {
			return int64(0)
		}
		v.expires = 0
		return redisOr(t.put(a[1], v), int64(1))
	})
	for name, scale := range map[string]int64{"ttl": 1000, "pttl": 1} {
		add(name, 2, one, "keyspace read fast", func(t *redisTx, a [][]byte) any {
			switch v := t.look(t.key(a[1])); {
			case v == nil:
				return int64(-2)
			case v.expires == 0:
				return int64(-1)
			default:
				return (v.expires - t.now + scale/2) / scale
			}
		})
	}

	add("get", 2, one, "read string fast", func(t *redisTx, a [][]byte) any { return t.text(a[1]) })
	add("mget", -2, all, "read string fast", func(t *redisTx, a [][]byte) any {
		found := []any{}
		for _, key := range a[1:] {
			if v := t.get(key); v != nil && v.kind == "string" {
				found = append(found, v.text)
			} else {
				found = append(found, nil)
			}
		}
		return found
	})
	add("set", -3, one, "write string slow", redisSetCommand)
	add("setnx", 3, one, "write string fast", func(t *redisTx, a [][]byte) any {
		if t.look(t.key(a[1])) != nil {
			return int64(0)
		}
		return redisOr(t.put(a[1], &redisValue{kind: "string", text: a[2]}), int64(1))
	})
	for name, scale := range map[string]string{"setex": "ex", "psetex": "px"} {
		add(name, 4, one, "write string slow", func(t *redisTx, a [][]byte) any {
			return redisSetCommand(t, [][]byte{a[0], a[1], a[3], []byte(scale), a[2]})
		})
	}
	add("getset", 3, one, "write string fast", func(t *redisTx, a [][]byte) any {
		return redisSetCommand(t, append(a[:3:3], []byte("get")))
	})
	add("getdel", 2, one, "write string fast", func(t *redisTx, a [][]byte) any {
		text := t.text(a[1])
		if _, wrong := text.(redisError); !wrong {
			t.remove(a[1])
		}
		return text
	})
	add("mset", -3, [3]int{1, -1, 2}, "write string slow", redisSetMany)
	add("append", 3, one, "write string fast", func(t *redisTx, a [][]byte) any {
		v, wrong := t.typed(a[1], "string")
		if wrong != nil {
			return wrong
		}
		v.text = append(v.text, a[2]...)
		return redisOr(t.put(a[1], v), int64(len(v.text)))
	})
	add("strlen", 2, one, "read string fast", func(t *redisTx, a [][]byte) any {
		v, wrong := t.typed(a[1], "string")
		if wrong != nil {
			return wrong
		}
		return int64(len(v.text))
	})
	add("getrange", 4, one, "read string slow", func(t *redisTx, a [][]byte) any {
		v, wrong := t.typed(a[1], "string")
		if wrong != nil {
			return wrong
		}
		from, ok := redisInt(a[2])
		to, ok2 := redisInt(a[3])
		if !ok || !ok2 {
			return redisNotInteger
		}
		size := int64(len(v.text))
		if from < 0 && to < 0 && from > to {
			return ""
		}
		if from < 0 {
			from = max(from+size, 0)
		}
		if to < 0 {
			to = max(to+size, 0) // so that 0 -100 is the first byte, unlike in LRANGE
		}
		if to = min(to, size-1); from > to {
			return ""
		}
		return v.text[from : to+1]
	})
	for name, sign := range map[string]int64{"incr": 1, "decr": -1} {
		add(name, 2, one, "write string fast", func(t *redisTx, a [][]byte) any { return t.increase(a[1], sign) })
	}
	for name, sign := range map[string]int64{"incrby": 1, "decrby": -1} {
		add(name, 3, one, "write string fast", func(t *redisTx, a [][]byte) any {
			by, ok := redisInt(a[2])
			if !ok {
				return redisNotInteger
			}
			if sign < 0 && by == math.MinInt64 {
				return redisError("ERR decrement would overflow")
			}
			return t.increase(a[1], sign*by)
		})
	}
	redisCollections(add)
	for name, c := range redisCommands {
		fixed := max(c.arity, -c.arity)
		unknown := slices.ContainsFunc(c.categories, func(category string) bool { return !slices.Contains(redisCategories, category) })
		if unknown || c.first >= fixed || c.last >= fixed || c.first > 0 && c.step < 1 || (c.run == nil) == (c.direct == nil) {
			panic("invalid declaration of the Redis command " + name)
		}
	}
}

const (
	redisSyntax     = redisError("ERR syntax error")
	redisNotInteger = redisError("ERR value is not an integer or out of range")
	redisNotFloat   = redisError("ERR value is not a valid float")
)

// redisOr returns the refusal of a write, or answer when there is none.
func redisOr(refusal, answer any) any {
	if refusal != nil {
		return refusal
	}
	return answer
}

func redisCount(items [][]byte, counted func([]byte) bool) any {
	n := int64(0)
	for _, item := range items {
		if counted(item) {
			n++
		}
	}
	return n
}

// redisRange turns two inclusive indexes, which count from the end when
// negative, into the bounds of a slice of n elements.
func redisRange(start, stop []byte, n int) (int, int, any) {
	from, ok := redisInt(start)
	to, ok2 := redisInt(stop)
	if !ok || !ok2 {
		return 0, 0, redisNotInteger
	}
	size := int64(n)
	if from < 0 {
		from = max(from+size, 0)
	}
	if to < 0 {
		to += size
	}
	to = min(to, size-1)
	if from > to {
		return 0, 0, nil
	}
	return redisSize(from), redisSize(to) + 1, nil
}

func redisWatch(t *redisTx, a [][]byte) any {
	if t.watched == nil {
		t.watched = map[redisKey]bool{}
	}
	for _, name := range a[1:] {
		key := t.key(name)
		if _, known := t.watched[key]; known {
			continue
		}
		kept := t.kept + len(name) + 2*redisPerItem
		if len(t.watched) == redisMaxQueued || kept > redisMaxKept || !t.c.holds(kept) {
			return redisError(fmt.Sprintf("ERR The simulator watches at most 1000 keys with 4 MB of names, and keeps %d MB for all connections together.", portMaxHeld>>20))
		}
		t.kept = kept
		t.watch(key)
		t.watched[key] = t.look(key) != nil
	}
	return redisOK
}

// redisCommandList describes the served commands, from which clients learn
// where the keys are.
func redisCommandList(_ *redisTx, a [][]byte) any {
	names := make([]string, 0, len(redisCommands))
	for name := range redisCommands {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(a) > 1 {
		switch sub := strings.ToLower(string(a[1])); {
		case sub == "count" && len(a) == 2:
			return int64(len(names))
		case sub == "info" && len(a) == 2:
		case sub == "info":
			names = names[:0]
			for _, name := range a[2:] {
				names = append(names, strings.ToLower(string(name)))
			}
		default:
			return redisError("ERR the simulator serves COMMAND, COMMAND COUNT and COMMAND INFO")
		}
	}
	list := []any{}
	for _, name := range names {
		c := redisCommands[name]
		if c == nil {
			list = append(list, redisNone{})
			continue
		}
		flags, categories := redisSet{}, redisSet{}
		for _, category := range c.categories {
			categories = append(categories, redisStatus("@"+category))
			if flag := map[string]string{"read": "readonly", "write": "write", "fast": "fast"}[category]; flag != "" {
				flags = append(flags, redisStatus(flag))
			}
		}
		list = append(list, []any{name, int64(c.arity), flags, int64(c.first), int64(c.last), int64(c.step), categories, redisSet{}, redisSet{}, []any{}})
	}
	return list
}

func redisRename(t *redisTx, a [][]byte) any {
	v := t.get(a[1])
	if v == nil {
		return redisError("ERR no such key")
	}
	if bytes.Equal(a[1], a[2]) {
		return redisOK
	}
	t.remove(a[1])
	return redisOr(t.put(a[2], v), redisOK)
}

func redisScan(t *redisTx, a [][]byte) any {
	after, err := strconv.ParseInt(string(a[1]), 10, 64)
	if err != nil || after < 0 {
		return redisError("ERR invalid cursor")
	}
	pattern, kind, count := "*", "", 10
	for i := 2; i < len(a); i += 2 {
		if i+1 == len(a) {
			return redisSyntax
		}
		switch value := string(a[i+1]); strings.ToLower(string(a[i])) {
		case "match":
			pattern = value
		case "type":
			kind = strings.ToLower(value)
		case "count":
			n, ok := redisInt(a[i+1])
			if !ok {
				return redisNotInteger
			}
			if n < 1 {
				return redisSyntax
			}
			count = redisSize(min(n, redisStoredKeys))
		default:
			return redisSyntax
		}
	}
	seen, next, found, matches := 0, int64(0), []any{}, redisMatcher(pattern, t.over)
	t.scan(after, count, func(id int64, key []byte, holds string) {
		seen, next = seen+1, id
		if (kind == "" || kind == holds) && matches(string(key)) {
			found = append(found, key)
		}
	})
	if seen < count {
		next = 0
	}
	return []any{strconv.FormatInt(next, 10), found}
}

func redisExpire(scale int64, absolute bool) func(*redisTx, [][]byte) any {
	return func(t *redisTx, a [][]byte) any {
		options := map[string]bool{}
		for _, option := range a[3:] {
			name := strings.ToLower(string(option))
			if !slices.Contains([]string{"nx", "xx", "gt", "lt"}, name) {
				return redisError("ERR Unsupported option " + string(option))
			}
			options[name] = true
		}
		if options["nx"] && len(options) > 1 {
			return redisError("ERR NX and XX, GT or LT options at the same time are not compatible")
		}
		if options["gt"] && options["lt"] {
			return redisError("ERR GT and LT options at the same time are not compatible")
		}
		at, ok := redisInt(a[2])
		if !ok {
			return redisNotInteger
		}
		if at > math.MaxInt64/2/scale || at < math.MinInt64/2/scale {
			return redisError("ERR invalid expire time in '" + strings.ToLower(string(a[0])) + "' command")
		}
		at *= scale
		if !absolute {
			at += t.now
		}
		v := t.get(a[1])
		if v == nil || options["nx"] && v.expires != 0 || options["xx"] && v.expires == 0 ||
			options["gt"] && (v.expires == 0 || at <= v.expires) || options["lt"] && v.expires != 0 && at >= v.expires {
			return int64(0)
		}
		if at <= t.now {
			t.remove(a[1])
			return int64(1)
		}
		v.expires = at
		return redisOr(t.put(a[1], v), int64(1))
	}
}

// text answers GET.
func (t *redisTx) text(key []byte) any {
	switch v := t.get(key); {
	case v == nil:
		return nil
	case v.kind != "string":
		return redisWrongType
	default:
		return v.text
	}
}

func redisSetCommand(t *redisTx, a [][]byte) any {
	v := &redisValue{kind: "string", text: a[2]}
	options := map[string]bool{}
	for i := 3; i < len(a); i++ {
		option := strings.ToLower(string(a[i]))
		switch option {
		case "nx", "xx", "get", "keepttl":
		case "ex", "px", "exat", "pxat":
			if options["expiry"] || i+1 == len(a) {
				return redisSyntax
			}
			options["expiry"] = true
			i++
			at, ok := redisInt(a[i])
			if !ok {
				return redisNotInteger
			}
			scale := int64(1)
			if option[0] == 'e' {
				scale = 1000
			}
			if at <= 0 || at > math.MaxInt64/2/scale {
				return redisError("ERR invalid expire time in 'set' command")
			}
			v.expires = at * scale
			if len(option) == 2 {
				v.expires += t.now
			}
		default:
			return redisSyntax
		}
		options[option] = true
	}
	if options["nx"] && options["xx"] || options["keepttl"] && options["expiry"] {
		return redisSyntax
	}
	before := t.get(a[1])
	var former any
	if options["get"] {
		if former = t.text(a[1]); former == any(redisWrongType) {
			return former
		}
	}
	if options["nx"] && before != nil || options["xx"] && before == nil {
		return former
	}
	if options["keepttl"] && before != nil {
		v.expires = before.expires
	}
	var refusal any
	if v.expires != 0 && v.expires <= t.now {
		t.remove(a[1])
	} else {
		refusal = t.put(a[1], v)
	}
	if options["get"] {
		return redisOr(refusal, former)
	}
	return redisOr(refusal, redisOK)
}

func redisSetMany(t *redisTx, a [][]byte) any {
	if len(a)%2 == 0 {
		return redisArity(a)
	}
	for i := 1; i < len(a); i += 2 {
		if refusal := t.put(a[i], &redisValue{kind: "string", text: a[i+1]}); refusal != nil {
			return refusal
		}
	}
	return redisOK
}

func (t *redisTx) increase(key []byte, by int64) any {
	v, wrong := t.typed(key, "string")
	if wrong != nil {
		return wrong
	}
	sum, refusal := redisSum(v.text, by, redisNotInteger)
	if refusal != nil {
		return refusal
	}
	v.text = strconv.AppendInt(nil, sum, 10)
	return redisOr(t.put(key, v), sum)
}

func redisSum(text []byte, by int64, invalid redisError) (int64, any) {
	n := int64(0)
	if text != nil {
		var ok bool
		if n, ok = redisInt(text); !ok {
			return 0, invalid
		}
	}
	if by > 0 && n > math.MaxInt64-by || by < 0 && n < math.MinInt64-by {
		return 0, redisError("ERR increment or decrement would overflow")
	}
	return n + by, nil
}

func redisFloat(text []byte) (float64, bool) {
	switch strings.ToLower(string(text)) {
	case "inf", "+inf", "infinity", "+infinity":
		return math.Inf(1), true
	case "-inf", "-infinity":
		return math.Inf(-1), true
	}
	f, err := strconv.ParseFloat(string(text), 64)
	return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && !bytes.ContainsAny(text, "_xXpP")
}

func redisItems(list [][]byte) []any {
	items := make([]any, len(list))
	for i, item := range list {
		items[i] = item
	}
	return slices.Clip(items)
}
