package catalog

import (
	"fmt"
	"slices"
	"strings"
)

// redisAccess is what the access string of a user allows, evaluated from left
// to right as Redis evaluates the rules of ACL SETUSER.
type redisAccess struct {
	on       bool
	all      bool // every key
	patterns []string
	commands map[string]bool
}

var redisCategories = []string{"keyspace", "read", "write", "set", "sortedset", "list", "hash", "string", "bitmap", "hyperloglog", "geo", "stream", "pubsub",
	"admin", "fast", "slow", "blocking", "dangerous", "connection", "transaction", "scripting"}

func redisFullAccess() *redisAccess {
	access, _ := redisAccessFrom("on ~* &* +@all")
	return access
}

// redisAccessFrom refuses a rule it would have to ignore, so that a user never
// gets more or less than the access string says.
func redisAccessFrom(text string) (*redisAccess, error) {
	a := &redisAccess{commands: map[string]bool{}}
	grant := func(allow bool, covers func(string, *redisCommand) bool) {
		for name, command := range redisCommands {
			if covers(name, command) {
				a.commands[name] = allow
			}
		}
	}
	for _, rule := range strings.Fields(text) {
		word := strings.ToLower(rule)
		switch word {
		case "on", "off":
			a.on = word == "on"
			continue
		case "allkeys":
			word = "~*"
		case "allcommands":
			word = "+@all"
		case "nocommands":
			word = "-@all"
		case "resetkeys":
			a.all, a.patterns = false, nil
			continue
		case "allchannels", "resetchannels":
			continue // no command of the simulator uses a channel
		}
		rest := word[1:]
		switch category, isCategory := strings.CutPrefix(rest, "@"); {
		case word[0] == '&':
		case word[0] == '~' && rest == "*":
			a.all = true
		case word[0] == '~':
			a.patterns = append(a.patterns, rule[1:])
		case word[0] != '+' && word[0] != '-' || strings.Contains(rest, "|") || isCategory && category != "all" && !slices.Contains(redisCategories, category):
			return nil, fmt.Errorf("the simulator does not evaluate the access rule %q", rule)
		case isCategory:
			grant(word[0] == '+', func(_ string, c *redisCommand) bool {
				return category == "all" || slices.Contains(c.categories, category)
			})
		default:
			grant(word[0] == '+', func(name string, _ *redisCommand) bool { return name == rest })
		}
	}
	return a, nil
}

// refuses returns the error of a command the user may not run, or "".
func (a *redisAccess) refuses(c *redisCommand, args [][]byte, over func() bool) string {
	name := strings.ToLower(string(args[0]))
	if !a.commands[name] {
		return "NOPERM this user has no permissions to run the '" + name + "' command"
	}
	if a.all {
		return ""
	}
	var allowed []func(string) bool
	for _, pattern := range a.patterns {
		allowed = append(allowed, redisMatcher(pattern, over))
	}
	for _, key := range c.keys(args) {
		if !slices.ContainsFunc(allowed, func(matches func(string) bool) bool { return matches(string(key)) }) {
			return "NOPERM No permissions to access a key"
		}
	}
	return ""
}

// redisMatcher is the glob matching of Redis: * ? [a-z] [^a] and \ before a
// character. Only the last * is tried again, so one text takes the product of
// both lengths at most. The steps of all texts are counted together, and
// nothing matches any more once over says that the time is up.
func redisMatcher(pattern string, over func() bool) func(text string) bool {
	steps := 0
	return func(text string) bool {
		if text == "" || pattern == "*" {
			return pattern == text || pattern == "*"
		}
		star, from := -1, 0
		p, t := 0, 0
		for t < len(text) {
			if p < len(pattern) && pattern[p] == '*' {
				star, from = p, t
				p++
				continue
			}
			width, ok := redisMatchOne(pattern[p:], text[t])
			if steps += width + 1; steps > 4096 {
				if steps = 0; over() {
					return false
				}
			}
			if ok {
				p += width
				t++
				continue
			}
			if star < 0 {
				return false
			}
			from++
			p, t = star+1, from
		}
		return strings.Trim(pattern[p:], "*") == ""
	}
}

// redisMatchOne matches b with the first element of pattern and returns the
// length of the element.
func redisMatchOne(pattern string, b byte) (int, bool) {
	if pattern == "" {
		return 0, false
	}
	switch pattern[0] {
	case '?':
		return 1, true
	case '\\':
		if len(pattern) > 1 {
			return 2, pattern[1] == b
		}
	case '[':
		i, found := 1, false
		negated := strings.HasPrefix(pattern[1:], "^")
		if negated {
			i++
		}
		for ; i < len(pattern) && pattern[i] != ']'; i++ {
			switch {
			case pattern[i] == '\\' && i+1 < len(pattern):
				i++
				found = found || pattern[i] == b
			case i+2 < len(pattern) && pattern[i+1] == '-': // also when it ends in ], as in Redis
				low, high := min(pattern[i], pattern[i+2]), max(pattern[i], pattern[i+2])
				found = found || low <= b && b <= high
				i += 2
			default:
				found = found || pattern[i] == b
			}
		}
		return min(i+1, len(pattern)), found != negated
	}
	return 1, pattern[0] == b
}
