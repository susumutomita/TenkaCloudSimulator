package catalog

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The statements of the Cassandra Query Language that the simulator reads.
// Everything else is refused here, by name where the parser knows it.

const (
	cqlMaxTerms = 65_536 // words, constants and signs of the statements of one message
	cqlMaxNests = 32     // collections inside a constant
)

// cqlError is an ERROR message of the native protocol.
type cqlError struct {
	code   int
	text   string
	after  []byte // what the message has beside the text
	schema bool   // the simulator stores this schema, but statements cannot use it
}

func (e *cqlError) Error() string { return e.text }

func cqlInvalid(format string, args ...any) *cqlError {
	return &cqlError{code: 0x2200, text: fmt.Sprintf(format, args...)}
}

func cqlUnreadable(format string, args ...any) *cqlError {
	err := cqlInvalid(format, args...)
	err.schema = true
	return err
}

func cqlSyntax(format string, args ...any) *cqlError {
	return &cqlError{code: 0x2000, text: fmt.Sprintf(format, args...)}
}

// cqlToken kinds: w word, " quoted name, s string, i integer, f other number,
// u UUID, x blob, 0 the end, and for a sign the sign itself.
type cqlToken struct {
	kind byte
	text string
}

// cqlTerm is a constant, a bind marker (?), a function call (c), or a
// collection: [ list, ( tuple, { set and : the pairs of a map or a
// user-defined type, whose names of fields can be quoted (").
type cqlTerm struct {
	kind   byte
	text   string
	items  []*cqlTerm
	marker int
}

// field is the name of a field in the literal of a user-defined type; only a
// quoted one keeps its capital letters.
func (t *cqlTerm) field() (name string, ok bool) {
	if t.kind == '"' {
		return t.text, true
	}
	return strings.ToLower(t.text), t.kind == 'w'
}

func (t *cqlTerm) class() string {
	if name := map[byte]string{'s': "string", 'i': "integer", 'f': "number", 'u': "UUID", 'x': "blob"}[t.kind]; name != "" {
		return name
	}
	return "other"
}

var errCQLNests = cqlInvalid("The simulator reads at most %d collections inside each other.", cqlMaxNests)

type cqlRelation struct {
	column string
	op     string
	term   *cqlTerm
}

type cqlSelected struct {
	column, alias string
	ttl           bool
}

type cqlDefined struct{ name, text string }

type cqlStatement struct {
	verb            string // USE, SELECT, INSERT, UPDATE, DELETE, BATCH, or for example CREATE TABLE
	keyspace, table string

	selected   []cqlSelected // none for *
	count      bool
	where      []cqlRelation
	order      []cqlRelation // op is ASC, DESC or empty
	limit      *cqlTerm
	sets       []cqlRelation // the columns to write; without a term the column is deleted
	ttl        *cqlTerm
	exists     bool // IF EXISTS
	absent     bool // IF NOT EXISTS
	conditions []cqlRelation

	parts    []*cqlStatement // of a batch
	unlogged bool
	markers  int

	defined    []cqlDefined // the columns or fields of a schema statement
	partition  []string
	clustering []cqlRelation // op is ASC or DESC
	static     []string
	lifetime   *cqlTerm // default_time_to_live
	comment    *cqlTerm
}

var (
	cqlUUID   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	cqlNumber = regexp.MustCompile(`^-?[0-9]+(\.[0-9]*)?([eE][+-]?[0-9]+)?`)
	cqlBlob   = regexp.MustCompile(`^0[xX][0-9a-fA-F]*`)
	cqlWord   = regexp.MustCompile(`^-?[A-Za-z][A-Za-z0-9_]*`)
	cqlName   = regexp.MustCompile(`^[A-Za-z0-9_]{1,48}$`)
)

type cqlParser struct {
	text  string
	at    cqlToken
	terms int // that the text may still have
	nests int
	err   error
	stmt  *cqlStatement // the whole statement, which counts the markers
}

