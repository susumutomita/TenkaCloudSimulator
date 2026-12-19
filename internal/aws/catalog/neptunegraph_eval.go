package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Simulator limits of the openCypher evaluator. AWS documents none of them
// except the string length.
const (
	ngMaxQueryBytes  = 65536
	ngMaxNodes       = 5000
	ngMaxEdges       = 10000
	ngMaxDataBytes   = 4 << 20
	ngMaxRows        = 10000
	ngMaxResultBytes = 16 << 20
)

// ngProps holds property values: string, int64, float64 or bool. Its JSON
// form keeps integers and floating-point numbers apart, so 2 and 2.0 are read
// back as the values that were written.
type ngProps map[string]any

func (p ngProps) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, key := range neptuneSortedKeys(p) {
		if i > 0 {
			b.WriteByte(',')
		}
		name, _ := json.Marshal(key)
		b.Write(name)
		b.WriteByte(':')
		ngWriteScalar(&b, p[key])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (p *ngProps) UnmarshalJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var raw map[string]any
	if err := decoder.Decode(&raw); err != nil {
		return err
	}
	out := ngProps{}
	for key, value := range raw {
		switch v := value.(type) {
		case json.Number:
			if strings.ContainsAny(v.String(), ".eE") {
				f, err := v.Float64()
				if err != nil {
					return err
				}
				out[key] = f
			} else {
				n, err := v.Int64()
				if err != nil {
					return err
				}
				out[key] = n
			}
		case string, bool:
			out[key] = v
		default:
			return fmt.Errorf("unsupported stored property %s", key)
		}
	}
	*p = out
	return nil
}

func neptuneSortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// ngWriteScalar writes nil, a string, an integer, a float that always reads
// back as a float, or a boolean.
func ngWriteScalar(b *bytes.Buffer, value any) {
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case string:
		text, _ := json.Marshal(v)
		b.Write(text)
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case float64:
		text := strconv.FormatFloat(v, 'g', -1, 64)
		if !strings.ContainsAny(text, ".eE") {
			text += ".0"
		}
		b.WriteString(text)
	case bool:
		b.WriteString(strconv.FormatBool(v))
	}
}

type ngNode struct {
	ID     string   `json:"id"`
	Labels []string `json:"labels,omitempty"`
	Props  ngProps  `json:"props,omitempty"`
}

type ngEdge struct {
	ID    string  `json:"id"`
	Type  string  `json:"type"`
	Start string  `json:"start"`
	End   string  `json:"end"`
	Props ngProps `json:"props,omitempty"`
}

// ngGraphData is the stored content of one graph or snapshot.
type ngGraphData struct {
	Nodes []*ngNode `json:"nodes"`
	Edges []*ngEdge `json:"edges"`
}

func ngDecodeData(text string) (*ngGraphData, error) {
	data := &ngGraphData{}
	if text == "" {
		return data, nil
	}
	if err := json.Unmarshal([]byte(text), data); err != nil {
		return nil, fmt.Errorf("stored Neptune Analytics graph data is unreadable: %w", err)
	}
	nodes := map[string]bool{}
	for _, n := range data.Nodes {
		if n == nil || n.ID == "" || nodes[n.ID] {
			return nil, fmt.Errorf("stored Neptune Analytics graph data has an invalid node")
		}
		nodes[n.ID] = true
	}
	for _, e := range data.Edges {
		if e == nil || e.ID == "" || e.Type == "" || !nodes[e.Start] || !nodes[e.End] {
			return nil, fmt.Errorf("stored Neptune Analytics graph data has an invalid relationship")
		}
	}
	return data, nil
}

func (d *ngGraphData) encode() (string, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return "", err
	}
	if len(raw) > ngMaxDataBytes {
		return "", ngUnprocessable("STORAGE_LIMIT_EXCEEDED", "The graph data would exceed the simulator's %d-byte limit.", ngMaxDataBytes)
	}
	return string(raw), nil
}

// ngRef is a variable's value in one row: a node, a relationship or null.
type ngRef struct {
	node *ngNode
	edge *ngEdge
}

