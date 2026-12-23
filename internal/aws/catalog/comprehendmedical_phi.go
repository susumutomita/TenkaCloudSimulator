package catalog

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// The simulator has no clinical model. DetectPHI and PHI detection jobs return
// only protected health information that has a written form: each rule below is
// the simulator's own and matches characters, not meaning.
// docs/aws-comprehend-medical.md gives for each rule examples of what it finds,
// what it misses and what it takes wrongly.

// medicalPHIVersion is the ModelVersion of every result of these rules. AWS
// writes X.X.X there; this names the simulator's rules instead and changes when
// a rule changes.
const medicalPHIVersion = "tenkacloud-simulator-phi-rules-1"

// medicalPHIScore is the Score of every entity. It says that a rule matched
// and is no measure of confidence, so it is the same for all of them.
const medicalPHIScore = 1

// medicalPHIRule finds one written form. Its first group is the entity; what
// the form needs around it (a label, a word boundary) stays outside.
// part, if set, returns the beginning of the group that is the entity, or "" to
// refuse the match.
type medicalPHIRule struct {
	kind string
	form *regexp.Regexp
	part func(string) string
}

const (
	// An entity neither starts nor ends inside a word or a number. A combining
	// mark belongs to the letter before it.
	phiEdge = `(?:^|[^\p{L}\p{M}\p{N}])`
	phiEnd  = `(?:$|[^\p{L}\p{M}\p{N}])`

	phiMonth = `(?:0?[1-9]|1[0-2])`
	phiDay   = `(?:0?[1-9]|[12]\d|3[01])`
	phiYear  = `(?:1[89]|2[01])\d\d`
	phiNth   = phiDay + `(?:st|nd|rd|th)?`
	phiMonat = `(?:Jan(?:uary)?|Feb(?:ruary)?|Mar(?:ch)?|Apr(?:il)?|May|June?|July?|Aug(?:ust)?|Sep(?:t(?:ember)?)?|Oct(?:ober)?|Nov(?:ember)?|Dec(?:ember)?)`

	// An age may have decimals. It is no part of a longer number: not the 5 of
	// 2.5, .5 or 120/5, nor the 2 of 2.555.
	phiAge     = `(?:1[0-2]\d|[1-9]?\d)(?:\.\d{1,2})?`
	phiYears   = phiAge + `(?:(?:-|[ \t]+to[ \t]+)` + phiAge + `)?`
	phiAgeEdge = `(?:^|[^\p{L}\p{M}\p{N}.,/]|(?:^|\P{N})[,/])`
	phiAgeEnd  = `(?:$|[^\p{L}\p{M}\p{N}.,/]|[.,/](?:$|\P{N}))`
	phiUnits   = `[ \t-]+(?i:months?|weeks?|days?)`

	phiLabel = `(?i:MRN|SSN|NPI|VIN|` + phiRecord + `[ \t]+(?:number|no\.|id|identifier))[ \t:#=]+(?i:is[ \t]+)?|(?i:` + phiRecord + `)[ \t]*#[ \t]*`
	// phiRecord names what an identifier belongs to.
	phiRecord = `(?:account|certificate|chart|clinical trial|device|encounter|facility|health plan|licen[cs]e|medical record|member|patient|policy|serial|social security|subscriber|vehicle)`

	phiExtension = `(?:[ \t]?(?i:x|ext\.?)[ \t]?\d{1,6})?`

	// A name word: Smith, McDonald, O'Brien, Smith-Jones or the initial J.
	phiWord  = `(?:` + phiUpper + `\.|(?:` + phiUpper + `['’])?` + phiPart + `(?:-` + phiPart + `)*)`
	phiPart  = phiUpper + phiLower + `(?:` + phiUpper + phiLower + `)*`
	phiUpper = `\p{Lu}\p{M}*`
	phiLower = `(?:\p{Ll}\p{M}*)+`
	// phiField starts the field that may follow a name on the same line.
	phiField = `(?i:account|address|aged?|birth|certificate|chart|clinical|date|device|dob|e-?mail|encounter|facility|fax|gender|health|id|insurance|licen[cs]e|medical|member|mobile|mrn|name|npi|pager|patient|phone|policy|serial|sex|social|ssn|subscriber|tel|telephone|vehicle|vin)`
)

