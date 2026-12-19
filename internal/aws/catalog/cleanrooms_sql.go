package catalog

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The bounded SQL the simulator runs for an aggregation analysis rule over
// one configured table association:
//
//	SELECT item [, item]... FROM table [WHERE pred [AND pred]...] [GROUP BY col [, col]...] [;]
//	item := col [AS alias] | COUNT|SUM|AVG ( [DISTINCT] col ) [AS alias]
//	pred := col (= | <> | !=) 'text' | number
//
// Anything else fails the query with MALFORMED_QUERY.

// crRunError fails a protected query with a documented ProtectedQueryError code.
type crRunError struct{ Code, Message string }

func (e *crRunError) Error() string { return e.Message }

func crFail(code, format string, args ...any) *crRunError {
	return &crRunError{Code: code, Message: fmt.Sprintf(format, args...)}
}

func crMalformed(format string, args ...any) *crRunError {
	return crFail("MALFORMED_QUERY", format, args...)
}

type crToken struct {
	kind  byte // 'i' identifier, 'q' quoted identifier, 's' string, 'n' number, 'p' punctuation
	text  string
	upper string
}

func crTokenize(text string) ([]crToken, error) {
	var out []crToken
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_':
			j := i
			for j < len(text) && (text[j] >= 'a' && text[j] <= 'z' || text[j] >= 'A' && text[j] <= 'Z' || text[j] >= '0' && text[j] <= '9' || text[j] == '_') {
				j++
			}
			word := text[i:j]
			out = append(out, crToken{kind: 'i', text: strings.ToLower(word), upper: strings.ToUpper(word)})
			i = j
		case c == '"':
			j := strings.IndexByte(text[i+1:], '"')
			if j <= 0 {
				return nil, crMalformed("Unterminated or empty quoted identifier.")
			}
			out = append(out, crToken{kind: 'q', text: text[i+1 : i+1+j]})
			i += j + 2
		case c == '\'':
			var b strings.Builder
			j := i + 1
			for {
				if j >= len(text) {
					return nil, crMalformed("Unterminated string literal.")
				}
				if text[j] == '\'' {
					if j+1 < len(text) && text[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(text[j])
				j++
			}
			out = append(out, crToken{kind: 's', text: b.String()})
			i = j + 1
		case c >= '0' && c <= '9' || c == '-' && i+1 < len(text) && text[i+1] >= '0' && text[i+1] <= '9':
			j := i + 1
			for j < len(text) && (text[j] >= '0' && text[j] <= '9' || text[j] == '.') {
				j++
			}
			out = append(out, crToken{kind: 'n', text: text[i:j]})
			i = j
		case c == '<' && i+1 < len(text) && text[i+1] == '>', c == '!' && i+1 < len(text) && text[i+1] == '=':
			out = append(out, crToken{kind: 'p', text: "<>"})
			i += 2
		case strings.IndexByte("(),*=;", c) >= 0:
			out = append(out, crToken{kind: 'p', text: string(c)})
			i++
		default:
			return nil, crMalformed("The character %q is not supported by the simulator's SQL.", c)
		}
	}
	return out, nil
}

type crItem struct {
	Column, Function, Alias string
	Distinct                bool
}

// rule is the AggregateFunctionName the item needs in aggregateColumns.
func (it crItem) rule() string {
	if it.Distinct {
		return it.Function + "_DISTINCT"
	}
	return it.Function
}

func (it crItem) header() string {
	switch {
	case it.Alias != "":
		return it.Alias
	case it.Function == "":
		return it.Column
	case it.Distinct:
		return strings.ToLower(it.Function) + "(DISTINCT " + it.Column + ")"
	}
	return strings.ToLower(it.Function) + "(" + it.Column + ")"
}

type crPred struct {
	Column, Op string
	Literal    crToken
}

type crQuery struct {
	Items   []crItem
	Table   string
	Where   []crPred
	GroupBy []string
}

type crParser struct {
	tokens []crToken
	at     int
}

