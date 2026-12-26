package catalog

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"regexp/syntax"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The walk calls every operation of every service with inputs built from its
// official model: the smallest valid input, one with each optional member and
// one with all of them. Names, IDs and ARNs come from earlier answers, so reads,
// updates and deletes reach stored resources. An operation may refuse such an
// input, but never fail.
func TestEveryOperationAnswersA(t *testing.T) { walkOperations(t, 0, 4) }
func TestEveryOperationAnswersB(t *testing.T) { walkOperations(t, 1, 4) }
func TestEveryOperationAnswersC(t *testing.T) { walkOperations(t, 2, 4) }
func TestEveryOperationAnswersD(t *testing.T) { walkOperations(t, 3, 4) }

// composed services and operations need state of another package, whose tests
// cover them.
var composed = []string{
	"organizations", "application-autoscaling", "cloudcontrol", "billingconductor", "dataexchange StartJob", "datasync CreateLocationS3",
	"ec2 DisassociateSubnetCidrBlock", "ec2 DisassociateVpcCidrBlock", // the VPCs and subnets are rows of the aws package
	"firehose PutRecord", "firehose PutRecordBatch", "kinesisanalyticsv2 StartApplication", "sesv2 ListEmailIdentities",
}

func walkOperations(t *testing.T, part, parts int) {
	h := newHarness(t)
	h.engine.cfg.AuthorizeSnapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}
	for i, b := range h.engine.bindings {
		if i%parts != part || slices.Contains(composed, b.spec.Model) {
			continue
		}
		w := &walker{h: h, b: b, seen: map[string][]string{}, failures: map[string]string{}}
		w.walk()
		for op, failure := range w.failures {
			t.Errorf("%s %s: %s", b.spec.Model, op, failure)
		}
	}
}

// walkVariants is the number of enum values, union members and booleans tried.
const walkVariants = 4

type walker struct {
	h *harness
	b *binding
	// seen holds the text values of earlier inputs and answers by member name,
	// newest first.
	seen map[string][]string
	// lean leaves optional members of nested structures out.
	lean bool
	// variant selects the enum value, the union member and the boolean.
	variant  int
	failures map[string]string
}

// walkOrder runs what creates before what reads, changes and deletes.
func walkOrder(op *Op) int {
	switch op.Kind {
	case Create, Put:
		return 0
	case Tag:
		return 2
	case Read, List, ListTags, Query:
		return 3
	case Update:
		return 4
	case Untag:
		return 5
	case Delete:
		return 7
	}
	for i, verbs := range [][]string{
		{"Create", "Put", "Register", "Import", "Copy", "Allocate", "Request", "Enable"},
		{"Start", "Run", "Send", "Batch", "Submit", "Associate", "Attach", "Add", "Tag", "Accept"},
		{}, {"Get", "Describe", "List", "Search", "Query", "Select"}, {"Update", "Modify", "Set"}, {"Untag", "Stop", "Cancel", "Detach", "Remove", "Disable"},
		{}, {"Delete", "Deregister", "Terminate", "Release"},
	} {
		if slices.ContainsFunc(verbs, func(verb string) bool { return strings.HasPrefix(op.Name, verb) }) {
			return i
		}
	}
	return 4
}

func (w *walker) walk() {
	ops := make([]*Op, 0, len(w.b.ops))
	for _, op := range w.b.ops {
		if !slices.Contains(composed, w.b.spec.Model+" "+op.Name) {
			ops = append(ops, op)
		}
	}
	sort.Slice(ops, func(i, j int) bool {
		if a, b := walkOrder(ops[i]), walkOrder(ops[j]); a != b {
			return a < b
		}
		return ops[i].Name < ops[j].Name
	})
	// The second round finds the resources that the first one created later in
	// the alphabet. Deletes run last.
	for round := range 2 {
		for _, op := range ops {
			if round == 0 && walkOrder(op) == 7 {
				continue
			}
			w.operation(op, round)
		}
	}
}