// fail keeps the first error and ends the text, so that parsing stops.
func (p *cqlParser) fail(err error) {
	if p.err == nil {
		p.err = err
	}
	p.text, p.at = "", cqlToken{}
}

func (p *cqlParser) unexpected() {
	if p.at.kind == 0 {
		p.fail(cqlSyntax("The statement ends too early."))
		return
	}
	p.fail(cqlSyntax("Unexpected %.100q; the simulator does not know this form of the statement.", p.at.text))
}

// next moves to the next token.
func (p *cqlParser) next() {
	for {
		p.text = strings.TrimLeft(p.text, " \t\r\n")
		end := ""
		switch {
		case strings.HasPrefix(p.text, "--") || strings.HasPrefix(p.text, "//"):
			end = "\n"
		case strings.HasPrefix(p.text, "/*"):
			end = "*/"
		}
		if end == "" {
			break
		}
		_, p.text, _ = strings.Cut(p.text[2:], end)
	}
	if p.text == "" {
		p.at = cqlToken{}
		return
	}
	if p.terms--; p.terms < 0 {
		p.fail(cqlInvalid("The simulator reads at most %d words, constants and signs in a statement or batch.", cqlMaxTerms))
		return
	}
	take := func(kind byte, size int) {
		p.at, p.text = cqlToken{kind, p.text[:size]}, p.text[size:]
	}
	c := p.text[0]
	switch {
	case c == '\'' || c == '"':
		p.quoted(c)
	case strings.HasPrefix(p.text, "$$"):
		text, rest, found := strings.Cut(p.text[2:], "$$")
		if !found {
			p.fail(cqlSyntax("A string has no end."))
			return
		}
		p.at, p.text = cqlToken{'s', text}, rest
	case cqlUUID.MatchString(p.text):
		take('u', 36)
	case cqlBlob.MatchString(p.text):
		take('x', len(cqlBlob.FindString(p.text)))
		p.at.text = p.at.text[2:]
	case cqlNumber.MatchString(p.text):
		take('i', len(cqlNumber.FindString(p.text)))
		if strings.ContainsAny(p.at.text, ".eE") {
			p.at.kind = 'f'
		}
	case cqlWord.MatchString(p.text):
		take('w', len(cqlWord.FindString(p.text)))
	default:
		_, size := utf8.DecodeRuneInString(p.text)
		if len(p.text) > 1 && slices.Contains([]string{"<=", ">=", "!="}, p.text[:2]) {
			size = 2
		}
		take(c, size)
	}
}

// quoted reads a string or a quoted name, in which the quote is doubled.
func (p *cqlParser) quoted(quote byte) {
	kind := quote
	if quote == '\'' {
		kind = 's'
	}
	for i := 1; i < len(p.text); i++ {
		if p.text[i] != quote {
			continue
		}
		if i+1 < len(p.text) && p.text[i+1] == quote {
			i++
			continue
		}
		q := string(quote)
		p.at, p.text = cqlToken{kind, strings.ReplaceAll(p.text[1:i], q+q, q)}, p.text[i+1:]
		return
	}
	p.fail(cqlSyntax("A string or a quoted name has no end."))
}

// is tells whether the next word is one of the given ones.
func (p *cqlParser) is(words ...string) bool {
	return p.at.kind == 'w' && slices.ContainsFunc(words, func(w string) bool { return strings.EqualFold(w, p.at.text) })
}

// accept skips the given words or signs when all of them come next.
func (p *cqlParser) accept(words ...string) bool {
	before := *p
	for _, word := range words {
		if !p.is(word) && (p.at.kind == 'w' || p.at.kind == 's' || p.at.kind == '"' || p.at.kind == 0 || p.at.text != word) {
			err := p.err // of a token behind the first word
			*p = before
			p.err = err
			return false
		}
		p.next()
	}
	return true
}

func (p *cqlParser) need(words ...string) {
	if p.err == nil && !p.accept(words...) {
		p.unexpected()
	}
}