func (p *crParser) peek() (crToken, bool) {
	if p.at < len(p.tokens) {
		return p.tokens[p.at], true
	}
	return crToken{}, false
}

func (p *crParser) keyword(word string) bool {
	if t, ok := p.peek(); ok && t.kind == 'i' && t.upper == word {
		p.at++
		return true
	}
	return false
}

func (p *crParser) punct(s string) bool {
	if t, ok := p.peek(); ok && t.kind == 'p' && t.text == s {
		p.at++
		return true
	}
	return false
}

var crReserved = []string{"SELECT", "FROM", "WHERE", "GROUP", "BY", "AND", "OR", "AS", "DISTINCT", "JOIN", "INNER", "ON", "ORDER", "LIMIT", "UNION", "WITH", "HAVING", "NOT", "NULL", "COUNT", "SUM", "AVG"}

func (p *crParser) name(what string) (string, error) {
	t, ok := p.peek()
	if !ok || t.kind != 'i' && t.kind != 'q' || t.kind == 'i' && slices.Contains(crReserved, t.upper) {
		if ok && t.kind == 'i' && slices.Contains([]string{"JOIN", "INNER", "ORDER", "LIMIT", "UNION", "WITH", "HAVING", "OR"}, t.upper) {
			return "", crMalformed("%s is not supported by the simulator's SQL.", t.upper)
		}
		return "", crMalformed("Expected %s.", what)
	}
	p.at++
	return t.text, nil
}

func crParse(text string) (crQuery, error) {
	var query crQuery
	tokens, err := crTokenize(text)
	if err != nil {
		return query, err
	}
	p := &crParser{tokens: tokens}
	if !p.keyword("SELECT") {
		return query, crMalformed("Only a SELECT statement is supported.")
	}
	for {
		var item crItem
		if t, ok := p.peek(); ok && t.kind == 'i' && (t.upper == "COUNT" || t.upper == "SUM" || t.upper == "AVG") && p.at+1 < len(p.tokens) && p.tokens[p.at+1].text == "(" && p.tokens[p.at+1].kind == 'p' {
			p.at += 2
			item.Function = t.upper
			item.Distinct = p.keyword("DISTINCT")
			if p.punct("*") {
				return query, crMalformed("COUNT(*) is not supported by the simulator's SQL; count a column.")
			}
			if item.Column, err = p.name("a column inside " + t.upper); err != nil {
				return query, err
			}
			if !p.punct(")") {
				return query, crMalformed("Expected ) after the aggregated column; expressions and scalar functions are not supported by the simulator's SQL.")
			}
			if item.Function == "AVG" && item.Distinct {
				return query, crMalformed("AVG(DISTINCT ...) is not an aggregation function an analysis rule can allow.")
			}
		} else if item.Column, err = p.name("a column or an aggregate function"); err != nil {
			return query, err
		}
		if p.keyword("AS") {
			if item.Alias, err = p.name("an alias after AS"); err != nil {
				return query, err
			}
		}
		query.Items = append(query.Items, item)
		if !p.punct(",") {
			break
		}
	}
	if !p.keyword("FROM") {
		return query, crMalformed("Expected FROM after the select list.")
	}
	if query.Table, err = p.name("the configured table association name after FROM"); err != nil {
		return query, err
	}
	if p.keyword("WHERE") {
		for {
			var pred crPred
			if pred.Column, err = p.name("a column in WHERE"); err != nil {
				return query, err
			}
			switch {
			case p.punct("="):
				pred.Op = "="
			case p.punct("<>"):
				pred.Op = "<>"
			default:
				return query, crMalformed("Only = and <> comparisons are supported by the simulator's SQL.")
			}
			t, ok := p.peek()
			if !ok || t.kind != 's' && t.kind != 'n' {
				return query, crMalformed("Compare a column with a string or number literal.")
			}
			p.at++
			pred.Literal = t
			query.Where = append(query.Where, pred)
			if !p.keyword("AND") {
				break
			}
		}
	}
	if p.keyword("GROUP") {
		if !p.keyword("BY") {
			return query, crMalformed("Expected BY after GROUP.")
		}
		for {
			column, err := p.name("a column in GROUP BY")
			if err != nil {
				return query, err
			}
			query.GroupBy = append(query.GroupBy, column)
			if !p.punct(",") {
				break
			}
		}
	}
	p.punct(";")
	if t, ok := p.peek(); ok {
		if t.kind == 'i' && slices.Contains(crReserved, t.upper) {
			return query, crMalformed("%s is not supported here by the simulator's SQL.", t.upper)
		}
		return query, crMalformed("Unexpected %q after the end of the query.", t.text)
	}
	return query, nil
}