type ngRow struct {
	vars map[string]ngRef
	used map[*ngEdge]bool
}

func (r ngRow) clone() ngRow {
	out := ngRow{vars: make(map[string]ngRef, len(r.vars)+2), used: make(map[*ngEdge]bool, len(r.used)+1)}
	for k, v := range r.vars {
		out.vars[k] = v
	}
	for k, v := range r.used {
		out.used[k] = v
	}
	return out
}

// ngEval runs one parsed query against graph data it may change in place.
type ngEval struct {
	query    *cypherQuery
	params   map[string]any
	data     *ngGraphData
	deadline time.Time
	steps    int
	newID    func() (string, error)
	changed  bool
	byID     map[string]*ngNode
	out      map[string][]*ngEdge
	in       map[string][]*ngEdge
}

func ngUnprocessable(reason, format string, args ...any) error {
	return &fault{kind: "validation", code: "UnprocessableException", message: fmt.Sprintf(format, args...), fields: map[string]any{"reason": reason}}
}

func (e *ngEval) tick() error {
	e.steps++
	if e.steps%256 == 0 && !e.deadline.IsZero() && time.Now().After(e.deadline) {
		return ngUnprocessable("QUERY_TIMEOUT", "The query exceeded queryTimeoutMilliseconds.")
	}
	return nil
}

func (e *ngEval) index() {
	e.byID = make(map[string]*ngNode, len(e.data.Nodes))
	e.out = map[string][]*ngEdge{}
	e.in = map[string][]*ngEdge{}
	for _, n := range e.data.Nodes {
		e.byID[n.ID] = n
	}
	for _, edge := range e.data.Edges {
		e.out[edge.Start] = append(e.out[edge.Start], edge)
		e.in[edge.End] = append(e.in[edge.End], edge)
	}
}

// resolve gives a literal or the value of a parameter.
func (e *ngEval) resolve(v cypherValue) (any, error) {
	if v.param == "" {
		return v.literal, nil
	}
	value, ok := e.params[v.param]
	if !ok {
		return nil, &cypherError{reason: "ILLEGAL_ARGUMENT", message: fmt.Sprintf("The parameter $%s is not given.", v.param)}
	}
	return value, nil
}

// ngParams converts the request's document parameters to property values.
// Lists and maps are kept as nil-typed markers and refused where they are used.
func ngParams(raw map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(raw))
	for name, value := range raw {
		switch v := value.(type) {
		case string:
			if strings.ContainsRune(v, 0) {
				return nil, &cypherError{reason: "ILLEGAL_ARGUMENT", message: fmt.Sprintf("The parameter $%s contains a NUL character.", name)}
			}
			out[name] = v
		case bool:
			out[name] = v
		case json.Number:
			// The decoder keeps a document number as its exact text: a number
			// without a fraction or exponent is a 64-bit integer, others a float.
			text := v.String()
			if !strings.ContainsAny(text, ".eE") {
				n, err := strconv.ParseInt(text, 10, 64)
				if err != nil {
					return nil, &cypherError{reason: "ILLEGAL_ARGUMENT", message: fmt.Sprintf("The integer parameter $%s is outside the 64-bit range.", name)}
				}
				out[name] = n
				continue
			}
			f, err := strconv.ParseFloat(text, 64)
			if err != nil {
				return nil, &cypherError{reason: "ILLEGAL_ARGUMENT", message: fmt.Sprintf("The number parameter $%s is outside the 64-bit floating-point range.", name)}
			}
			out[name] = f
		default:
			out[name] = ngUnsupportedParam{}
		}
	}
	return out, nil
}

type ngUnsupportedParam struct{}

// storable checks a property value about to be written or compared.
func ngStorable(value any) error {
	if _, ok := value.(ngUnsupportedParam); ok {
		return cypherUnsupported("List and map parameter values are not part of the supported openCypher subset.")
	}
	return nil
}

func ngPropertyKey(key string) error {
	if strings.HasPrefix(key, "~") {
		return cypherUnsupported("Reserved property names such as ~id are not part of the supported openCypher subset; node and relationship identifiers are generated.")
	}
	return nil
}