// name reads an identifier; only a quoted one keeps its capital letters.
func (p *cqlParser) name() string {
	text := p.at.text
	switch p.at.kind {
	case 'w':
		text = strings.ToLower(text)
	case '"':
	default:
		p.unexpected()
	}
	p.next()
	return text
}

// target reads [keyspace.]name into the statement.
func (p *cqlParser) target(s *cqlStatement) {
	s.table = p.name()
	if p.accept(".") {
		s.keyspace, s.table = s.table, p.name()
	}
}

// each reads what item reads, separated by commas.
func (p *cqlParser) each(item func()) {
	item()
	for p.err == nil && p.accept(",") {
		item()
	}
}

func (p *cqlParser) term() *cqlTerm {
	t := &cqlTerm{kind: p.at.kind, text: p.at.text}
	if p.nests++; p.nests > cqlMaxNests {
		p.fail(errCQLNests)
	}
	defer func() { p.nests-- }()
	item := func() { t.items = append(t.items, p.term()) }
	key := func() { // of a map, or the name of a field
		if p.at.kind != '"' {
			item()
			return
		}
		t.items = append(t.items, &cqlTerm{kind: '"', text: p.at.text})
		p.next()
	}
	switch t.kind {
	case 's', 'i', 'f', 'u', 'x':
		p.next()
	case 'w':
		p.next()
		if p.accept("(") {
			t.kind = 'c'
			if !p.accept(")") {
				p.each(item)
				p.need(")")
			}
		}
	case '?', ':':
		p.next()
		t.text = ""
		if t.kind == ':' {
			t.kind, t.text = '?', p.name()
		}
		t.marker = p.stmt.markers
		p.stmt.markers++
	case '[', '(', '{':
		p.next()
		end := map[byte]string{'[': "]", '(': ")", '{': "}"}[t.kind]
		if p.accept(end) {
			break
		}
		if t.kind != '{' {
			p.each(item)
		} else if key(); p.accept(":") {
			t.kind = ':'
			item()
			for p.err == nil && p.accept(",") {
				key()
				p.need(":")
				item()
			}
		} else if p.accept(",") {
			p.each(item)
		}
		p.need(end)
	default:
		p.unexpected()
	}
	return t
}

// relations reads column <op> term, joined by AND.
func (p *cqlParser) relations() (out []cqlRelation) {
	for more := true; more && p.err == nil; more = p.accept("AND") {
		if p.at.kind == '(' || p.is("token") {
			p.fail(cqlInvalid("The simulator does not compare several columns or tokens."))
			return
		}
		r := cqlRelation{column: p.name(), op: strings.ToUpper(p.at.text)}
		switch {
		case p.at.kind != 's' && slices.Contains([]string{"=", "<", ">", "<=", ">=", "!="}, r.op):
			p.next()
			r.term = p.term()
		case p.is("IN", "CONTAINS", "LIKE", "IS") || p.at.kind == '[' || p.at.kind == '.':
			p.fail(cqlInvalid("The simulator compares a column with = != < <= > and >= only, not with %s.", r.op))
		default:
			p.unexpected()
		}
		out = append(out, r)
	}
	return out
}

func (p *cqlParser) using(s *cqlStatement) {
	for more := p.accept("USING"); more && p.err == nil; more = p.accept("AND") {
		if p.is("TIMESTAMP") {
			p.fail(cqlInvalid("The simulator does not write with a client-side timestamp."))
			return
		}
		p.need("TTL")
		s.ttl = p.term()
	}
}

func (p *cqlParser) ifExists(s *cqlStatement) { s.exists = p.accept("IF", "EXISTS") }
func (p *cqlParser) ifAbsent(s *cqlStatement) { s.absent = p.accept("IF", "NOT", "EXISTS") }

