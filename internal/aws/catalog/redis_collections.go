package catalog

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
)

// redisCollections declares the commands of lists, hashes, sets and sorted sets.
func redisCollections(add func(string, int, [3]int, string, func(*redisTx, [][]byte) any)) {
	one := [3]int{1, 1, 1}
	// of runs a command on the value of one key of its type.
	of := func(kind string, run func(*redisTx, *redisValue, [][]byte) any) func(*redisTx, [][]byte) any {
		return func(t *redisTx, a [][]byte) any {
			v, wrong := t.typed(a[1], kind)
			if wrong != nil {
				return wrong
			}
			return run(t, v, a)
		}
	}

	for name, left := range map[string]bool{"lpush": true, "rpush": false} {
		add(name, -3, one, "write list fast", of("list", func(t *redisTx, v *redisValue, a [][]byte) any {
			added := slices.Clone(a[2:])
			if left {
				slices.Reverse(added)
				v.list = append(added, v.list...)
			} else {
				v.list = append(v.list, added...)
			}
			return redisOr(t.put(a[1], v), int64(len(v.list)))
		}))
	}
	for name, left := range map[string]bool{"lpop": true, "rpop": false} {
		add(name, -2, one, "write list fast", of("list", func(t *redisTx, v *redisValue, a [][]byte) any {
			count, refusal := redisPopCount(a)
			if refusal != nil {
				return refusal
			}
			if !v.stored {
				if len(a) == 3 {
					return redisNone{}
				}
				return nil
			}
			count = min(count, len(v.list))
			var taken [][]byte
			if left {
				taken, v.list = v.list[:count], v.list[count:]
			} else {
				taken, v.list = slices.Clone(v.list[len(v.list)-count:]), v.list[:len(v.list)-count]
				slices.Reverse(taken)
			}
			if refusal := t.put(a[1], v); refusal != nil {
				return refusal
			}
			if len(a) == 2 {
				return taken[0]
			}
			return redisItems(taken)
		}))
	}
	add("llen", 2, one, "read list fast", of("list", func(_ *redisTx, v *redisValue, _ [][]byte) any { return int64(len(v.list)) }))
	add("lrange", 4, one, "read list slow", of("list", func(_ *redisTx, v *redisValue, a [][]byte) any {
		from, to, refusal := redisRange(a[2], a[3], len(v.list))
		if refusal != nil {
			return refusal
		}
		return redisItems(v.list[from:to])
	}))
	add("ltrim", 4, one, "write list slow", of("list", func(t *redisTx, v *redisValue, a [][]byte) any {
		from, to, refusal := redisRange(a[2], a[3], len(v.list))
		if refusal != nil {
			return refusal
		}
		v.list = v.list[from:to]
		return redisOr(t.put(a[1], v), redisOK)
	}))
	add("lindex", 3, one, "read list slow", of("list", func(_ *redisTx, v *redisValue, a [][]byte) any {
		i, ok := redisInt(a[2])
		if !ok {
			return redisNotInteger
		}
		if i < 0 {
			i += int64(len(v.list))
		}
		if i < 0 || i >= int64(len(v.list)) {
			return nil
		}
		return v.list[i]
	}))
	add("lrem", 4, one, "write list slow", of("list", func(t *redisTx, v *redisValue, a [][]byte) any {
		count, ok := redisInt(a[2])
		if !ok || count == math.MinInt64 {
			return redisNotInteger
		}
		if count < 0 {
			slices.Reverse(v.list)
		}
		left := max(count, -count)
		before := len(v.list)
		v.list = slices.DeleteFunc(v.list, func(item []byte) bool {
			if string(item) != string(a[3]) || count != 0 && left == 0 {
				return false
			}
			left--
			return true
		})
		if count < 0 {
			slices.Reverse(v.list)
		}
		removed := int64(before - len(v.list))
		if removed == 0 {
			return removed
		}
		return redisOr(t.put(a[1], v), removed)
	}))

	setFields := func(reply func(added int64) any) func(*redisTx, *redisValue, [][]byte) any {
		return func(t *redisTx, v *redisValue, a [][]byte) any {
			if len(a)%2 != 0 {
				return redisError("ERR wrong number of arguments for '" + strings.ToLower(string(a[0])) + "' command")
			}
			before := len(v.hash)
			for i := 2; i < len(a); i += 2 {
				v.hash[string(a[i])] = a[i+1]
			}
			return redisOr(t.put(a[1], v), reply(int64(len(v.hash)-before)))
		}
	}
	add("hset", -4, one, "write hash fast", of("hash", setFields(func(added int64) any { return added })))
	add("hmset", -4, one, "write hash fast", of("hash", setFields(func(int64) any { return redisOK })))
	add("hsetnx", 4, one, "write hash fast", of("hash", func(t *redisTx, v *redisValue, a [][]byte) any {
		if _, held := v.hash[string(a[2])]; held {
			return int64(0)
		}
		v.hash[string(a[2])] = a[3]
		return redisOr(t.put(a[1], v), int64(1))
	}))
	field := func(v *redisValue, name []byte) any {
		if value, held := v.hash[string(name)]; held {
			return value
		}
		return nil
	}
	add("hget", 3, one, "read hash fast", of("hash", func(_ *redisTx, v *redisValue, a [][]byte) any { return field(v, a[2]) }))
	add("hmget", -3, one, "read hash fast", of("hash", func(_ *redisTx, v *redisValue, a [][]byte) any {
		values := []any{}
		for _, name := range a[2:] {
			values = append(values, field(v, name))
		}
		return values
	}))
	// Redis promises no order; the names in byte order are one that repeats.
	whole := func(names, values bool) []func(*redisValue) []any {
		return []func(*redisValue) []any{func(v *redisValue) []any {
			items := []any{}
			for _, name := range slices.Sorted(maps.Keys(v.hash)) {
				if names {
					items = append(items, name)
				}
				if values {
					items = append(items, v.hash[name])
				}
			}
			return items
		}}
	}
	fields, contents, pairs := whole(true, false)[0], whole(false, true)[0], whole(true, true)[0]
	add("hgetall", 2, one, "read hash slow", of("hash", func(_ *redisTx, v *redisValue, _ [][]byte) any { return redisMap(pairs(v)) }))
	add("hkeys", 2, one, "read hash slow", of("hash", func(_ *redisTx, v *redisValue, _ [][]byte) any { return fields(v) }))
	add("hvals", 2, one, "read hash slow", of("hash", func(_ *redisTx, v *redisValue, _ [][]byte) any { return contents(v) }))
	size := func(_ *redisTx, v *redisValue, _ [][]byte) any { return int64(len(v.hash)) }
	holds := func(_ *redisTx, v *redisValue, a [][]byte) any {
		if _, held := v.hash[string(a[2])]; held {
			return int64(1)
		}
		return int64(0)
	}
	drop := func(t *redisTx, v *redisValue, a [][]byte) any {
		before := len(v.hash)
		for _, name := range a[2:] {
			delete(v.hash, string(name))
		}
		if len(v.hash) == before {
			return int64(0)
		}
		return redisOr(t.put(a[1], v), int64(before-len(v.hash)))
	}
	add("hlen", 2, one, "read hash fast", of("hash", size))
	add("hexists", 3, one, "read hash fast", of("hash", holds))
	add("hdel", -3, one, "write hash fast", of("hash", drop))
	add("hincrby", 4, one, "write hash fast", of("hash", func(t *redisTx, v *redisValue, a [][]byte) any {
		by, ok := redisInt(a[3])
		if !ok {
			return redisNotInteger
		}
		sum, refusal := redisSum(v.hash[string(a[2])], by, "ERR hash value is not an integer")
		if refusal != nil {
			return refusal
		}
		v.hash[string(a[2])] = strconv.AppendInt(nil, sum, 10)
		return redisOr(t.put(a[1], v), sum)
	}))

	add("sadd", -3, one, "write set fast", of("set", func(t *redisTx, v *redisValue, a [][]byte) any {
		before := len(v.hash)
		for _, member := range a[2:] {
			v.hash[string(member)] = nil
		}
		if len(v.hash) == before {
			return int64(0)
		}
		return redisOr(t.put(a[1], v), int64(len(v.hash)-before))
	}))
	add("srem", -3, one, "write set fast", of("set", drop))
	add("smembers", 2, one, "read set slow", of("set", func(_ *redisTx, v *redisValue, _ [][]byte) any { return redisSet(fields(v)) }))
	add("sismember", 3, one, "read set fast", of("set", holds))
	add("scard", 2, one, "read set fast", of("set", size))

	// A collection is small enough to be answered in one step.
	steps := func(kind string, items func(*redisValue, func(string) bool) []any) func(*redisTx, [][]byte) any {
		return of(kind, func(t *redisTx, v *redisValue, a [][]byte) any {
			pattern := "*"
			for i := 3; i < len(a); i += 2 {
				option := strings.ToLower(string(a[i]))
				if i+1 == len(a) || option != "match" && option != "count" {
					return redisSyntax
				}
				if option == "match" {
					pattern = string(a[i+1])
				} else if n, ok := redisInt(a[i+1]); !ok {
					return redisNotInteger
				} else if n < 1 {
					return redisSyntax
				}
			}
			if string(a[2]) != "0" {
				return redisError("ERR invalid cursor")
			}
			return []any{"0", items(v, redisMatcher(pattern, t.over))}
		})
	}
	chosen := func(v *redisValue, match func(string) bool) *redisValue {
		return &redisValue{hash: maps.Collect(func(yield func(string, []byte) bool) {
			for name, value := range v.hash {
				if match(name) && !yield(name, value) {
					return
				}
			}
		})}
	}
	add("hscan", -3, one, "read hash slow", steps("hash", func(v *redisValue, match func(string) bool) []any { return pairs(chosen(v, match)) }))
	add("sscan", -3, one, "read set slow", steps("set", func(v *redisValue, match func(string) bool) []any { return fields(chosen(v, match)) }))
	add("zscan", -3, one, "read sortedset slow", steps("zset", func(v *redisValue, match func(string) bool) []any {
		items := []any{}
		for _, m := range v.ranked() {
			if match(m.member) {
				items = append(items, m.member, redisNumber(m.score))
			}
		}
		return items
	}))

	add("zadd", -4, one, "write sortedset fast", of("zset", redisScoreAdd))
	add("zincrby", 4, one, "write sortedset fast", of("zset", func(t *redisTx, v *redisValue, a [][]byte) any {
		return redisScoreAdd(t, v, [][]byte{a[0], a[1], []byte("incr"), a[2], a[3]})
	}))
	add("zrem", -3, one, "write sortedset fast", of("zset", func(t *redisTx, v *redisValue, a [][]byte) any {
		before := len(v.scores)
		for _, member := range a[2:] {
			delete(v.scores, string(member))
		}
		if len(v.scores) == before {
			return int64(0)
		}
		return redisOr(t.put(a[1], v), int64(before-len(v.scores)))
	}))
	add("zcard", 2, one, "read sortedset fast", of("zset", func(_ *redisTx, v *redisValue, _ [][]byte) any { return int64(len(v.scores)) }))
	add("zscore", 3, one, "read sortedset fast", of("zset", func(_ *redisTx, v *redisValue, a [][]byte) any {
		if score, held := v.scores[string(a[2])]; held {
			return score
		}
		return nil
	}))
	for name, reverse := range map[string]bool{"zrank": false, "zrevrank": true} {
		add(name, 3, one, "read sortedset fast", of("zset", func(_ *redisTx, v *redisValue, a [][]byte) any {
			ranked := v.ranked()
			if reverse {
				slices.Reverse(ranked)
			}
			if i := slices.IndexFunc(ranked, func(m redisRanked) bool { return m.member == string(a[2]) }); i >= 0 {
				return int64(i)
			}
			return nil
		}))
	}
	add("zcount", 4, one, "read sortedset fast", of("zset", func(_ *redisTx, v *redisValue, a [][]byte) any {
		within, refusal := redisBetween(a[2], a[3])
		if refusal != nil {
			return refusal
		}
		n := int64(0)
		for _, score := range v.scores {
			if within(score) {
				n++
			}
		}
		return n
	}))
	add("zrange", -4, one, "read sortedset slow", of("zset", func(_ *redisTx, v *redisValue, a [][]byte) any {
		return v.scoreRange(a, false, false)
	}))
	for name, how := range map[string][2]bool{"zrevrange": {false, true}, "zrangebyscore": {true, false}, "zrevrangebyscore": {true, true}} {
		add(name, -4, one, "read sortedset slow", of("zset", func(_ *redisTx, v *redisValue, a [][]byte) any {
			return v.scoreRange(a, how[0], how[1])
		}))
	}
	for name, highest := range map[string]bool{"zpopmin": false, "zpopmax": true} {
		add(name, -2, one, "write sortedset fast", of("zset", func(t *redisTx, v *redisValue, a [][]byte) any {
			count, refusal := redisPopCount(a)
			if refusal != nil {
				return refusal
			}
			ranked := v.ranked()
			if highest {
				slices.Reverse(ranked)
			}
			taken := ranked[:min(count, len(ranked))]
			if len(taken) == 0 {
				return []any{}
			}
			for _, m := range taken {
				delete(v.scores, m.member)
			}
			if refusal := t.put(a[1], v); refusal != nil {
				return refusal
			}
			if len(a) == 2 {
				return []any{taken[0].member, taken[0].score}
			}
			return redisWithScores(taken)
		}))
	}
}