func (w *walker) operation(op *Op, round int) {
	official := w.b.model.Operations[op.Name].Input
	if official == "" {
		w.call(op, map[string]any{})
		return
	}
	shape := w.b.model.shape(official)
	build := func(members ...string) map[string]any {
		out := map[string]any{}
		for _, name := range members {
			if value, ok := w.value(shape.Members[name], name, 0, 0); ok {
				out[shape.Members[name].wire(name)] = value
			}
		}
		return out
	}
	optional := slices.DeleteFunc(shape.sortedMembers(), func(name string) bool { return slices.Contains(shape.Required, name) })
	input := build(shape.Required...)
	accepted := w.call(op, input)
	if !accepted {
		w.lean = true
		input = build(shape.Required...)
		accepted = w.call(op, input)
		w.lean = false
	}
	if round == 0 && len(shape.Required) > 0 {
		w.call(op, map[string]any{})
	}
	for w.variant = 1; w.variant < walkVariants; w.variant++ {
		w.call(op, build(shape.Required...))
	}
	w.variant = 0
	if len(optional) == 0 {
		return
	}
	for w.variant = range walkVariants {
		w.call(op, build(append(slices.Clone(shape.Required), optional...)...))
	}
	w.variant = 0
	// Optional members are added one at a time; the ones an accepted request
	// can hold stay for the next.
	for _, name := range optional {
		wire := shape.Members[name].wire(name)
		kind := w.b.model.shape(shape.Members[name].Shape).Type
		for _, w.lean = range []bool{false, true} {
			value, ok := w.value(shape.Members[name], name, 0, 0)
			if !ok || w.lean && kind != "structure" && kind != "list" {
				continue
			}
			input[wire] = value
			if w.call(op, input) {
				accepted = true
				break
			} else if accepted {
				delete(input, wire)
			}
		}
	}
	w.lean = false
}

// call reports whether the operation accepted the input.
func (w *walker) call(op *Op, raw map[string]any) (accepted bool) {
	w.h.now = w.h.now.Add(time.Minute)
	// JSON numbers arrive as their text.
	data, _ := json.Marshal(raw)
	raw, err := decodeJSONObject(data)
	if err != nil {
		return false
	}
	defer func() {
		if failure := recover(); failure != nil {
			w.fail(op, raw, fmt.Sprintf("panic: %v\n%s", failure, debug.Stack()))
		}
	}()
	request := func() *http.Request {
		req := httptest.NewRequest("POST", "/", nil)
		sign(req, w.b.signingName(), "us-east-1")
		return req
	}
	send := func(writer http.ResponseWriter) { w.h.engine.run(writer, request(), w.b, op, "us-east-1", raw) }
	w.h.sweepFaults("walk "+w.b.spec.Model+" "+op.Name, send)
	w.h.sweepInputs(w, request, op, "us-east-1", raw)
	recorder := httptest.NewRecorder()
	send(recorder)
	if recorder.Code >= 500 && recorder.Code != 501 {
		w.fail(op, raw, fmt.Sprintf("%d %.300s", recorder.Code, recorder.Body.String()))
	}
	if recorder.Code >= 300 {
		return false
	}
	w.remember("", raw)
	if body := recorder.Body.Bytes(); w.b.model.Metadata.Protocol == "query" {
		w.rememberXML(string(body))
	} else {
		var answer any
		if json.Unmarshal(body, &answer) == nil {
			w.remember("", answer)
		}
	}
	return true
}

func (w *walker) fail(op *Op, raw map[string]any, failure string) {
	if w.failures[op.Name] == "" {
		data, _ := json.Marshal(raw)
		w.failures[op.Name] = fmt.Sprintf("%s\ninput %.600s", failure, data)
	}
}

func (w *walker) remember(name string, value any) {
	switch v := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			item := v[key]
			// Arn in a Widget is also the WidgetArn of another operation.
			if text, ok := item.(string); ok && (strings.EqualFold(key, "arn") || strings.EqualFold(key, "id") || strings.EqualFold(key, "name")) {
				w.keep(name+key, text)
			}
			w.remember(key, item)
		}
	case []any:
		for _, item := range v {
			w.remember(strings.TrimSuffix(name, "s"), item)
		}
	case string:
		w.keep(name, v)
	}
}