// cqlParse reads one statement of at most the given number of terms, and tells
// how many are left.
func cqlParse(text string, terms int) (*cqlStatement, int, error) {
	if !utf8.ValidString(text) {
		return nil, terms, cqlSyntax("The statement is not valid UTF-8.")
	}
	p := &cqlParser{text: text, terms: terms, stmt: &cqlStatement{}}
	p.next()
	switch {
	case p.accept("BEGIN"):
		p.batch()
	case p.is("CREATE", "ALTER", "DROP"):
		p.schema(p.stmt)
	default:
		p.simple(p.stmt)
	}
	p.accept(";")
	if p.err == nil && p.at.kind != 0 {
		p.unexpected()
	}
	return p.stmt, p.terms, p.err
}

func (p *cqlParser) batch() {
	s := p.stmt
	s.verb, s.unlogged = "BATCH", p.accept("UNLOGGED")
	if p.is("COUNTER") {
		p.fail(cqlInvalid("The simulator does not write counters."))
	}
	p.need("BATCH")
	if p.is("USING") {
		p.fail(cqlInvalid("The simulator does not write with a client-side timestamp."))
	}
	for p.err == nil && !p.accept("APPLY", "BATCH") {
		if !p.is("INSERT", "UPDATE", "DELETE") {
			p.unexpected()
		}
		part := &cqlStatement{}
		p.simple(part)
		s.parts = append(s.parts, part)
		p.accept(";")
	}
}

func (p *cqlParser) simple(s *cqlStatement) {
	s.verb = strings.ToUpper(p.at.text)
	switch {
	case p.accept("USE"):
		s.keyspace = p.name()
	case p.accept("SELECT"):
		p.query(s)
	case p.accept("INSERT"):
		p.need("INTO")
		p.target(s)
		if p.is("JSON") {
			p.fail(cqlInvalid("The simulator does not read rows as JSON."))
		}
		p.need("(")
		p.each(func() { s.sets = append(s.sets, cqlRelation{column: p.name(), op: "="}) })
		p.need(")", "VALUES", "(")
		i := 0
		p.each(func() {
			value := p.term()
			if i < len(s.sets) {
				s.sets[i].term = value
			}
			i++
		})
		if p.err == nil && i != len(s.sets) {
			p.fail(cqlInvalid("The statement names %d columns and %d values.", len(s.sets), i))
		}
		p.need(")")
		p.ifAbsent(s)
		p.using(s)
	case p.accept("UPDATE"):
		p.target(s)
		p.using(s)
		p.need("SET")
		p.each(func() {
			column := p.name()
			if p.at.kind == '[' || p.at.kind == '.' || p.at.kind == '+' || p.at.kind == '-' {
				p.fail(cqlInvalid("The simulator writes a collection or a user-defined type as a whole only."))
			}
			p.need("=")
			value := p.term()
			if p.at.kind == '+' || p.at.kind == '-' || p.at.kind == 'i' {
				p.fail(cqlInvalid("The simulator neither writes counters nor changes elements of a collection; write the whole value."))
			}
			s.sets = append(s.sets, cqlRelation{column: column, op: "=", term: value})
		})
		p.changed(s)
	case p.accept("DELETE"):
		if !p.is("FROM") {
			p.each(func() {
				s.sets = append(s.sets, cqlRelation{column: p.name()})
				if p.at.kind == '[' || p.at.kind == '.' {
					p.fail(cqlInvalid("The simulator writes a collection or a user-defined type as a whole only."))
				}
			})
		}
		p.need("FROM")
		p.target(s)
		p.using(s)
		if s.ttl != nil {
			p.fail(cqlInvalid("DELETE has no TTL."))
		}
		p.changed(s)
	case p.is("TRUNCATE", "GRANT", "REVOKE", "LIST"):
		p.fail(cqlInvalid("Amazon Keyspaces does not support %s.", s.verb))
	default:
		p.unexpected()
	}
}

// changed reads the end that UPDATE and DELETE share.
func (p *cqlParser) changed(s *cqlStatement) {
	p.need("WHERE")
	s.where = p.relations()
	if p.ifExists(s); !s.exists && p.accept("IF") {
		s.conditions = p.relations()
	}
}

