package expression

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"math/big"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// guidNamespace is the documented namespace of the guid() function.
var guidNamespace = []byte{0x11, 0xfb, 0x06, 0xfb, 0x71, 0x2d, 0x4d, 0xdd, 0x98, 0xc7, 0xe7, 0x1b, 0xbd, 0x58, 0x88, 0x30}

// guid is the RFC 4122 name-based UUID, version 5, of the joined strings.
func guid(b *Budget, args []string) (any, error) {
	sum := sha1.Sum(append(bytes.Clone(guidNamespace), strings.Join(args, "-")...))
	sum[6] = sum[6]&0x0f | 0x50
	sum[8] = sum[8]&0x3f | 0x80
	h := hex.EncodeToString(sum[:16])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

// uniqueString returns 13 characters that depend on every argument. Azure does
// not publish its hash, so only the shape is the same.
func uniqueString(b *Budget, args []string) (any, error) {
	h := sha256.New()
	for _, arg := range args {
		sum := sha256.Sum256([]byte(arg))
		h.Write(sum[:])
	}
	return strings.ToLower(base32.StdEncoding.EncodeToString(h.Sum(nil)))[:13], nil
}

// Like matches a pattern whose "*" stands for any text and, when single is
// set, whose "?" stands for one character. Case is ignored.
func (b *Budget) Like(text, pattern string, single bool) (bool, error) {
	if err := b.Step(1 + len(text)*len(pattern)/64); err != nil {
		return false, err
	}
	t, p := []rune(strings.ToLower(text)), []rune(strings.ToLower(pattern))
	i, j, star, mark := 0, 0, -1, 0
	for i < len(t) {
		switch {
		case j < len(p) && p[j] == '*':
			star, mark = j, i
			j++
		case j < len(p) && (p[j] == t[i] || single && p[j] == '?'):
			i, j = i+1, j+1
		case star >= 0:
			mark++
			i, j = mark, star+1
		default:
			return false, nil
		}
	}
	for j < len(p) && p[j] == '*' {
		j++
	}
	return j == len(p), nil
}

func padLeft(s *Scope, args []any) (any, error) {
	text, err := s.Budget.String(args[0])
	if err != nil {
		return nil, err
	}
	width, err := integerArgument(args[1])
	if err != nil {
		return nil, err
	}
	pad := " "
	if len(args) == 3 {
		if pad, err = stringArgument(args[2]); err != nil {
			return nil, err
		}
	}
	missing := width - int64(utf8.RuneCountInString(text))
	if utf8.RuneCountInString(pad) != 1 || missing > MaxLength {
		return nil, Errorf("expected one padding character and at most %d of them.", MaxLength)
	}
	if missing <= 0 {
		return text, nil
	}
	if err := s.Budget.Grow(len(text) + int(missing)*len(pad)); err != nil {
		return nil, err
	}
	return strings.Repeat(pad, int(missing)) + text, nil
}

func resolveURI(_ *Budget, args []string) (any, error) {
	base, err := url.Parse(args[0])
	if err != nil || !base.IsAbs() {
		return nil, Errorf("the base URI is not absolute.")
	}
	relative := args[1]
	if strings.HasSuffix(args[0], "/") {
		relative = strings.TrimPrefix(relative, "/")
	}
	out, err := base.Parse(relative)
	if err != nil {
		return nil, Errorf("the relative URI is not valid.")
	}
	return out.String(), nil
}

// lambda is a parsed lambda(...) argument.
type lambda struct {
	names []string
	body  *Node
}

func lambdaArgument(n *Node, low, high int) (lambda, error) {
	if n.Name != "lambda" || len(n.Path) > 0 || len(n.Args) < low+1 || len(n.Args) > high+1 {
		return lambda{}, Errorf("The template function expects a lambda function with %d to %d variables.", low, high)
	}
	out := lambda{body: n.Args[len(n.Args)-1]}
	for _, arg := range n.Args[:len(n.Args)-1] {
		name, ok := arg.Literal.(string)
		if !ok || len(arg.Path) > 0 {
			return lambda{}, Errorf("The template function 'lambda' declares its variables as strings.")
		}
		out.names = append(out.names, name)
	}
	return out, nil
}

// apply runs a lambda; it ignores values its author did not name.
func (l lambda) apply(s *Scope, values ...any) (any, error) {
	return s.bind(l.names, values, l.body)
}

func (l lambda) truth(s *Scope, values ...any) (bool, error) {
	value, err := l.apply(s, values...)
	truth, ok := value.(bool)
	if err == nil && !ok {
		err = Errorf("The template function expects a lambda function that returns a boolean.")
	}
	return truth, err
}

func (l lambda) key(s *Scope, values ...any) (string, error) {
	value, err := l.apply(s, values...)
	key, ok := value.(string)
	if err == nil && !ok {
		err = Errorf("The template function expects a lambda function that returns a string.")
	}
	return key, err
}

// over adapts a function of an array and one lambda function.
func over(low, high int, f func(s *Scope, items []any, l lambda) (any, error)) *Function {
	return &Function{Min: 2, Max: 2, Lazy: func(s *Scope, args []*Node) (any, error) {
		l, err := lambdaArgument(args[1], low, high)
		if err != nil {
			return nil, err
		}
		items, err := s.items(args[0])
		if err != nil {
			return nil, err
		}
		return f(s, items, l)
	}}
}

func (s *Scope) items(n *Node) ([]any, error) {
	value, err := s.Eval(n)
	if err != nil {
		return nil, err
	}
	items, ok := value.([]any)
	if !ok {
		return nil, Errorf("The template function expects an array, got %s.", kindOf(value))
	}
	return items, nil
}

func sorted(s *Scope, items []any, l lambda) (any, error) {
	out := append([]any{}, items...)
	var failure error
	sort.SliceStable(out, func(i, j int) bool {
		if failure != nil {
			return false
		}
		less, err := l.truth(s, out[i], out[j])
		if err != nil {
			failure = err
		}
		return less
	})
	return out, failure
}

func reduce(s *Scope, args []*Node) (any, error) {
	l, err := lambdaArgument(args[2], 2, 3)
	if err != nil {
		return nil, err
	}
	items, err := s.items(args[0])
	if err != nil {
		return nil, err
	}
	total, err := s.Eval(args[1])
	for i := 0; i < len(items) && err == nil; i++ {
		total, err = l.apply(s, total, items[i], int64(i))
	}
	return total, err
}

func toObject(s *Scope, args []*Node) (any, error) {
	key, err := lambdaArgument(args[1], 1, 1)
	if err != nil {
		return nil, err
	}
	items, err := s.items(args[0])
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, item := range items {
		name, err := key.key(s, item)
		if err != nil {
			return nil, err
		}
		if len(args) == 3 {
			value, err := lambdaArgument(args[2], 1, 1)
			if err != nil {
				return nil, err
			}
			if item, err = value.apply(s, item); err != nil {
				return nil, err
			}
		}
		out[name] = item
	}
	return out, nil
}

func mapValues(s *Scope, args []*Node) (any, error) {
	l, err := lambdaArgument(args[1], 1, 1)
	if err != nil {
		return nil, err
	}
	value, err := s.Eval(args[0])
	if err != nil {
		return nil, err
	}
	object, err := objectArgument(value)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	for name, member := range object {
		if out[name], err = l.apply(s, member); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func createObject(s *Scope, args []any) (any, error) {
	if len(args)%2 != 0 {
		return nil, Errorf("expected pairs of a name and a value.")
	}
	out := map[string]any{}
	for i := 0; i < len(args); i += 2 {
		name, err := stringArgument(args[i])
		if err != nil {
			return nil, err
		}
		out[name] = args[i+1]
	}
	return out, nil
}

func entries(s *Scope, args []any) (any, error) {
	object, err := objectArgument(args[0])
	if err != nil {
		return nil, err
	}
	if err := s.Budget.Step(len(object)); err != nil {
		return nil, err
	}
	out := []any{}
	for _, key := range sortedKeys(object) {
		out = append(out, map[string]any{"key": key, "value": object[key]})
	}
	return out, nil
}

// fromEnd reads an element by its one-based distance from the end.
func fromEnd(try bool) *Function {
	return call(2, 2, func(s *Scope, args []any) (any, error) {
		if try && args[0] == nil {
			return nil, nil
		}
		items, err := arrayArgument(args[0])
		if err != nil {
			return nil, err
		}
		n, err := integerArgument(args[1])
		if err != nil {
			return nil, err
		}
		if n < 1 || n > int64(len(items)) {
			if try {
				return nil, nil
			}
			return nil, Errorf("the index is out of bounds.")
		}
		return items[int64(len(items))-n], nil
	})
}

func tryGet(s *Scope, args []any) (any, error) {
	value := args[0]
	for _, key := range args[1:] {
		if value == nil {
			return nil, nil
		}
		found, _, err := s.Budget.member(value, key, "(computed)")
		if err != nil {
			return nil, err
		}
		value = found
	}
	return value, nil
}

func prefixArgument(value any) (netip.Prefix, error) {
	text, err := stringArgument(value)
	if err != nil {
		return netip.Prefix{}, err
	}
	prefix, err := netip.ParsePrefix(text)
	if err != nil {
		return netip.Prefix{}, Errorf("the value is not a network in CIDR notation.")
	}
	return prefix.Masked(), nil
}

// offset returns the address n after a, or false beyond the address space.
func offset(a netip.Addr, n *big.Int) (netip.Addr, bool) {
	raw := a.AsSlice()
	sum := new(big.Int).Add(new(big.Int).SetBytes(raw), n)
	if sum.BitLen() > len(raw)*8 || sum.Sign() < 0 {
		return netip.Addr{}, false
	}
	out, ok := netip.AddrFromSlice(sum.FillBytes(raw))
	return out, ok
}

func power(bits int) *big.Int { return new(big.Int).Lsh(big.NewInt(1), uint(bits)) }

func parseCIDR(_ *Scope, args []any) (any, error) {
	prefix, err := prefixArgument(args[0])
	if err != nil {
		return nil, err
	}
	free := prefix.Addr().BitLen() - prefix.Bits()
	last, _ := offset(prefix.Addr(), new(big.Int).Sub(power(free), big.NewInt(1)))
	mask := new(big.Int).Sub(power(prefix.Addr().BitLen()), power(free))
	netmask, _ := netip.AddrFromSlice(mask.FillBytes(prefix.Addr().AsSlice()))
	out := map[string]any{"network": prefix.Addr().String(), "netmask": netmask.String(), "cidr": int64(prefix.Bits()),
		"firstUsable": prefix.Addr().String(), "lastUsable": last.String()}
	if prefix.Addr().Is4() {
		out["broadcast"] = last.String()
		if free > 1 {
			out["firstUsable"], out["lastUsable"] = prefix.Addr().Next().String(), last.Prev().String()
		}
	}
	return out, nil
}

func cidrSubnet(_ *Scope, args []any) (any, error) {
	prefix, err := prefixArgument(args[0])
	if err != nil {
		return nil, err
	}
	bits, err := integerArgument(args[1])
	if err != nil {
		return nil, err
	}
	index, err := integerArgument(args[2])
	if err != nil {
		return nil, err
	}
	size := prefix.Addr().BitLen()
	if bits < int64(prefix.Bits()) || bits > int64(size) || index < 0 || big.NewInt(index).Cmp(power(int(bits)-prefix.Bits())) >= 0 {
		return nil, Errorf("the network has no subnet of that size with that index.")
	}
	at, _ := offset(prefix.Addr(), new(big.Int).Mul(big.NewInt(index), power(size-int(bits))))
	return netip.PrefixFrom(at, int(bits)).String(), nil
}

func cidrHost(_ *Scope, args []any) (any, error) {
	prefix, err := prefixArgument(args[0])
	if err != nil {
		return nil, err
	}
	index, err := integerArgument(args[1])
	if err != nil {
		return nil, err
	}
	at, ok := offset(prefix.Addr(), new(big.Int).Add(big.NewInt(index), big.NewInt(1)))
	if index < 0 || !ok || !prefix.Contains(at) {
		return nil, Errorf("the network has no host with that index.")
	}
	return at.String(), nil
}

func addDate(s *Scope, args []any) (any, error) {
	texts := make([]string, len(args))
	for i, arg := range args {
		text, err := stringArgument(arg)
		if err != nil {
			return nil, err
		}
		texts[i] = text
	}
	base, err := ParseDate(texts[0])
	if err != nil {
		return nil, err
	}
	duration, err := Duration(texts[1])
	if err != nil {
		return nil, err
	}
	base = base.Add(duration)
	if len(texts) == 3 {
		return FormatDate(base, texts[2])
	}
	return base.Format(time.RFC3339Nano), nil
}

func constant(value any) *Function {
	return call(0, 0, func(*Scope, []any) (any, error) { return value, nil })
}

// TemplateLibrary holds the functions of templates that need no state.
var TemplateLibrary = extend(Functions{
	"true": constant(true), "false": constant(false), "null": constant(nil),

	"distinct": call(1, 1, func(s *Scope, args []any) (any, error) {
		items, err := arrayArgument(args[0])
		if err != nil {
			return nil, err
		}
		return distinct(s.Budget, items)
	}),
	"indexfromend":    fromEnd(false),
	"tryindexfromend": fromEnd(true),
	"tryget":          call(2, -1, tryGet),

	"createobject": call(0, -1, createObject),
	"items":        call(1, 1, entries),
	"objectkeys": call(1, 1, func(s *Scope, args []any) (any, error) {
		object, err := objectArgument(args[0])
		if err != nil {
			return nil, err
		}
		out := []any{}
		for _, key := range sortedKeys(object) {
			out = append(out, key)
		}
		return out, s.Budget.Step(len(out))
	}),
	"shallowmerge": call(1, 1, func(s *Scope, args []any) (any, error) {
		items, err := arrayArgument(args[0])
		if err != nil {
			return nil, err
		}
		out := map[string]any{}
		for _, item := range items {
			object, err := objectArgument(item)
			if err != nil {
				return nil, err
			}
			if err := s.Budget.Step(len(object)); err != nil {
				return nil, err
			}
			for key, value := range object {
				out[key] = value
			}
		}
		return out, nil
	}),

	"parsecidr":  call(1, 1, parseCIDR),
	"cidrsubnet": call(3, 3, cidrSubnet),
	"cidrhost":   call(2, 2, cidrHost),

	"lambdavariables": {Min: 1, Max: 1, Lazy: func(s *Scope, args []*Node) (any, error) {
		value, err := s.Eval(args[0])
		if err != nil {
			return nil, err
		}
		name, err := stringArgument(value)
		if err != nil {
			return nil, err
		}
		for v := s.lambda; v != nil; v = v.outer {
			if strings.EqualFold(v.name, name) {
				return v.value, nil
			}
		}
		return nil, Errorf("The lambda variable '%s' is not declared.", args[0].Shown())
	}},
	"filter": over(1, 2, func(s *Scope, items []any, l lambda) (any, error) {
		out := []any{}
		for i, item := range items {
			keep, err := l.truth(s, item, int64(i))
			if err != nil {
				return nil, err
			}
			if keep {
				out = append(out, item)
			}
		}
		return out, nil
	}),
	"map": over(1, 2, func(s *Scope, items []any, l lambda) (any, error) {
		out := make([]any, len(items))
		for i, item := range items {
			value, err := l.apply(s, item, int64(i))
			if err != nil {
				return nil, err
			}
			out[i] = value
		}
		return out, nil
	}),
	"groupby": over(1, 1, func(s *Scope, items []any, l lambda) (any, error) {
		out := map[string]any{}
		for _, item := range items {
			key, err := l.key(s, item)
			if err != nil {
				return nil, err
			}
			group, _ := out[key].([]any)
			out[key] = append(group, item)
		}
		return out, nil
	}),
	"sort":      over(2, 2, sorted),
	"reduce":    {Min: 3, Max: 3, Lazy: reduce},
	"toobject":  {Min: 2, Max: 3, Lazy: toObject},
	"mapvalues": {Min: 2, Max: 2, Lazy: mapValues},

	"datetimeadd": call(2, 3, addDate),
	"datetimefromepoch": call(1, 1, func(_ *Scope, args []any) (any, error) {
		n, err := integerArgument(args[0])
		if err != nil {
			return nil, err
		}
		if n < -62135596800 || n > 253402300799 {
			return nil, Errorf("the epoch time is outside the years 1 to 9999.")
		}
		return time.Unix(n, 0).UTC().Format(time.RFC3339), nil
	}),
	"datetimetoepoch": texts(1, 1, func(_ *Budget, a []string) (any, error) {
		t, err := ParseDate(a[0])
		return t.Unix(), err
	}),

	"guid":         texts(1, -1, guid),
	"uniquestring": texts(1, -1, uniqueString),
	"like":         texts(2, 2, func(b *Budget, a []string) (any, error) { return b.Like(a[0], a[1], true) }),
	"padleft":      call(2, 3, padLeft),
	"uri":          texts(2, 2, resolveURI),
	"format": call(2, -1, func(s *Scope, args []any) (any, error) {
		format, err := stringArgument(args[0])
		if err != nil {
			return nil, err
		}
		return composite(s.Budget, format, args[1:])
	}),
	"base64tojson": call(1, 1, func(s *Scope, args []any) (any, error) {
		encoded, err := stringArgument(args[0])
		if err != nil {
			return nil, err
		}
		if err := s.Budget.Grow(len(encoded)); err != nil {
			return nil, err
		}
		text, err := decodeBase64(encoded)
		if err != nil {
			return nil, err
		}
		return s.Budget.Decode(text.(string))
	}),
})

// extend adds the functions both languages share.
func extend(own Functions) Functions {
	for name, f := range common {
		if own[name] == nil {
			own[name] = f
		}
	}
	return own
}