// medicalPHIRules are tried in this order; text that one rule has taken is not
// given to a later one, so a date inside a URL belongs to the URL.
var medicalPHIRules = []medicalPHIRule{
	{kind: "URL", form: regexp.MustCompile(phiEdge + `((?i:https?://|www\.)[\p{L}\p{N}](?:[^\s<>"]*[^\s<>"'.,;:!?)\]}])?)`)},
	{kind: "EMAIL", form: regexp.MustCompile(phiEdge + `([A-Za-z0-9_][A-Za-z0-9._%+'-]*@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,})` + phiEnd)},
	{kind: "ID", form: regexp.MustCompile(phiEdge + `(?:` + phiLabel + `)((?:[A-Za-z0-9][A-Za-z0-9-]*)?\d(?:[A-Za-z0-9-]*[A-Za-z0-9])?)` + phiEnd)},
	{kind: "ID", form: regexp.MustCompile(phiEdge + `(\d{3}-\d{2}-\d{4}|NCT\d{8})` + phiEnd)},
	{kind: "PHONE_OR_FAX", form: regexp.MustCompile(phiEdge + `((?:\+?1[ .-]?)?(?:\(\d{3}\)[ ]?\d{3}[ .-]|\d{3}[.-]\d{3}[.-])\d{4}` + phiExtension + `)` + phiEnd)},
	{kind: "PHONE_OR_FAX", form: regexp.MustCompile(phiEdge + `(\+[1-9]\d{0,2}(?:[ .-]?\(?\d{1,4}\)?){1,6}[ .-]?\d{2,4}` + phiExtension + `)` + phiEnd), part: phiInternational},
	{kind: "PHONE_OR_FAX", form: regexp.MustCompile(phiEdge + `(?i:phone|telephone|tel|fax|pager|mobile)(?i:\.|[ \t]+(?:number|no\.))?[ \t:#]+((?:(?:1[ .-]?)?\d{3}[ .-]?)?\d{3}[ .-]?\d{4}` + phiExtension + `)` + phiEnd)},
	{kind: "DATE", form: regexp.MustCompile(phiEdge + `(` + phiYear + `(?:-(?:0[1-9]|1[0-2])-|/(?:0[1-9]|1[0-2])/)(?:0[1-9]|[12]\d|3[01]))(?:$|[^\p{L}\p{M}\p{N}]|T\d)`)},
	{kind: "DATE", form: regexp.MustCompile(phiEdge + `((?:` + phiMonth + `/` + phiDay + `|` + phiDay + `/` + phiMonth + `)/(?:` + phiYear + `|\d\d)|(?:` + phiMonth + `-` + phiDay + `|` + phiDay + `-` + phiMonth + `)-` + phiYear + `)` + phiEnd)},
	{kind: "DATE", form: regexp.MustCompile(phiEdge + phiNamedMonth(phiMonat) + phiEnd)},
	{kind: "DATE", form: regexp.MustCompile(phiEdge + phiNamedMonth(strings.ToUpper(phiMonat)) + phiEnd)},
	{kind: "AGE", form: regexp.MustCompile(phiAgeEdge + `(` + phiYears + `)(?i:[ \t-]*(?:years?|yrs?)[ \t-]+(?:old|of[ \t]+age)|[ \t-]?(?:yo|y/o|y\.o\.?))` + phiEnd)},
	{kind: "AGE", form: regexp.MustCompile(phiAgeEdge + `(` + phiYears + phiUnits + `)(?i:[ \t-]+(?:old|of[ \t]+age))` + phiEnd)},
	{kind: "AGE", form: regexp.MustCompile(phiEdge + `(?i:aged?)(?:[ \t]*[:=][ \t]*|[ \t]+(?i:of[ \t]+|is[ \t]+)?)(` + phiYears + `(?:` + phiUnits + `)?)` + phiAgeEnd)},
	{kind: "NAME", form: regexp.MustCompile(phiEdge + `(?:(?:Mrs?|Ms)\.?|(?:Dr|Prof)\.)[ \t]+(` + phiWord + `(?:[ \t]+` + phiWord + `){0,2})` + phiEnd), part: phiName},
	{kind: "NAME", form: regexp.MustCompile(`(?:(?m:^)[ \t]*|[,;|.][ \t]*|[ \t]{2})(?i:(?:(?:patient|full|first|middle|last)[ \t]+)?name)[ \t]*:[ \t]*(` + phiWord + `,[ \t]+` + phiWord + `(?:[ \t]+` + phiWord + `)?|` + phiWord + `(?:[ \t]+` + phiWord + `){0,3})(?:[ \t]*(?:$|[\r\n,;|.(])|[ \t]{2}|[ \t]` + phiField + phiEnd + `)`), part: phiName},
}