// crCheckRule applies the aggregation analysis rule to a parsed query, as the
// user guide describes it: dimension columns may be selected, grouped and
// filtered; only the allowed aggregate function of each aggregate column may
// be applied; at least one aggregate is required; a rule that requires the
// query runner to join cannot be met by a single-table query.
func crCheckRule(query crQuery, rule crRule) error {
	agg := rule.aggregation()
	if agg["joinRequired"] == "QUERY_RUNNER" {
		return crMalformed("The analysis rule of %s requires a join with the query runner's table; joins are not supported by the simulator.", query.Table)
	}
	dimensions := crStrings(agg["dimensionColumns"])
	allowed := map[string]bool{}
	for _, raw := range agg["aggregateColumns"].([]any) {
		item := raw.(map[string]any)
		function, _ := item["function"].(string)
		for _, column := range crStrings(item["columnNames"]) {
			allowed[function+"\x00"+column] = true
		}
	}
	aggregates := 0
	for _, item := range query.Items {
		if item.Function == "" {
			if !slices.Contains(dimensions, item.Column) {
				return crMalformed("Column %s cannot be selected: the analysis rule allows only its dimension columns in the select list.", item.Column)
			}
			if !slices.Contains(query.GroupBy, item.Column) {
				return crMalformed("Column %s is selected without an aggregate and must appear in GROUP BY.", item.Column)
			}
			continue
		}
		aggregates++
		if !allowed[item.rule()+"\x00"+item.Column] {
			return crMalformed("The analysis rule does not allow %s on column %s.", item.rule(), item.Column)
		}
	}
	if aggregates == 0 {
		return crMalformed("An aggregation query needs at least one aggregate function in the select list.")
	}
	for _, column := range query.GroupBy {
		if !slices.Contains(dimensions, column) {
			return crMalformed("Column %s cannot be grouped by: it is not a dimension column of the analysis rule.", column)
		}
	}
	for _, pred := range query.Where {
		if !slices.Contains(dimensions, pred.Column) {
			return crMalformed("Column %s cannot be filtered on: it is not a dimension column of the analysis rule.", pred.Column)
		}
	}
	return nil
}

// ----- the Glue table and its data -----

const (
	crLazySimpleSerDe = "org.apache.hadoop.hive.serde2.lazy.LazySimpleSerDe"
	crTextInput       = "org.apache.hadoop.mapred.TextInputFormat"
	// Simulator limits of one protected query's input.
	crMaxObjects   = 100
	crMaxDataBytes = 1 << 20
	crMaxRows      = 10000
)

type crColumn struct{ Name, Type string }

type crSource struct {
	Bucket, Prefix string
	Columns        []crColumn
	Delimiter      byte
	SkipHeader     bool
}

func (s crSource) index(column string) int {
	return slices.IndexFunc(s.Columns, func(c crColumn) bool { return c.Name == column })
}