func ngHasLabels(n *ngNode, labels []string) bool {
	for _, want := range labels {
		found := false
		for _, have := range n.Labels {
			if have == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (e *ngEval) propsMatch(have ngProps, want []cypherProp) (bool, error) {
	for _, p := range want {
		value, err := e.resolve(p.value)
		if err != nil {
			return false, err
		}
		if err := ngStorable(value); err != nil {
			return false, err
		}
		if eq := ngEquals(have[p.key], value); eq == nil || !*eq {
			return false, nil
		}
	}
	return true, nil
}

func (e *ngEval) nodeMatches(n *ngNode, pattern cypherNodePattern) (bool, error) {
	if !ngHasLabels(n, pattern.labels) {
		return false, nil
	}
	return e.propsMatch(n.Props, pattern.props)
}

// match expands every row through every MATCH pattern.
func (e *ngEval) match() ([]ngRow, error) {
	rows := []ngRow{{vars: map[string]ngRef{}, used: map[*ngEdge]bool{}}}
	anonymous := 0
	name := func(v string) string {
		if v != "" {
			return v
		}
		anonymous++
		return "#" + strconv.Itoa(anonymous)
	}
	for _, path := range e.query.match {
		nodeNames := make([]string, len(path.nodes))
		for i, n := range path.nodes {
			nodeNames[i] = name(n.variable)
		}
		relNames := make([]string, len(path.rels))
		for i, r := range path.rels {
			relNames[i] = name(r.variable)
		}
		var next []ngRow
		for _, row := range rows {
			expanded, err := e.expandStart(row, path, nodeNames, relNames)
			if err != nil {
				return nil, err
			}
			next = append(next, expanded...)
			if len(next) > ngMaxRows {
				return nil, ngUnprocessable("INTERNAL_LIMIT_EXCEEDED", "The query produced more than the simulator's %d intermediate rows.", ngMaxRows)
			}
		}
		rows = next
	}
	return rows, nil
}

func (e *ngEval) expandStart(row ngRow, path cypherPath, nodeNames, relNames []string) ([]ngRow, error) {
	var out []ngRow
	first := path.nodes[0]
	candidates := e.data.Nodes
	if bound, ok := row.vars[nodeNames[0]]; ok {
		candidates = []*ngNode{bound.node}
	}
	for _, n := range candidates {
		if err := e.tick(); err != nil {
			return nil, err
		}
		ok, err := e.nodeMatches(n, first)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		start := row.clone()
		start.vars[nodeNames[0]] = ngRef{node: n}
		rows, err := e.expandStep(start, path, nodeNames, relNames, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
		if len(out) > ngMaxRows {
			return nil, ngUnprocessable("INTERNAL_LIMIT_EXCEEDED", "The query produced more than the simulator's %d intermediate rows.", ngMaxRows)
		}
	}
	return out, nil
}

func (e *ngEval) expandStep(row ngRow, path cypherPath, nodeNames, relNames []string, step int) ([]ngRow, error) {
	if step == len(path.rels) {
		return []ngRow{row}, nil
	}
	rel := path.rels[step]
	from := row.vars[nodeNames[step]].node
	edges := e.in[from.ID]
	if rel.outgoing {
		edges = e.out[from.ID]
	}
	var out []ngRow
	for _, edge := range edges {
		if err := e.tick(); err != nil {
			return nil, err
		}
		if row.used[edge] || len(rel.types) > 0 && edge.Type != rel.types[0] {
			continue
		}
		ok, err := e.propsMatch(edge.Props, rel.props)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		otherID := edge.Start
		if rel.outgoing {
			otherID = edge.End
		}
		other := e.byID[otherID]
		if bound, ok := row.vars[nodeNames[step+1]]; ok && bound.node != other {
			continue
		}
		ok, err = e.nodeMatches(other, path.nodes[step+1])
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		nextRow := row.clone()
		nextRow.used[edge] = true
		nextRow.vars[relNames[step]] = ngRef{edge: edge}
		nextRow.vars[nodeNames[step+1]] = ngRef{node: other}
		rows, err := e.expandStep(nextRow, path, nodeNames, relNames, step+1)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
		if len(out) > ngMaxRows {
			return nil, ngUnprocessable("INTERNAL_LIMIT_EXCEEDED", "The query produced more than the simulator's %d intermediate rows.", ngMaxRows)
		}
	}
	return out, nil
}

// operand evaluates a variable, property, literal or parameter in a row.
func (e *ngEval) operand(x *cypherExpr, row ngRow) (any, error) {
	switch x.op {
	case "var":
		ref := row.vars[x.variable]
		if ref.node != nil {
			return ref.node, nil
		}
		if ref.edge != nil {
			return ref.edge, nil
		}
		return nil, nil
	case "prop":
		ref := row.vars[x.variable]
		if ref.node != nil {
			return ref.node.Props[x.key], nil
		}
		if ref.edge != nil {
			return ref.edge.Props[x.key], nil
		}
		return nil, nil
	}
	value, err := e.resolve(x.value)
	if err != nil {
		return nil, err
	}
	return value, ngStorable(value)
}

// predicate evaluates WHERE with openCypher's three-valued logic: nil is null.
func (e *ngEval) predicate(x *cypherExpr, row ngRow) (*bool, error) {
	switch x.op {
	case "and", "or":
		left, err := e.predicate(x.args[0], row)
		if err != nil {
			return nil, err
		}
		right, err := e.predicate(x.args[1], row)
		if err != nil {
			return nil, err
		}
		return ngLogic(x.op, left, right), nil
	case "not":
		inner, err := e.predicate(x.args[0], row)
		if err != nil || inner == nil {
			return nil, err
		}
		v := !*inner
		return &v, nil
	case "isnull", "notnull":
		value, err := e.operand(x.args[0], row)
		if err != nil {
			return nil, err
		}
		v := (value == nil) == (x.op == "isnull")
		return &v, nil
	}
	left, err := e.operand(x.args[0], row)
	if err != nil {
		return nil, err
	}
	right, err := e.operand(x.args[1], row)
	if err != nil {
		return nil, err
	}
	switch x.cmp {
	case "=":
		return ngEquals(left, right), nil
	case "<>":
		eq := ngEquals(left, right)
		if eq == nil {
			return nil, nil
		}
		v := !*eq
		return &v, nil
	}
	order, ok := ngCompare(left, right)
	if !ok {
		return nil, nil
	}
	var v bool
	switch x.cmp {
	case "<":
		v = order < 0
	case "<=":
		v = order <= 0
	case ">":
		v = order > 0
	default:
		v = order >= 0
	}
	return &v, nil
}

func ngLogic(op string, left, right *bool) *bool {
	t, f := true, false
	if op == "and" {
		if left != nil && !*left || right != nil && !*right {
			return &f
		}
		if left == nil || right == nil {
			return nil
		}
		return &t
	}
	if left != nil && *left || right != nil && *right {
		return &t
	}
	if left == nil || right == nil {
		return nil
	}
	return &f
}

// ngEquals is openCypher equality: null when either side is null, numbers
// compare by value, other values only within their own type.
func ngEquals(left, right any) *bool {
	if left == nil || right == nil {
		return nil
	}
	v := false
	if order, ok := ngCompare(left, right); ok {
		v = order == 0
	} else {
		switch l := left.(type) {
		case bool:
			r, same := right.(bool)
			v = same && l == r
		case *ngNode:
			v = l == right
		case *ngEdge:
			v = l == right
		}
	}
	return &v
}

// ngCompare orders two numbers or two strings.
func ngCompare(left, right any) (int, bool) {
	switch l := left.(type) {
	case string:
		r, ok := right.(string)
		if !ok {
			return 0, false
		}
		return strings.Compare(l, r), true
	case int64:
		switch r := right.(type) {
		case int64:
			return cmpOrdered(l, r), true
		case float64:
			return ngCompareFloat(float64(l), r)
		}
	case float64:
		switch r := right.(type) {
		case int64:
			return ngCompareFloat(l, float64(r))
		case float64:
			return ngCompareFloat(l, r)
		}
	}
	return 0, false
}

func cmpOrdered[T int64 | float64](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// ngCompareFloat orders two numbers; no NaN can be stored or written in a query.
func ngCompareFloat(a, b float64) (int, bool) { return cmpOrdered(a, b), true }

// run evaluates the query and returns the openCypher JSON result document.
func (e *ngEval) run() ([]byte, error) {
	e.index()
	rows := []ngRow{{vars: map[string]ngRef{}, used: map[*ngEdge]bool{}}}
	if len(e.query.match) > 0 {
		var err error
		if rows, err = e.match(); err != nil {
			return nil, err
		}
	}
	if e.query.where != nil {
		kept := rows[:0]
		for _, row := range rows {
			ok, err := e.predicate(e.query.where, row)
			if err != nil {
				return nil, err
			}
			if ok != nil && *ok {
				kept = append(kept, row)
			}
		}
		rows = kept
	}
	var err error
	switch {
	case len(e.query.create) > 0:
		err = e.create(rows)
	case len(e.query.set) > 0:
		err = e.set(rows)
	case e.query.deletes():
		err = e.remove(rows)
	}
	if err != nil {
		return nil, err
	}
	if e.changed {
		e.prune()
		if len(e.data.Nodes) > ngMaxNodes || len(e.data.Edges) > ngMaxEdges {
			return nil, ngUnprocessable("STORAGE_LIMIT_EXCEEDED", "A graph holds at most %d nodes and %d relationships in the simulator.", ngMaxNodes, ngMaxEdges)
		}
	}
	return e.results(rows)
}

func (e *ngEval) newNode(pattern cypherNodePattern) (*ngNode, error) {
	id, err := e.newID()
	if err != nil {
		return nil, err
	}
	n := &ngNode{ID: id, Props: ngProps{}}
	for _, label := range pattern.labels {
		if !ngHasLabels(n, []string{label}) {
			n.Labels = append(n.Labels, label)
		}
	}
	for _, p := range pattern.props {
		if err := ngPropertyKey(p.key); err != nil {
			return nil, err
		}
		value, err := e.resolve(p.value)
		if err != nil {
			return nil, err
		}
		if err := ngStorable(value); err != nil {
			return nil, err
		}
		if value != nil {
			n.Props[p.key] = value
		}
	}
	e.data.Nodes = append(e.data.Nodes, n)
	e.byID[n.ID] = n
	return n, nil
}

func (e *ngEval) create(rows []ngRow) error {
	for _, row := range rows {
		if err := e.tick(); err != nil {
			return err
		}
		for _, path := range e.query.create {
			nodes := make([]*ngNode, len(path.nodes))
			for i, pattern := range path.nodes {
				// bindVariables lets only node variables reach a node pattern.
				if bound, ok := row.vars[pattern.variable]; ok && pattern.variable != "" {
					nodes[i] = bound.node
					continue
				}
				n, err := e.newNode(pattern)
				if err != nil {
					return err
				}
				nodes[i] = n
				if pattern.variable != "" {
					row.vars[pattern.variable] = ngRef{node: n}
				}
			}
			for i, rel := range path.rels {
				id, err := e.newID()
				if err != nil {
					return err
				}
				edge := &ngEdge{ID: id, Type: rel.types[0], Start: nodes[i].ID, End: nodes[i+1].ID, Props: ngProps{}}
				if !rel.outgoing {
					edge.Start, edge.End = edge.End, edge.Start
				}
				for _, p := range rel.props {
					if err := ngPropertyKey(p.key); err != nil {
						return err
					}
					value, err := e.resolve(p.value)
					if err != nil {
						return err
					}
					if err := ngStorable(value); err != nil {
						return err
					}
					if value != nil {
						edge.Props[p.key] = value
					}
				}
				e.data.Edges = append(e.data.Edges, edge)
				e.out[edge.Start] = append(e.out[edge.Start], edge)
				e.in[edge.End] = append(e.in[edge.End], edge)
				if rel.variable != "" {
					row.vars[rel.variable] = ngRef{edge: edge}
				}
			}
			e.changed = true
		}
		if len(e.data.Nodes) > ngMaxNodes || len(e.data.Edges) > ngMaxEdges {
			return ngUnprocessable("STORAGE_LIMIT_EXCEEDED", "A graph holds at most %d nodes and %d relationships in the simulator.", ngMaxNodes, ngMaxEdges)
		}
	}
	return nil
}

func (e *ngEval) set(rows []ngRow) error {
	for _, row := range rows {
		for _, s := range e.query.set {
			if err := ngPropertyKey(s.key); err != nil {
				return err
			}
			value, err := e.resolve(s.value)
			if err != nil {
				return err
			}
			if err := ngStorable(value); err != nil {
				return err
			}
			// MATCH binds every variable of a row to a node or a relationship.
			ref := row.vars[s.variable]
			var target *ngProps
			if ref.node != nil {
				target = &ref.node.Props
			} else {
				target = &ref.edge.Props
			}
			if *target == nil {
				*target = ngProps{}
			}
			props := *target
			if value == nil {
				delete(props, s.key)
			} else {
				props[s.key] = value
			}
			e.changed = true
		}
	}
	return nil
}

func (e *ngEval) remove(rows []ngRow) error {
	nodes := map[*ngNode]bool{}
	edges := map[*ngEdge]bool{}
	for _, row := range rows {
		for _, name := range e.query.deleteVars {
			ref := row.vars[name]
			if ref.node != nil {
				nodes[ref.node] = true
			}
			if ref.edge != nil {
				edges[ref.edge] = true
			}
		}
	}
	for n := range nodes {
		for _, edge := range append(append([]*ngEdge{}, e.out[n.ID]...), e.in[n.ID]...) {
			if edges[edge] {
				continue
			}
			if !e.query.detach {
				return &cypherError{reason: "CONSTRAINT_VIOLATION", message: "A node that still has relationships cannot be deleted; use DETACH DELETE or delete the relationships too."}
			}
			edges[edge] = true
		}
	}
	if len(nodes) == 0 && len(edges) == 0 {
		return nil
	}
	keptEdges := e.data.Edges[:0]
	for _, edge := range e.data.Edges {
		if !edges[edge] {
			keptEdges = append(keptEdges, edge)
		}
	}
	e.data.Edges = keptEdges
	keptNodes := e.data.Nodes[:0]
	for _, n := range e.data.Nodes {
		if !nodes[n] {
			keptNodes = append(keptNodes, n)
		}
	}
	e.data.Nodes = keptNodes
	e.changed = true
	e.index()
	return nil
}

// prune removes vertices that have no label, no property and no edge: in
// Neptune Analytics such a vertex does not exist.
func (e *ngEval) prune() {
	e.index()
	kept := e.data.Nodes[:0]
	for _, n := range e.data.Nodes {
		if len(n.Labels) > 0 || len(n.Props) > 0 || len(e.out[n.ID]) > 0 || len(e.in[n.ID]) > 0 {
			kept = append(kept, n)
		}
	}
	e.data.Nodes = kept
	e.index()
}

// results renders RETURN as {"results":[...]} in item order.
func (e *ngEval) results(rows []ngRow) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"results":[`)
	q := e.query
	if !q.hasReturn {
		b.WriteString("]}")
		return b.Bytes(), nil
	}
	items := q.returns
	if q.returnAll {
		names := map[string]bool{}
		for _, row := range rows {
			for name := range row.vars {
				if !strings.HasPrefix(name, "#") {
					names[name] = true
				}
			}
		}
		for _, path := range append(append([]cypherPath{}, q.match...), q.create...) {
			for _, n := range path.nodes {
				if n.variable != "" {
					names[n.variable] = true
				}
			}
			for _, r := range path.rels {
				if r.variable != "" {
					names[r.variable] = true
				}
			}
		}
		if len(names) == 0 {
			return nil, cypherMalformed("RETURN * needs at least one named variable.")
		}
		items = nil
		for _, name := range neptuneSortedKeys(names) {
			items = append(items, cypherItem{expr: &cypherExpr{op: "var", variable: name}, name: name})
		}
	}
	type outRow []any
	var table []outRow
	if len(items) > 0 && items[0].expr.op == "count" {
		row := make(outRow, len(items))
		for i, item := range items {
			var n int64
			for _, r := range rows {
				if item.expr.star {
					n++
					continue
				}
				value, err := e.operand(item.expr.args[0], r)
				if err != nil {
					return nil, err
				}
				if value != nil {
					n++
				}
			}
			row[i] = n
		}
		table = []outRow{row}
	} else {
		for _, r := range rows {
			row := make(outRow, len(items))
			for i, item := range items {
				value, err := e.operand(item.expr, r)
				if err != nil {
					return nil, err
				}
				row[i] = e.live(value)
			}
			table = append(table, row)
		}
	}
	if len(q.order) > 0 {
		sort.SliceStable(table, func(i, j int) bool {
			for _, s := range q.order {
				c := ngSortOrder(table[i][s.item], table[j][s.item])
				if s.desc {
					c = -c
				}
				if c != 0 {
					return c < 0
				}
			}
			return false
		})
	}
	if q.skip > 0 {
		if q.skip >= int64(len(table)) {
			table = nil
		} else {
			table = table[q.skip:]
		}
	}
	if q.limit >= 0 && q.limit < int64(len(table)) {
		table = table[:q.limit]
	}
	for i, row := range table {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('{')
		for j, item := range items {
			if j > 0 {
				b.WriteByte(',')
			}
			name, _ := json.Marshal(item.name)
			b.Write(name)
			b.WriteByte(':')
			ngWriteResult(&b, row[j])
		}
		b.WriteByte('}')
		if b.Len() > ngMaxResultBytes {
			return nil, ngUnprocessable("INTERNAL_LIMIT_EXCEEDED", "The result exceeds the simulator's %d-byte limit.", ngMaxResultBytes)
		}
	}
	b.WriteString("]}")
	return b.Bytes(), nil
}

// live drops a node or relationship that the query removed.
func (e *ngEval) live(value any) any {
	switch v := value.(type) {
	case *ngNode:
		if e.byID[v.ID] != v {
			return nil
		}
	case *ngEdge:
		found := false
		for _, edge := range e.out[v.Start] {
			if edge == v {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	return value
}

func ngSortRank(v any) int {
	switch v.(type) {
	case *ngNode:
		return 0
	case *ngEdge:
		return 1
	case string:
		return 2
	case bool:
		return 3
	case int64, float64:
		return 4
	}
	return 5 // null
}

// ngSortOrder follows openCypher's ORDER BY: values of one type in their
// order, types in a fixed order, null last when ascending.
func ngSortOrder(a, b any) int {
	ra, rb := ngSortRank(a), ngSortRank(b)
	if ra != rb {
		return cmpOrdered(int64(ra), int64(rb))
	}
	if c, ok := ngCompare(a, b); ok {
		return c
	}
	switch x := a.(type) {
	case bool:
		y := b.(bool)
		if x == y {
			return 0
		}
		if !x {
			return -1
		}
		return 1
	case *ngNode:
		return strings.Compare(x.ID, b.(*ngNode).ID)
	case *ngEdge:
		return strings.Compare(x.ID, b.(*ngEdge).ID)
	}
	return 0
}

func ngWriteResult(b *bytes.Buffer, value any) {
	switch v := value.(type) {
	case *ngNode:
		b.WriteString(`{"~id":`)
		ngWriteScalar(b, v.ID)
		b.WriteString(`,"~entityType":"node","~labels":`)
		labels := v.Labels
		if labels == nil {
			labels = []string{}
		}
		raw, _ := json.Marshal(labels)
		b.Write(raw)
		b.WriteString(`,"~properties":`)
		raw, _ = v.Props.MarshalJSON()
		b.Write(raw)
		b.WriteByte('}')
	case *ngEdge:
		b.WriteString(`{"~id":`)
		ngWriteScalar(b, v.ID)
		b.WriteString(`,"~entityType":"relationship","~start":`)
		ngWriteScalar(b, v.Start)
		b.WriteString(`,"~end":`)
		ngWriteScalar(b, v.End)
		b.WriteString(`,"~type":`)
		ngWriteScalar(b, v.Type)
		b.WriteString(`,"~properties":`)
		raw, _ := v.Props.MarshalJSON()
		b.Write(raw)
		b.WriteByte('}')
	default:
		ngWriteScalar(b, v)
	}
}

// ngSummary computes GetGraphSummary from the stored data.
func ngSummary(data *ngGraphData, detailed bool) map[string]any {
	nodeLabels, edgeLabels := map[string]bool{}, map[string]bool{}
	nodeProps, edgeProps := map[string]int64{}, map[string]int64{}
	var nodeValues, edgeValues int64
	outgoing := map[string]map[string]bool{}
	for _, e := range data.Edges {
		edgeLabels[e.Type] = true
		for key := range e.Props {
			edgeProps[key]++
			edgeValues++
		}
		if outgoing[e.Start] == nil {
			outgoing[e.Start] = map[string]bool{}
		}
		outgoing[e.Start][e.Type] = true
	}
	type structure struct {
		props, labels []string
		count         int64
	}
	nodeStructures := map[string]*structure{}
	var nodeOrder []string
	for _, n := range data.Nodes {
		for _, label := range n.Labels {
			nodeLabels[label] = true
		}
		for key := range n.Props {
			nodeProps[key]++
			nodeValues++
		}
		props := neptuneSortedKeys(n.Props)
		labels := neptuneSortedKeys(outgoing[n.ID])
		key := strings.Join(props, "\x00") + "\x01" + strings.Join(labels, "\x00")
		if nodeStructures[key] == nil {
			nodeStructures[key] = &structure{props: props, labels: labels}
			nodeOrder = append(nodeOrder, key)
		}
		nodeStructures[key].count++
	}
	counts := func(m map[string]int64) []any {
		keys := neptuneSortedKeys(m)
		sort.SliceStable(keys, func(i, j int) bool { return m[keys[i]] > m[keys[j]] })
		out := make([]any, 0, len(keys))
		for _, key := range keys {
			out = append(out, map[string]any{key: m[key]})
		}
		return out
	}
	summary := map[string]any{
		"numNodes": int64(len(data.Nodes)), "numEdges": int64(len(data.Edges)),
		"numNodeLabels": int64(len(nodeLabels)), "numEdgeLabels": int64(len(edgeLabels)),
		"nodeLabels": ngStrings(neptuneSortedKeys(nodeLabels)), "edgeLabels": ngStrings(neptuneSortedKeys(edgeLabels)),
		"numNodeProperties": int64(len(nodeProps)), "numEdgeProperties": int64(len(edgeProps)),
		"nodeProperties": counts(nodeProps), "edgeProperties": counts(edgeProps),
		"totalNodePropertyValues": nodeValues, "totalEdgePropertyValues": edgeValues,
	}
	if detailed {
		sort.SliceStable(nodeOrder, func(i, j int) bool { return nodeStructures[nodeOrder[i]].count > nodeStructures[nodeOrder[j]].count })
		structures := make([]any, 0, len(nodeOrder))
		for _, key := range nodeOrder {
			s := nodeStructures[key]
			structures = append(structures, map[string]any{"count": s.count, "nodeProperties": ngStrings(s.props), "distinctOutgoingEdgeLabels": ngStrings(s.labels)})
		}
		edgeStructures := map[string]*structure{}
		var edgeOrder []string
		for _, e := range data.Edges {
			props := neptuneSortedKeys(e.Props)
			key := strings.Join(props, "\x00")
			if edgeStructures[key] == nil {
				edgeStructures[key] = &structure{props: props}
				edgeOrder = append(edgeOrder, key)
			}
			edgeStructures[key].count++
		}
		sort.SliceStable(edgeOrder, func(i, j int) bool { return edgeStructures[edgeOrder[i]].count > edgeStructures[edgeOrder[j]].count })
		edges := make([]any, 0, len(edgeOrder))
		for _, key := range edgeOrder {
			edges = append(edges, map[string]any{"count": edgeStructures[key].count, "edgeProperties": ngStrings(edgeStructures[key].props)})
		}
		summary["nodeStructures"], summary["edgeStructures"] = structures, edges
	}
	return summary
}

func ngStrings(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