func redisPopCount(a [][]byte) (int, any) {
	if len(a) == 2 {
		return 1, nil
	}
	n, ok := redisInt(a[2])
	if !ok || n < 0 || len(a) > 3 {
		return 0, redisError("ERR value is out of range, must be positive")
	}
	return int(min(n, math.MaxInt32)), nil // no value has as many elements
}

type redisRanked struct {
	member string
	score  float64
}

func (v *redisValue) ranked() []redisRanked {
	ranked := make([]redisRanked, 0, len(v.scores))
	for member, score := range v.scores {
		ranked = append(ranked, redisRanked{member, score})
	}
	slices.SortFunc(ranked, func(a, b redisRanked) int {
		return cmp.Or(cmp.Compare(a.score, b.score), strings.Compare(a.member, b.member))
	})
	return ranked
}

func redisWithScores(ranked []redisRanked) redisScores {
	var out redisScores
	for _, m := range ranked {
		out.members, out.scores = append(out.members, []byte(m.member)), append(out.scores, m.score)
	}
	return out
}

// redisBetween reads two scores, each exclusive after "(".
func redisBetween(low, high []byte) (func(float64) bool, any) {
	read := func(text []byte) (float64, bool, bool) {
		open := len(text) > 0 && text[0] == '('
		if open {
			text = text[1:]
		}
		score, ok := redisFloat(text)
		return score, open, ok
	}
	from, fromOpen, ok := read(low)
	to, toOpen, ok2 := read(high)
	if !ok || !ok2 {
		return nil, redisError("ERR min or max is not a float")
	}
	return func(score float64) bool {
		return (score > from || score == from && !fromOpen) && (score < to || score == to && !toOpen)
	}, nil
}