func (w *walker) rememberXML(document string) {
	decoder, name := xml.NewDecoder(strings.NewReader(document)), ""
	for {
		token, err := decoder.Token()
		if err != nil {
			return
		}
		switch v := token.(type) {
		case xml.StartElement:
			name = v.Name.Local
		case xml.CharData:
			if text := strings.TrimSpace(string(v)); text != "" {
				w.keep(name, text)
			}
		}
	}
}

func (w *walker) keep(name, text string) {
	if text == "" || len(text) > 2048 {
		return
	}
	name = strings.ToLower(name)
	kept := slices.DeleteFunc(w.seen[name], func(old string) bool { return old == text })
	w.seen[name] = append([]string{text}, kept[:min(len(kept), 7)]...)
	if strings.HasPrefix(text, "arn:") && name != "arn" {
		w.keep("arn", text)
	}
}

// value builds a value of the member's shape. grow lengthens text and lists
// until the shape accepts them.
func (w *walker) value(member Member, name string, depth, grow int) (any, bool) {
	shape := w.b.model.shape(member.Shape)
	switch shape.Type {
	case "structure":
		if shape.Document {
			return map[string]any{"walk": "a"}, true
		}
		if depth > 6 {
			return nil, false
		}
		names := shape.sortedMembers()
		if shape.Union && len(names) > 1 {
			names = []string{names[w.variant%len(names)]}
		} else if depth > 2 || w.lean && len(shape.Required) > 0 {
			names = shape.Required
		}
		out := map[string]any{}
		for _, inner := range names {
			if value, ok := w.value(shape.Members[inner], inner, depth+1, 0); ok {
				out[shape.Members[inner].wire(inner)] = value
			} else if slices.Contains(shape.Required, inner) {
				return nil, false
			}
		}
		return out, true
	case "list":
		size, out := 1, []any{}
		if shape.Min != nil {
			size = max(1, int(*shape.Min))
		}
		for i := range min(size, 32) {
			value, ok := w.value(*shape.Member, strings.TrimSuffix(name, "s"), depth+1, i)
			if !ok {
				return nil, false
			}
			out = append(out, value)
		}
		return out, true
	case "map":
		key, ok := w.value(*shape.Key, "key", depth+1, 0)
		value, valid := w.value(*shape.Value, "value", depth+1, 0)
		if !ok || !valid {
			return nil, false
		}
		return map[string]any{fmt.Sprint(key): value}, true
	case "string":
		return w.text(shape, name, grow)
	case "integer", "long", "float", "double":
		n := 1.0
		if shape.Min != nil {
			n = max(n, *shape.Min)
		}
		if shape.Max != nil {
			n = min(n, *shape.Max)
		}
		return json.Number(strconv.FormatFloat(math.Trunc(n), 'f', -1, 64)), true
	case "boolean":
		return w.variant%2 == 0, true
	case "timestamp":
		return json.Number(strconv.FormatInt(w.h.now.Unix()+int64(grow), 10)), true
	case "blob":
		return base64.StdEncoding.EncodeToString([]byte("walk")), true
	}
	return nil, false
}

var walkReference = regexp.MustCompile("<[A-Za-z]+>")

// walkHints are values for members that refer to something outside the service,
// by the end of the member's name. 0a differs between the elements of a list.
var walkHints = [][]string{
	{"accountid", "000000000000"}, {"catalogid", "000000000000"}, {"registryid", "000000000000"}, {"ownerid", "000000000000"},
	{"region", "us-east-1"}, {"availabilityzone", "us-east-1a", "use1-az1"}, {"availabilityzoneid", "use1-az1"},
	{"vpcid", "vpc-0123456789abcdef0"}, {"subnet", "subnet-0123456789abcd0a0"}, {"subnetid", "subnet-0123456789abcd0a0"},
	{"securitygroup", "sg-0123456789abcd0a0"}, {"securitygroupid", "sg-0123456789abcd0a0"}, {"instanceid", "i-0123456789abcdef0"},
	{"rolearn", "arn:aws:iam::000000000000:role/walk"}, {"role", "arn:aws:iam::000000000000:role/walk"},
	{"policyarn", "arn:aws:iam::000000000000:policy/walk"},
	{"bucket", "walk-bucket"}, {"bucketname", "walk-bucket"}, {"bucketarn", "arn:aws:s3:::walk-bucket"}, {"s3uri", "s3://walk-bucket/walk/"}, {"s3path", "s3://walk-bucket/walk/"},
	{"topicarn", "arn:aws:sns:us-east-1:000000000000:walk"}, {"functionarn", "arn:aws:lambda:us-east-1:000000000000:function:walk"}, {"lambdaarn", "arn:aws:lambda:us-east-1:000000000000:function:walk"},
	{"cidr", "10.0.0.0/16"}, {"cidrblock", "10.0.0.0/16"}, {"ipaddress", "10.0.0.10"}, {"hostname", "walk.example"}, {"domainname", "walk.example"}, {"email", "walk@walk.example"},
	{"policy", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`},
	{"policydocument", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"*","Resource":"*"}]}`},
	{"scheduleexpression", "rate(1 day)"}, {"schedule", "rate(1 day)"}, {"eventbusname", "walk"},
}