// crGlueSource reads the supported Glue table layout: an unpartitioned
// text table in s3://bucket/prefix with LazySimpleSerDe and columns of type
// string, int, bigint or double.
func crGlueSource(doc map[string]any) (crSource, error) {
	var s crSource
	if keys, _ := doc["PartitionKeys"].([]any); len(keys) > 0 {
		return s, crFail("INVALID_RESOURCE", "Partitioned Glue tables are not supported by the simulator.")
	}
	sd, _ := doc["StorageDescriptor"].(map[string]any)
	location, _ := sd["Location"].(string)
	rest, ok := strings.CutPrefix(location, "s3://")
	if !ok || rest == "" {
		return s, crFail("INVALID_RESOURCE", "The Glue table has no s3:// Location.")
	}
	s.Bucket, s.Prefix, _ = strings.Cut(rest, "/")
	if s.Prefix != "" && !strings.HasSuffix(s.Prefix, "/") {
		s.Prefix += "/"
	}
	if format, ok := sd["InputFormat"].(string); ok && format != crTextInput {
		return s, crFail("INVALID_RESOURCE", "Only text tables (InputFormat %s) are supported by the simulator.", crTextInput)
	}
	serde, _ := sd["SerdeInfo"].(map[string]any)
	if library, _ := serde["SerializationLibrary"].(string); library != crLazySimpleSerDe {
		return s, crFail("INVALID_RESOURCE", "Only the SerDe %s is supported by the simulator.", crLazySimpleSerDe)
	}
	s.Delimiter = 1 // Hive's default field delimiter is Ctrl-A.
	parameters, _ := serde["Parameters"].(map[string]any)
	for key, value := range parameters {
		text, _ := value.(string)
		switch key {
		case "field.delim", "serialization.format":
			if len(text) != 1 || text[0] == '\n' || text[0] == '\r' {
				return s, crFail("INVALID_RESOURCE", "%s must be one character other than a line break.", key)
			}
			s.Delimiter = text[0]
		default:
			return s, crFail("INVALID_RESOURCE", "SerDe parameter %s is not supported by the simulator.", key)
		}
	}
	if raw, ok := lookupPath(doc, "Parameters").(map[string]any); ok {
		switch raw["skip.header.line.count"] {
		case nil, "0":
		case "1":
			s.SkipHeader = true
		default:
			return s, crFail("INVALID_RESOURCE", "skip.header.line.count must be 0 or 1.")
		}
	}
	columns, _ := sd["Columns"].([]any)
	for _, raw := range columns {
		column, _ := raw.(map[string]any)
		name, _ := column["Name"].(string)
		kind, _ := column["Type"].(string)
		kind = strings.ToLower(kind)
		if !slices.Contains([]string{"string", "int", "bigint", "double"}, kind) {
			return s, crFail("INVALID_RESOURCE", "Column %s has type %s; only string, int, bigint and double are supported by the simulator.", name, kind)
		}
		s.Columns = append(s.Columns, crColumn{Name: strings.ToLower(name), Type: kind})
	}
	if len(s.Columns) == 0 {
		return s, crFail("INVALID_RESOURCE", "The Glue table has no columns.")
	}
	return s, nil
}

// crReadable reports whether an object under the table location is read:
// objects directly under the prefix whose name does not start with _ or . (the
// files Hive treats as hidden).
func crReadable(prefix, key string) bool {
	name, ok := strings.CutPrefix(key, prefix)
	return ok && name != "" && !strings.Contains(name, "/") && name[0] != '_' && name[0] != '.'
}

// crValue is one cell: null, or a string, a 64-bit integer or a double.
type crValue struct {
	Null bool
	S    string
	I    int64
	F    float64
}

func (v crValue) key(kind string) string {
	switch {
	case v.Null:
		return "\x00null"
	case kind == "string":
		return "s" + v.S
	case kind == "double":
		return "f" + strconv.FormatFloat(v.F, 'g', -1, 64)
	}
	return "i" + strconv.FormatInt(v.I, 10)
}

func crRender(v crValue, kind string) string {
	switch {
	case v.Null:
		return ""
	case kind == "string":
		return v.S
	case kind == "double":
		return strconv.FormatFloat(v.F, 'g', -1, 64)
	}
	return strconv.FormatInt(v.I, 10)
}

