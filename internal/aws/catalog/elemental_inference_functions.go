package catalog

import (
	"reflect"
	"slices"
	"strings"
)

// eiContexts are the fields of media that a request expression can read, in
// the order in which contextTypes lists them.
var eiContexts = []struct{ field, kind string }{
	{"frames", "FRAMES"}, {"transcript", "SUBTITLES"}, {"contextual", "CONTEXTUAL_METADATA"}, {"clip", "CLIP_METADATA"}}

func eiFunctionRequest(in map[string]any) error {
	if err := eiTags(in); err != nil {
		return err
	}
	return eiDeriveFunction(ibClone(in))
}

func eiNewFunction(document map[string]any) {
	eiUnreferenced(document)
	// eiFunctionRequest has refused what this could refuse.
	_ = eiDeriveFunction(document)
}

// eiDeriveFunction checks a function as "Creating or updating a function" of
// the user guide says, and derives contextTypes from its request expression.
func eiDeriveFunction(document map[string]any) error {
	if document["responseExpression"] == "" {
		delete(document, "responseExpression")
	}
	if _, err := eiTokens(dataText(document["responseExpression"])); err != nil {
		return invalid("responseExpression: %v", err)
	}
	tokens, err := eiTokens(dataText(document["requestExpression"]))
	if err != nil {
		return invalid("requestExpression: %v", err)
	}
	reads := eiReads(tokens)
	document["contextTypes"] = reads
	frames := slices.Contains(reads, any("FRAMES"))
	if len(reads) > 2 || len(reads) == 2 && !frames {
		return invalid("requestExpression: a function reads at most one of media.transcript, media.contextual and media.clip.")
	}
	if lookupPath(document, "target.passthrough") != nil {
		if frames {
			return invalid("requestExpression: a passthrough function cannot read media.frames.")
		}
	} else if document["eventBridgeDelivery"] == "ENABLED" && document["responseExpression"] == nil {
		return invalid("eventBridgeDelivery: a function with a bedrock target needs a responseExpression to deliver its result.")
	}
	return nil
}

// eiFunctionInUse keeps what the feeds that use a function were checked against.
func eiFunctionInUse(_ querier, previous, next row) error {
	if eiFeeds(previous.Document) == 0 {
		return nil
	}
	for _, member := range []string{"name", "target", "contextTypes"} {
		if !reflect.DeepEqual(previous.Document[member], next.Document[member]) {
			return invalid("%s cannot change while a feed uses the function.", member)
		}
	}
	if next.Document["eventBridgeDelivery"] == "ENABLED" && previous.Document["eventBridgeDelivery"] != "ENABLED" {
		return invalid("eventBridgeDelivery cannot become ENABLED while a feed uses the function.")
	}
	return nil
}

// eiToken is a part of a JSONata expression: a name, another operand (a
// string, a variable or a regular expression) or a sign.
type eiToken struct {
	kind byte // 'n', 'v' or 's'
	text string
}

const eiSigns = ".[]{}(),@#;:?+-*/%|=<>^&!~"

// eiTokens splits a JSONata expression, so that text in a string or a comment
// is not taken for a path. It refuses only what does not end.
func eiTokens(text string) ([]eiToken, error) {
	var tokens []eiToken
	var open []byte
	for i := 0; i < len(text); {
		c, start := text[i], i
		switch {
		case strings.IndexByte(" \t\r\n\v", c) >= 0:
			i++
		case strings.HasPrefix(text[i:], "/*"):
			end := strings.Index(text[i+2:], "*/")
			if end < 0 {
				return nil, invalid("a comment does not end.")
			}
			i += end + 4
		case c == '`':
			end := strings.IndexByte(text[i+1:], c)
			if end < 0 {
				return nil, invalid("a quoted name does not end.")
			}
			i += end + 2
			tokens = append(tokens, eiToken{'n', text[start+1 : i-1]})
		case c == '"' || c == '\'' || c == '/' && !eiOperand(tokens):
			if i = eiQuoted(text, i); i < 0 {
				return nil, invalid("a string or a regular expression does not end.")
			}
			tokens = append(tokens, eiToken{'v', ""})
		case strings.IndexByte(eiSigns, c) >= 0:
			i++
			if at := strings.IndexByte("([{", c); at >= 0 {
				open = append(open, ")]}"[at])
			} else if strings.IndexByte(")]}", c) >= 0 {
				if len(open) == 0 || open[len(open)-1] != c {
					return nil, invalid("%q closes nothing.", c)
				}
				open = open[:len(open)-1]
			}
			tokens = append(tokens, eiToken{'s', text[start:i]})
		default:
			for i < len(text) && strings.IndexByte(" \t\r\n\v\"'`"+eiSigns, text[i]) < 0 {
				i++
			}
			kind := byte('n')
			if c == '$' {
				kind = 'v'
			}
			tokens = append(tokens, eiToken{kind, text[start:i]})
		}
	}
	if len(open) > 0 {
		return nil, invalid("%q is missing.", open[len(open)-1])
	}
	return tokens, nil
}

// eiOperand reports that an expression has a value before the next sign, which
// makes a slash a division and not the start of a regular expression.
func eiOperand(tokens []eiToken) bool {
	if len(tokens) == 0 {
		return false
	}
	last := tokens[len(tokens)-1]
	return last.kind != 's' || strings.Contains(")]}", last.text)
}

// eiQuoted returns the end of the string or the regular expression at i, or -1.
// A slash inside the brackets of a regular expression does not end it.
func eiQuoted(text string, i int) int {
	quote, depth := text[i], 0
	for i++; i < len(text); i++ {
		switch c := text[i]; {
		case c == '\\':
			i++
		case c == quote && depth <= 0:
			return i + 1
		case quote == '/' && strings.IndexByte("([{", c) >= 0:
			depth++
		case quote == '/' && strings.IndexByte(")]}", c) >= 0:
			depth--
		}
	}
	return -1
}

// eiReads lists what the paths media.<field> of an expression read. The path
// may start at the root of the input ($$.media), but not inside another path.
func eiReads(tokens []eiToken) []any {
	fields, dot := map[string]bool{}, eiToken{'s', "."}
	for i, t := range tokens {
		if t != (eiToken{'n', "media"}) || i+2 >= len(tokens) || tokens[i+1] != dot || tokens[i+2].kind != 'n' {
			continue
		}
		if i == 0 || tokens[i-1] != dot || i > 1 && (tokens[i-2] == eiToken{'v', "$"} || tokens[i-2] == eiToken{'v', "$$"}) {
			fields[tokens[i+2].text] = true
		}
	}
	reads := []any{}
	for _, context := range eiContexts {
		if fields[context.field] {
			reads = append(reads, context.kind)
		}
	}
	return reads
}