var phiNextField = regexp.MustCompile(`[ \t]+` + phiField + phiEnd)

// phiName ends a name before the label of the next field, as in Mr. Smith Age 48.
// The first word is always a name: Date is also a family name.
func phiName(words string) string {
	if next := phiNextField.FindStringIndex(words); next != nil {
		return words[:next[0]]
	}
	return words
}

// phiNamedMonth is a date with the month as a word: December 23, 2026,
// December 23, 23 December 2026, 23-Dec-2026, 23 December or December 2026.
func phiNamedMonth(month string) string {
	month += `\.?`
	return `(` + month + `[ \t]+` + phiNth + `(?:,?[ \t]+` + phiYear + `)?|` +
		phiNth + `(?:[ \t]+of)?[ \t-]+` + month + `(?:[ \t,-]+` + phiYear + `)?|` +
		month + `,?[ \t]+` + phiYear + `)`
}

// phiInternational holds a number after + to the 15 digits that E.164 allows,
// and to at least 8 so that a signed amount is not a telephone number.
func phiInternational(match string) string {
	number, _, _ := strings.Cut(strings.ToLower(match), "x")
	digits := 0
	for _, r := range number {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	if digits < 8 || digits > 15 {
		return ""
	}
	return match
}

// medicalPHIEntity is one Entity of the API.
type medicalPHIEntity struct {
	ID          int    `json:"Id"`
	BeginOffset int    `json:"BeginOffset"`
	EndOffset   int    `json:"EndOffset"`
	Score       int    `json:"Score"`
	Text        string `json:"Text"`
	Category    string `json:"Category"`
	Type        string `json:"Type"`
	Traits      []any  `json:"Traits"`
}

// medicalPHI returns the entities of a text in text order. Offsets count
// Unicode code points from 0 and EndOffset is the one after the last, as in the
// example of the Developer Guide page "Detect PHI".
func medicalPHI(text string) []medicalPHIEntity {
	type span struct {
		from, to int
		kind     string
	}
	var found []span
	taken := make([]bool, len(text))
	for _, rule := range medicalPHIRules {
		// The next search starts at the end of the entity, not of the match, so
		// the separator between two entities serves both.
		for at := 0; at < len(text); {
			match := rule.form.FindStringSubmatchIndex(text[at:])
			if match == nil {
				break
			}
			from, to := at+match[2], at+match[3]
			if rule.part != nil {
				if part := rule.part(text[from:to]); part != "" {
					to = from + len(part)
				} else {
					at = to
					continue
				}
			}
			at = to
			if slices.Contains(taken[from:to], true) {
				continue
			}
			for i := from; i < to; i++ {
				taken[i] = true
			}
			found = append(found, span{from, to, rule.kind})
		}
	}
	slices.SortFunc(found, func(a, b span) int { return a.from - b.from })
	entities := make([]medicalPHIEntity, 0, len(found))
	last, offset := 0, 0
	for id, s := range found {
		offset += utf8.RuneCountInString(text[last:s.from])
		begin := offset
		offset += utf8.RuneCountInString(text[s.from:s.to])
		last = s.to
		entities = append(entities, medicalPHIEntity{ID: id, BeginOffset: begin, EndOffset: offset, Score: medicalPHIScore, Text: text[s.from:s.to],
			Category: "PROTECTED_HEALTH_INFORMATION", Type: s.kind, Traits: []any{}})
	}
	return entities
}