func (w *walker) text(shape *Shape, name string, grow int) (any, bool) {
	accepts := func(text string) bool { return stringRules(shape, text, name) == nil }
	if len(shape.Enum) > 0 {
		return shape.Enum[(w.variant+grow)%len(shape.Enum)], true
	}
	lower := strings.ToLower(name)
	keys := []string{lower}
	if strings.HasSuffix(lower, "arn") {
		keys = append(keys, "arn")
	}
	for _, suffix := range []string{"identifier", "id", "name"} {
		if stem, cut := strings.CutSuffix(lower, suffix); cut {
			keys = append(keys, stem+"id", stem+"arn", stem+"name", suffix)
		}
	}
	for _, key := range keys {
		for _, text := range w.seen[key] {
			if accepts(text) {
				return text, true
			}
		}
	}
	for _, hint := range walkHints {
		if strings.HasSuffix(lower, hint[0]) {
			for _, text := range hint[1:] {
				if grow > 0 {
					text = strings.Replace(text, "0a", fmt.Sprintf("%02x", 16+grow), 1)
				}
				if accepts(text) {
					return text, true
				}
			}
		}
	}
	candidates := []string{"walk", "arn:aws:iam::000000000000:role/walk", "000000000000", "us-east-1", "10.0.0.0/16", "https://walk.example/", "walk@walk.example", "{}", "1"}
	if strings.HasSuffix(lower, "arn") {
		candidates[0], candidates[1] = candidates[1], candidates[0]
	}
	if grow > 0 {
		candidates[0] += strconv.Itoa(grow)
	}
	if shape.Pattern != "" {
		if tree, err := syntax.Parse(shape.Pattern, syntax.Perl); err == nil {
			for _, more := range []int{0, 1, 3, 7, 15, 31, 63, 127} {
				candidates = append(candidates, sample(tree.Simplify(), more))
			}
		}
	}
	for size := 1; size <= 128; size *= 2 {
		candidates = append(candidates, strings.Repeat("a", size))
	}
	for _, text := range candidates {
		if accepts(text) {
			return text, true
		}
	}
	return nil, false
}

// sample writes a short text that the pattern matches. more lengthens every
// repetition that has no upper bound.
func sample(tree *syntax.Regexp, more int) string {
	switch tree.Op {
	case syntax.OpLiteral:
		return string(tree.Rune)
	case syntax.OpCharClass:
		for _, want := range "a0A-" {
			for i := 0; i+1 < len(tree.Rune); i += 2 {
				if tree.Rune[i] <= want && want <= tree.Rune[i+1] {
					return string(want)
				}
			}
		}
		if len(tree.Rune) > 0 {
			return string(tree.Rune[0])
		}
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return "a"
	case syntax.OpStar:
		return strings.Repeat(sample(tree.Sub[0], more), more)
	case syntax.OpPlus:
		return strings.Repeat(sample(tree.Sub[0], more), 1+more)
	case syntax.OpCapture, syntax.OpAlternate:
		return sample(tree.Sub[0], more)
	case syntax.OpConcat:
		out := ""
		for _, sub := range tree.Sub {
			out += sample(sub, more)
		}
		return out
	}
	return ""
}