// scoreRange answers ZRANGE and the commands that it replaced.
func (v *redisValue) scoreRange(a [][]byte, byScore, reverse bool) any {
	scores, limited, offset, count := false, false, int64(0), int64(-1)
	modern := strings.EqualFold(string(a[0]), "zrange")
	for i := 4; i < len(a); i++ {
		switch option := strings.ToLower(string(a[i])); {
		case option == "withscores":
			scores = true
		case option == "byscore" && modern:
			byScore = true
		case option == "rev" && modern:
			reverse = true
		case option == "limit" && i+2 < len(a):
			var ok, ok2 bool
			offset, ok = redisInt(a[i+1])
			count, ok2 = redisInt(a[i+2])
			if !ok || !ok2 {
				return redisNotInteger
			}
			limited = count != -1 // which is no limit, and Redis takes it as none
			i += 2
		default:
			return redisSyntax
		}
	}
	if limited && !byScore {
		return redisError("ERR syntax error, LIMIT is only supported in combination with either BYSCORE or BYLEX")
	}
	ranked := v.ranked()
	if reverse {
		slices.Reverse(ranked)
	}
	if byScore {
		low, high := a[2], a[3]
		if reverse {
			low, high = high, low
		}
		within, refusal := redisBetween(low, high)
		if refusal != nil {
			return refusal
		}
		ranked = slices.DeleteFunc(ranked, func(m redisRanked) bool { return !within(m.score) })
		if offset < 0 {
			offset = int64(len(ranked))
		}
		ranked = ranked[min(offset, int64(len(ranked))):]
		if count >= 0 {
			ranked = ranked[:min(count, int64(len(ranked)))]
		}
	} else {
		from, to, refusal := redisRange(a[2], a[3], len(ranked))
		if refusal != nil {
			return refusal
		}
		ranked = ranked[from:to]
	}
	if scores {
		return redisWithScores(ranked)
	}
	members := []any{}
	for _, m := range ranked {
		members = append(members, m.member)
	}
	return members
}