func (p *cqlParser) query(s *cqlStatement) {
	if p.is("JSON", "DISTINCT") {
		p.fail(cqlInvalid("The simulator does not support SELECT %s.", strings.ToUpper(p.at.text)))
	}
	if !p.accept("*") {
		p.each(func() {
			named := p.at.text
			column := cqlSelected{column: p.name()}
			if p.accept("(") {
				switch {
				case strings.EqualFold(named, "count") && (p.accept("*") || p.accept("1")):
					s.count = true
				case strings.EqualFold(named, "ttl"):
					column = cqlSelected{column: p.name(), ttl: true}
				default:
					p.fail(cqlInvalid("The simulator has no function %.100q in SELECT; it has COUNT(*) and TTL(column).", named))
				}
				p.need(")")
			}
			if p.accept("AS") {
				column.alias = p.name()
			}
			s.selected = append(s.selected, column)
		})
		if p.err == nil && s.count && len(s.selected) > 1 {
			p.fail(cqlInvalid("The simulator does not select COUNT(*) together with columns."))
		}
	}
	p.need("FROM")
	p.target(s)
	if p.accept("WHERE") {
		s.where = p.relations()
	}
	if p.is("GROUP", "PER") {
		p.fail(cqlInvalid("The simulator does not support GROUP BY and PER PARTITION LIMIT."))
	}
	if p.accept("ORDER", "BY") {
		s.order = p.directions()
	}
	if p.accept("LIMIT") {
		s.limit = p.term()
	}
	if p.accept("ALLOW", "FILTERING") {
		p.fail(cqlInvalid("The simulator does not support ALLOW FILTERING: name the partition key, and clustering columns in their order."))
	}
}

func (p *cqlParser) directions() (out []cqlRelation) {
	p.each(func() {
		r := cqlRelation{column: p.name()}
		if p.is("ASC", "DESC") {
			r.op = strings.ToUpper(p.at.text)
			p.next()
		}
		out = append(out, r)
	})
	return out
}

// dataType reads the words of a data type as the API names it.
func (p *cqlParser) dataType() string {
	var text strings.Builder
	for depth := 0; p.err == nil; {
		switch {
		case p.at.kind == '<':
			depth++
		case p.at.kind == '>':
			depth--
		case p.at.kind == 'w' || p.at.kind == ',' && depth > 0:
		default:
			p.unexpected()
			return ""
		}
		text.WriteString(p.at.text)
		p.next()
		if depth == 0 && p.at.kind != '<' {
			break
		}
	}
	return strings.ToLower(strings.ReplaceAll(text.String(), ",", ", "))
}

// schema reads the statements that the control plane runs.
func (p *cqlParser) schema(s *cqlStatement) {
	verb := strings.ToUpper(p.at.text)
	p.next()
	kind := strings.ToUpper(p.at.text)
	s.verb = verb + " " + kind
	if !p.is("KEYSPACE", "TABLE", "TYPE") {
		p.fail(cqlInvalid("The simulator does not support %.100s.", s.verb))
		return
	}
	p.next()
	switch verb {
	case "CREATE":
		p.ifAbsent(s)
	case "DROP":
		p.ifExists(s)
	}
	if kind == "KEYSPACE" {
		s.keyspace = p.name()
	} else {
		p.target(s)
	}
	if kind == "TYPE" && s.table != strings.ToLower(s.table) {
		// The API stores the names of types in lower case, so this one would
		// become another name.
		p.fail(cqlInvalid("The simulator has no names of types in double quotes; %.100q has capital letters.", s.table))
	}
	switch s.verb {
	case "DROP KEYSPACE", "DROP TABLE", "DROP TYPE":
	case "CREATE KEYSPACE":
		p.need("WITH")
		p.replication()
	case "CREATE TYPE":
		p.need("(")
		p.each(func() { s.defined = append(s.defined, cqlDefined{p.name(), p.dataType()}) })
		p.need(")")
	case "CREATE TABLE":
		p.need("(")
		p.each(func() { p.definition(s) })
		p.need(")")
		if p.err == nil && len(s.partition) == 0 {
			p.fail(cqlInvalid("The table has no PRIMARY KEY."))
		}
		if p.accept("WITH") {
			p.options(s)
		}
	case "ALTER TABLE":
		if p.accept("WITH") {
			p.options(s)
			break
		}
		if p.is("DROP", "RENAME", "ALTER") {
			p.fail(cqlInvalid("Amazon Keyspaces adds columns to a table only."))
		}
		p.need("ADD")
		listed := p.accept("(")
		p.each(func() { s.defined = append(s.defined, cqlDefined{p.name(), p.dataType()}) })
		if listed {
			p.need(")")
		}
	default:
		p.fail(cqlInvalid("The simulator does not support %s; use the API of Amazon Keyspaces.", s.verb))
	}
}

