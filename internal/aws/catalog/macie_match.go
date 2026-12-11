package catalog

import (
	"context"
	"encoding/json"
	"regexp"
	"regexp/syntax"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Amazon Macie custom data identifier matching for unstructured text. The
// rules are the ones the Macie user guide states under "Configuration options
// for custom data identifiers": a regular expression, keywords that must
// precede the match within the maximum match distance, and ignore words.

// macieLocations is the documented quota "Detection locations per sensitive
// data finding: 15".
const macieLocations = 15

// macieTextExtensions are the file name extensions the user guide lists for
// non-binary text files, without .csv, .json, .jsonl and .tsv: Macie applies
// column and record rules to those four, which this simulator does not have.
var macieTextExtensions = map[string]bool{"htm": true, "html": true, "txt": true, "xml": true, "yaml": true, "yml": true}

// macieExtension is the file name extension of a key without its dot: what
// follows the last dot of the last path segment. A key that ends in a slash
// and a name that is nothing but an extension, such as .txt, have none.
func macieExtension(key string) string {
	name := key[strings.LastIndexByte(key, '/')+1:]
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return ""
	}
	return name[dot+1:]
}

func macieClassifiable(key string) bool { return macieTextExtensions[macieExtension(key)] }

// macieRegex compiles a custom data identifier expression with Go's RE2
// engine. The user guide lists backreferences, capturing groups and
// look-around among the constructs Macie does not support; RE2 has no
// backreferences or look-around, and capturing groups are refused here.
func macieRegex(expression string) (*regexp.Regexp, int, error) {
	compiled, err := regexp.Compile(expression)
	if err != nil {
		return nil, 0, invalid("The regex is not supported by the simulator's RE2 engine: %s.", err)
	}
	if compiled.NumSubexp() > 0 {
		return nil, 0, invalid("The regex has a capturing group, which Macie does not support; use a non-capturing group (?:...).")
	}
	// The matching time of an expression grows with its compiled size. Macie
	// limits bounded repeats for the same reason; its exact limits are not
	// published, so the simulator bounds the compiled program instead.
	instructions := macieInstructions(expression)
	if instructions > macieProgram {
		return nil, 0, invalid("The regex is too large for the simulator: it compiles to %d instructions, more than %d. Use smaller bounded repeats.", instructions, macieProgram)
	}
	return compiled, instructions, nil
}

// macieInstructions is the size of the program Go compiles for an expression
// that regexp.Compile accepted.
func macieInstructions(expression string) int {
	tree, _ := syntax.Parse(expression, syntax.Perl)
	program, _ := syntax.Compile(tree.Simplify())
	return len(program.Inst)
}

type macieLevel struct {
	threshold int64
	score     int64
}

// macieCriteria is one custom data identifier ready to match.
type macieCriteria struct {
	id, arn, name string
	expression    *regexp.Regexp
	instructions  int
	keywords      []string // lower case
	ignore        []string
	distance      int
	levels        []macieLevel
}

var macieScores = map[string]int64{"LOW": 1, "MEDIUM": 2, "HIGH": 3}
var macieSeverities = map[int64]string{1: "Low", 2: "Medium", 3: "High"}

// macieCriteriaFrom reads detection criteria from a request or a stored
// custom data identifier. A missing distance is the documented default of 50.
func macieCriteriaFrom(document map[string]any) (*macieCriteria, error) {
	expression, instructions, err := macieRegex(gitString(document["regex"]))
	if err != nil {
		return nil, err
	}
	c := &macieCriteria{expression: expression, instructions: instructions, distance: 50}
	if distance, ok := Number(document["maximumMatchDistance"]); ok {
		c.distance = int(distance)
	}
	words, _ := document["keywords"].([]any)
	for _, word := range words {
		c.keywords = append(c.keywords, strings.Map(unicode.ToLower, gitString(word)))
	}
	words, _ = document["ignoreWords"].([]any)
	for _, word := range words {
		c.ignore = append(c.ignore, gitString(word))
	}
	levels, _ := document["severityLevels"].([]any)
	for _, item := range levels {
		level, _ := item.(map[string]any)
		threshold, _ := Number(level["occurrencesThreshold"])
		if score := macieScores[gitString(level["severity"])]; score != 0 {
			c.levels = append(c.levels, macieLevel{int64(threshold), score})
		}
	}
	if len(c.levels) == 0 {
		// Without severity settings a single occurrence is a Medium finding.
		c.levels = []macieLevel{{1, 2}}
	}
	return c, nil
}

// severity is the highest configured severity whose occurrences threshold the
// count reaches, or 0 when the count is below every threshold.
func (c *macieCriteria) severity(count int) int64 {
	var score int64
	for _, level := range c.levels {
		if int64(count) >= level.threshold && level.score > score {
			score = level.score
		}
	}
	return score
}

// occurrences returns the byte ranges of text that match the criteria. text
// must be valid UTF-8. Matches are the regular expression's successive
// non-overlapping matches; an empty match is not an occurrence.
func (c *macieCriteria) occurrences(text string) [][]int {
	matches := c.expression.FindAllStringIndex(text, -1)
	var last, position []int32
	if len(c.keywords) > 0 && len(matches) > 0 {
		last, position = macieKeywordEnds(text, c.keywords)
	}
	var found [][]int
	for _, match := range matches {
		if match[0] == match[1] || macieIgnored(text[match[0]:match[1]], c.ignore) {
			continue
		}
		if last != nil {
			// The keyword must be complete before the match starts, and its
			// end at most distance characters before the end of the match.
			end := last[position[match[0]]]
			if end < 0 || int(position[match[1]]-end) > c.distance {
				continue
			}
		}
		found = append(found, match)
	}
	return found
}