func redisScoreAdd(t *redisTx, v *redisValue, a [][]byte) any {
	options := map[string]bool{}
	i := 2
	for ; i < len(a); i++ {
		option := strings.ToLower(string(a[i]))
		if !slices.Contains([]string{"nx", "xx", "gt", "lt", "ch", "incr"}, option) {
			break
		}
		options[option] = true
	}
	pairs := a[i:]
	if len(pairs) == 0 || len(pairs)%2 != 0 {
		return redisSyntax
	}
	if options["nx"] && (options["xx"] || options["gt"] || options["lt"]) || options["gt"] && options["lt"] {
		return redisError("ERR GT, LT, and/or NX options at the same time are not compatible")
	}
	if options["incr"] && len(pairs) > 2 {
		return redisError("ERR INCR option supports a single increment-element pair")
	}
	added, changed := int64(0), int64(0)
	var result any
	for ; len(pairs) > 0; pairs = pairs[2:] {
		score, ok := redisFloat(pairs[0])
		if !ok {
			return redisNotFloat
		}
		member := string(pairs[1])
		before, held := v.scores[member]
		if options["incr"] {
			score += before
			if math.IsNaN(score) {
				return redisError("ERR resulting score is not a number (NaN)")
			}
		}
		if held && (options["nx"] || options["gt"] && score <= before || options["lt"] && score >= before) || !held && options["xx"] {
			continue
		}
		result = score
		v.scores[member] = score
		if !held {
			added++
		}
		if !held || score != before {
			changed++
		}
	}
	if changed > 0 {
		if refusal := t.put(a[1], v); refusal != nil {
			return refusal
		}
	}
	switch {
	case options["incr"]:
		return result
	case options["ch"]:
		return changed
	}
	return added
}