// crCell converts one field as LazySimpleSerDe does: \N is NULL, and a
// number that does not parse is NULL.
func crCell(field, kind string) crValue {
	if field == `\N` {
		return crValue{Null: true}
	}
	switch kind {
	case "string":
		return crValue{S: field}
	case "int", "bigint":
		bits := 32
		if kind == "bigint" {
			bits = 64
		}
		n, err := strconv.ParseInt(field, 10, bits)
		if err != nil {
			return crValue{Null: true}
		}
		return crValue{I: n}
	}
	f, err := strconv.ParseFloat(field, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return crValue{Null: true}
	}
	return crValue{F: f}
}

// crRows parses the objects of a table. Missing trailing fields are NULL and
// extra fields are ignored, as in Hive.
func crRows(src crSource, objects [][]byte) ([][]crValue, error) {
	var rows [][]crValue
	for _, data := range objects {
		if !utf8.Valid(data) {
			return nil, crFail("INVALID_RESOURCE", "A data object of the table is not valid UTF-8.")
		}
		if bytes.IndexByte(data, '\r') >= 0 {
			return nil, crFail("INVALID_RESOURCE", "A data object of the table contains a carriage return; only LF line endings are supported by the simulator.")
		}
		lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
		if len(data) == 0 {
			lines = nil
		}
		if src.SkipHeader && len(lines) > 0 {
			lines = lines[1:]
		}
		for _, line := range lines {
			if len(rows) >= crMaxRows {
				return nil, crFail("INSUFFICIENT_COMPUTE", "The table has more than %d rows, the simulator's limit for one protected query.", crMaxRows)
			}
			fields := strings.Split(line, string(src.Delimiter))
			row := make([]crValue, len(src.Columns))
			for i, column := range src.Columns {
				if i < len(fields) {
					row[i] = crCell(fields[i], column.Type)
				} else {
					row[i] = crValue{Null: true}
				}
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

type crGroup struct {
	key   []crValue
	rows  [][]crValue
	order string
}

// crEvaluate runs the checked query over the rows and returns the CSV result
// and the number of rows written. Groups that fail an output constraint of the
// rule are removed, even when the query does not use the constrained column.
func crEvaluate(query crQuery, rule crRule, src crSource, rows [][]crValue) ([]byte, int, error) {
	column := func(name string) (int, string, error) {
		i := src.index(name)
		if i < 0 {
			return 0, "", crFail("INVALID_RESOURCE", "Column %s is not a column of the Glue table.", name)
		}
		return i, src.Columns[i].Type, nil
	}
	type filter struct {
		at  int
		eq  bool
		val crValue
	}
	var filters []filter
	for _, pred := range query.Where {
		i, kind, err := column(pred.Column)
		if err != nil {
			return nil, 0, err
		}
		if (kind == "string") != (pred.Literal.kind == 's') {
			return nil, 0, crMalformed("Column %s of type %s cannot be compared with %q.", pred.Column, kind, pred.Literal.text)
		}
		val := crCell(pred.Literal.text, kind)
		if val.Null {
			return nil, 0, crMalformed("The literal %s is not a valid %s.", pred.Literal.text, kind)
		}
		filters = append(filters, filter{at: i, eq: pred.Op == "=", val: val})
	}
	var groupAt []int
	for _, name := range query.GroupBy {
		i, _, err := column(name)
		if err != nil {
			return nil, 0, err
		}
		groupAt = append(groupAt, i)
	}
	type constraint struct {
		at  int
		min int64
	}
	var constraints []constraint
	for _, raw := range rule.aggregation()["outputConstraints"].([]any) {
		item := raw.(map[string]any)
		name, _ := item["columnName"].(string)
		i, _, err := column(name)
		if err != nil {
			return nil, 0, err
		}
		minimum, _ := Number(item["minimum"])
		constraints = append(constraints, constraint{at: i, min: int64(minimum)})
	}
	for _, item := range query.Items {
		_, kind, err := column(item.Column)
		if err != nil {
			return nil, 0, err
		}
		if (item.Function == "SUM" || item.Function == "AVG") && kind == "string" {
			return nil, 0, crMalformed("%s needs a numeric column; %s is a string.", item.Function, item.Column)
		}
	}
	groups := map[string]*crGroup{}
	if len(groupAt) == 0 {
		groups[""] = &crGroup{}
	}
	for _, r := range rows {
		keep := true
		for _, f := range filters {
			v := r[f.at]
			kind := src.Columns[f.at].Type
			if v.Null || (v.key(kind) == f.val.key(kind)) != f.eq {
				keep = false
				break
			}
		}
		if !keep {
			continue
		}
		var key []crValue
		var order strings.Builder
		for _, i := range groupAt {
			key = append(key, r[i])
			order.WriteString(r[i].key(src.Columns[i].Type))
			order.WriteByte(0xff)
		}
		g := groups[order.String()]
		if g == nil {
			g = &crGroup{key: key, order: order.String()}
			groups[g.order] = g
		}
		g.rows = append(g.rows, r)
	}
	ordered := make([]*crGroup, 0, len(groups))
	for _, g := range groups {
		ordered = append(ordered, g)
	}
	sort.Slice(ordered, func(a, b int) bool { return ordered[a].order < ordered[b].order })
	var out bytes.Buffer
	w := csv.NewWriter(&out)
	header := make([]string, len(query.Items))
	for i, item := range query.Items {
		header[i] = item.header()
	}
	if err := w.Write(header); err != nil {
		return nil, 0, err
	}
	written := 0
	for _, g := range ordered {
		suppressed := false
		for _, c := range constraints {
			if crDistinct(g.rows, c.at, src.Columns[c.at].Type) < c.min {
				suppressed = true
				break
			}
		}
		if suppressed {
			continue
		}
		record := make([]string, len(query.Items))
		for n, item := range query.Items {
			i := src.index(item.Column)
			kind := src.Columns[i].Type
			if item.Function == "" {
				record[n] = crRender(g.key[slices.Index(query.GroupBy, item.Column)], kind)
				continue
			}
			cell, err := crAggregate(item, g.rows, i, kind)
			if err != nil {
				return nil, 0, err
			}
			record[n] = cell
		}
		if err := w.Write(record); err != nil {
			return nil, 0, err
		}
		written++
	}
	w.Flush()
	return out.Bytes(), written, w.Error()
}

func crDistinct(rows [][]crValue, at int, kind string) int64 {
	seen := map[string]bool{}
	for _, r := range rows {
		if !r[at].Null {
			seen[r[at].key(kind)] = true
		}
	}
	return int64(len(seen))
}

// crAggregate computes one aggregate over the non-NULL values of a group.
// SUM of int or bigint is a 64-bit integer and fails on overflow; SUM of
// double and every AVG are doubles; an aggregate over no value is NULL except
// COUNT, which is 0.
func crAggregate(item crItem, rows [][]crValue, at int, kind string) (string, error) {
	seen := map[string]bool{}
	var values []crValue
	for _, r := range rows {
		v := r[at]
		if v.Null {
			continue
		}
		if item.Distinct {
			if seen[v.key(kind)] {
				continue
			}
			seen[v.key(kind)] = true
		}
		values = append(values, v)
	}
	switch item.Function {
	case "COUNT":
		return strconv.Itoa(len(values)), nil
	case "SUM":
		if len(values) == 0 {
			return "", nil
		}
		if kind == "double" {
			total := 0.0
			for _, v := range values {
				total += v.F
			}
			return strconv.FormatFloat(total, 'g', -1, 64), nil
		}
		var total int64
		for _, v := range values {
			if v.I > 0 && total > math.MaxInt64-v.I || v.I < 0 && total < math.MinInt64-v.I {
				return "", crFail("INVALID_RESOURCE", "SUM(%s) overflows a 64-bit integer.", item.Column)
			}
			total += v.I
		}
		return strconv.FormatInt(total, 10), nil
	}
	if len(values) == 0 {
		return "", nil
	}
	total := 0.0
	for _, v := range values {
		if kind == "double" {
			total += v.F
		} else {
			total += float64(v.I)
		}
	}
	return strconv.FormatFloat(total/float64(len(values)), 'g', -1, 64), nil
}