func (p *cqlParser) replication() {
	replicated := false
	for more := true; more && p.err == nil; more = p.accept("AND") {
		if p.accept("DURABLE_WRITES") {
			if p.need("="); !p.accept("true") {
				p.fail(cqlInvalid("Amazon Keyspaces has durable writes only."))
			}
			continue
		}
		p.need("REPLICATION", "=")
		t := p.term()
		if p.err == nil && (t.kind != ':' || len(t.items) != 2 || t.items[0].text != "class" || t.items[1].text != "SingleRegionStrategy") {
			p.fail(cqlInvalid("The simulator has REPLICATION = {'class': 'SingleRegionStrategy'} only."))
		}
		replicated = true
	}
	if !replicated {
		p.fail(cqlInvalid("CREATE KEYSPACE needs REPLICATION."))
	}
}

func (p *cqlParser) definition(s *cqlStatement) {
	if p.accept("PRIMARY", "KEY") {
		if len(s.partition) > 0 {
			p.fail(cqlInvalid("A table has one primary key."))
		}
		p.need("(")
		if p.accept("(") {
			p.each(func() { s.partition = append(s.partition, p.name()) })
			p.need(")")
		} else {
			s.partition = []string{p.name()}
		}
		if p.accept(",") {
			p.each(func() { s.clustering = append(s.clustering, cqlRelation{column: p.name(), op: "ASC"}) })
		}
		p.need(")")
		return
	}
	column := cqlDefined{p.name(), p.dataType()}
	s.defined = append(s.defined, column)
	if p.accept("STATIC") {
		s.static = append(s.static, column.name)
	}
	if p.accept("PRIMARY", "KEY") {
		if len(s.partition) > 0 {
			p.fail(cqlInvalid("A table has one primary key."))
		}
		s.partition = []string{column.name}
	}
}

func (p *cqlParser) options(s *cqlStatement) {
	for more := true; more && p.err == nil; more = p.accept("AND") {
		switch {
		case s.verb == "CREATE TABLE" && p.accept("CLUSTERING", "ORDER", "BY", "("):
			for i, r := range p.directions() {
				if i >= len(s.clustering) || s.clustering[i].column != r.column {
					p.fail(cqlInvalid("CLUSTERING ORDER BY names the clustering columns in their order."))
					return
				}
				s.clustering[i].op = cmp.Or(r.op, "ASC")
			}
			p.need(")")
		case p.accept("DEFAULT_TIME_TO_LIVE", "="):
			s.lifetime = p.term()
		case s.verb == "CREATE TABLE" && p.accept("COMMENT", "="):
			s.comment = p.term()
		default:
			p.fail(cqlInvalid("The simulator does not read the option %.100q in CQL; use the API of Amazon Keyspaces.", p.at.text))
		}
	}
}

// integer reads the constant of a table option.
func (t *cqlTerm) integer() (int64, bool) {
	n, err := strconv.ParseInt(t.text, 10, 64)
	return n, err == nil && t.kind == 'i'
}