func macieIgnored(match string, ignore []string) bool {
	for _, word := range ignore {
		if strings.Contains(match, word) {
			return true
		}
	}
	return false
}

// macieKeywordEnds returns, for every character index of text, the largest
// character index at or before it where a keyword ends (-1 when none), and
// the character index of every byte offset of text. Keywords are compared
// after Unicode lower-casing of each character, which keeps character counts.
func macieKeywordEnds(text string, keywords []string) (last, position []int32) {
	lower := strings.Map(unicode.ToLower, text)
	position = macieCharacterIndex(text)
	lowerPosition := position
	if lower != text {
		lowerPosition = macieCharacterIndex(lower)
	}
	last = make([]int32, lowerPosition[len(lower)]+1)
	for i := range last {
		last[i] = -1
	}
	for _, keyword := range keywords {
		for at := 0; ; {
			i := strings.Index(lower[at:], keyword)
			if i < 0 {
				break
			}
			end := lowerPosition[at+i+len(keyword)]
			last[end] = end
			_, size := utf8.DecodeRuneInString(lower[at+i:])
			at += i + size
		}
	}
	for i := 1; i < len(last); i++ {
		if last[i] < 0 {
			last[i] = last[i-1]
		}
	}
	return last, position
}

// macieCharacterIndex maps every byte offset of text, and its length, to the
// number of characters before it.
func macieCharacterIndex(text string) []int32 {
	index := make([]int32, len(text)+1)
	var count int32
	for offset := range text {
		index[offset] = count
		count++
	}
	index[len(text)] = count
	// Offsets inside a multi-byte character are never looked up.
	return index
}

// macieLineRange locates an occurrence the way a Range object of a lineRanges
// array does: the line the occurrence starts on, the line it ends on, and
// the 1-based character position of its start on the first line.
func macieLineRange(text string, match []int) map[string]any {
	lineStart := strings.LastIndexByte(text[:match[0]], '\n') + 1
	_, size := utf8.DecodeLastRuneInString(text[:match[1]])
	return map[string]any{
		"start":       int64(strings.Count(text[:match[0]], "\n") + 1),
		"end":         int64(strings.Count(text[:match[1]-size], "\n") + 1),
		"startColumn": int64(utf8.RuneCountInString(text[lineStart:match[0]]) + 1),
	}
}

// macieDetection is what one custom data identifier found in one object.
type macieDetection struct {
	criteria *macieCriteria
	matches  [][]int
}

// macieClassify applies every identifier to one object's text and returns the
// classification result of a SensitiveData:S3Object/CustomIdentifier finding
// with its severity score, or nil when no identifier reaches its lowest
// occurrences threshold. The finding reports at most 15 locations in all,
// taken in the order the job lists its identifiers.
func macieClassify(ctx context.Context, text string, identifiers []*macieCriteria) (map[string]any, int64, error) {
	var detections []macieDetection
	var severity int64
	for _, identifier := range identifiers {
		// A cancelled request stops before the next expression runs.
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		matches := identifier.occurrences(text)
		if score := identifier.severity(len(matches)); score > 0 && len(matches) > 0 {
			detections = append(detections, macieDetection{identifier, matches})
			severity = max(severity, score)
		}
	}
	if len(detections) == 0 {
		return nil, 0, nil
	}
	var total, located int64
	items := make([]any, 0, len(detections))
	for _, detection := range detections {
		total += int64(len(detection.matches))
		item := map[string]any{"arn": detection.criteria.arn, "name": detection.criteria.name, "count": int64(len(detection.matches))}
		var ranges []any
		for _, match := range detection.matches {
			if located == macieLocations {
				break
			}
			ranges = append(ranges, macieLineRange(text, match))
			located++
		}
		if ranges != nil {
			item["occurrences"] = map[string]any{"lineRanges": ranges}
		}
		items = append(items, item)
	}
	return map[string]any{
		"additionalOccurrences": total > located,
		"customDataIdentifiers": map[string]any{"detections": items, "totalCount": total},
		"sizeClassified":        int64(len(text)),
		"status":                map[string]any{"code": "COMPLETE"},
	}, severity, nil
}

// macieTest answers TestCustomDataIdentifier with the same matcher the jobs use.
func macieTest(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	criteria, err := macieCriteriaFrom(q.input)
	if err != nil {
		return nil, err
	}
	return map[string]any{"matchCount": int64(len(criteria.occurrences(gitString(q.input["sampleText"]))))}, nil
}

// macieSample applies the documented sample text bound of TestCustomDataIdentifier.
func macieSample(input map[string]any) error {
	if err := customDataIdentifier(input); err != nil {
		return err
	}
	if utf8.RuneCountInString(gitString(input["sampleText"])) > 1000 {
		return Failure("ValidationException", "sampleText can contain at most 1,000 characters.")
	}
	return nil
}

func macieDecode(document string) (map[string]any, error) {
	decoder := json.NewDecoder(strings.NewReader(document))
	decoder.UseNumber()
	var value map[string]any
	err := decoder.Decode(&value)
	return value, err
}
