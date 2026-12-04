package catalog

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// The initial local publication supports the standard text improvement plan.
// Other resource and integration objects are refused when importing the draft.
type waLens struct {
	SchemaVersion string     `json:"schemaVersion"`
	Name          string     `json:"name"`
	Description   string     `json:"description"`
	Pillars       []waPillar `json:"pillars"`
}
type waPillar struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Questions []waQuestion `json:"questions"`
}
type waQuestion struct {
	ID          string     `json:"id"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Choices     []waChoice `json:"choices"`
	Rules       []waRule   `json:"riskRules"`
}
type waChoice struct {
	ID    string  `json:"id"`
	Title string  `json:"title"`
	Plan  *waPlan `json:"improvementPlan,omitempty"`
}
type waPlan struct {
	Text string `json:"displayText"`
}
type waRule struct {
	Condition string `json:"condition"`
	Risk      string `json:"risk"`
}

var waID = regexp.MustCompile(`^[a-zA-Z0-9_]{3,128}$`)
var waVersion = regexp.MustCompile(`^[a-zA-Z0-9.]{1,32}$`)
var waPublicAlias = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
var waHex = regexp.MustCompile(`^[a-f0-9]{32}$`)
var waRisk = map[string]string{"HIGH_RISK": "HIGH", "MEDIUM_RISK": "MEDIUM", "NO_RISK": "NONE"}

func waText(s string, max int) bool {
	return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= max
}
func waUnique(seen map[string]bool, id string) bool {
	if !waID.MatchString(id) || seen[id] {
		return false
	}
	seen[id] = true
	return true
}

// Reject duplicate names and wrong-case aliases before Go struct decoding,
// which otherwise accepts both. Embedded JSON is untrusted operator content.
var waFieldNames = map[string]bool{"schemaVersion": true, "name": true, "description": true, "pillars": true, "id": true, "questions": true, "title": true, "choices": true, "riskRules": true, "condition": true, "risk": true, "improvementPlan": true, "displayText": true}

func waKeys(d *json.Decoder, depth int) error {
	if depth > 18 {
		return invalid("The lens JSON is too deeply nested.")
	}
	t, err := d.Token()
	if err != nil {
		return err
	}
	switch t {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || !waFieldNames[name] || seen[name] {
				return invalid("Use distinct documented lens JSON fields.")
			}
			seen[name] = true
			if err := waKeys(d, depth+1); err != nil {
				return err
			}
		}
		_, err = d.Token()
	case json.Delim('['):
		for d.More() {
			if err := waKeys(d, depth+1); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func waParseLens(raw string) (waLens, error) {
	var lens waLens
	if len(raw) > 32<<10 || !utf8.ValidString(raw) {
		return lens, invalid("A local lens must be valid UTF-8 and at most 32 KiB.")
	}
	d := json.NewDecoder(strings.NewReader(raw))
	if err := waKeys(d, 0); err != nil {
		return lens, invalid("The lens JSON is invalid or ambiguous.")
	}
	if _, err := d.Token(); err != io.EOF {
		return lens, invalid("Supply one lens document.")
	}
	d = json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&lens); err != nil {
		return lens, invalid("Use the supported fields of custom lens schema 2021-11-01.")
	}
	if lens.SchemaVersion != "2021-11-01" || !waText(lens.Name, 128) || !waText(lens.Description, 2048) || len(lens.Pillars) < 1 || len(lens.Pillars) > 10 {
		return lens, invalid("Supply a named 2021-11-01 lens with a description and 1–10 pillars.")
	}
	pillars, questions := map[string]bool{}, map[string]bool{}
	for _, p := range lens.Pillars {
		if !waUnique(pillars, p.ID) || len(p.ID) > 64 || !waText(p.Name, 128) || len(p.Questions) < 1 || len(p.Questions) > 20 {
			return lens, invalid("Each local pillar needs a distinct ID of 3–64 characters, a name, and 1–20 questions.")
		}
		for _, q := range p.Questions {
			if !waUnique(questions, q.ID) || !waText(q.Title, 128) || !waText(q.Description, 2048) || len(q.Choices) < 1 || len(q.Choices) > 15 {
				return lens, invalid("Each question needs a distinct ID, title, description and 1–15 choices.")
			}
			choices := map[string]bool{}
			none := 0
			for _, c := range q.Choices {
				isNone := strings.HasSuffix(c.ID, "_no")
				if isNone {
					none++
				}
				if !waUnique(choices, c.ID) || !waText(c.Title, 128) || (!isNone && c.Plan == nil) || (c.Plan != nil && !waText(c.Plan.Text, 2048)) || none > 1 {
					return lens, invalid("Supply distinct choices and text improvement plans; only one none-of-these choice is permitted.")
				}
			}
			if len(q.Rules) < 1 || len(q.Rules) > 3 {
				return lens, invalid("Supply 1–3 ordered risk rules ending in default.")
			}
			levels := map[string]bool{}
			for i, r := range q.Rules {
				if waRisk[r.Risk] == "" || levels[r.Risk] || (r.Condition == "default") != (i == len(q.Rules)-1) {
					return lens, invalid("Each risk level must be unique, with a final default.")
				}
				levels[r.Risk] = true
				if r.Condition != "default" {
					if _, err := waCondition(r.Condition, choices, nil); err != nil {
						return lens, err
					}
				}
			}
		}
	}
	return lens, nil
}

type waExpression struct {
	text            string
	known, selected map[string]bool
}

func (p *waExpression) take(token string) bool {
	p.text = strings.TrimSpace(p.text)
	if !strings.HasPrefix(p.text, token) {
		return false
	}
	p.text = p.text[len(token):]
	return true
}
func waCondition(text string, known, selected map[string]bool) (bool, error) {
	if len(text) > 512 {
		return false, invalid("Local risk conditions allow at most 512 bytes.")
	}
	p := waExpression{text: text, known: known, selected: selected}
	value, err := p.or(0)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(p.text) != "" {
		return false, invalid("Unexpected symbol in risk condition.")
	}
	return value, nil
}
func (p *waExpression) or(depth int) (bool, error) {
	v, err := p.and(depth)
	for err == nil && p.take("||") {
		var rhs bool
		rhs, err = p.and(depth)
		v = v || rhs
	}
	return v, err
}
func (p *waExpression) and(depth int) (bool, error) {
	v, err := p.atom(depth)
	for err == nil && p.take("&&") {
		var rhs bool
		rhs, err = p.atom(depth)
		v = v && rhs
	}
	return v, err
}
func (p *waExpression) atom(depth int) (bool, error) {
	if depth > 16 {
		return false, invalid("Risk conditions allow at most 16 nested expressions.")
	}
	if p.take("!") {
		v, err := p.atom(depth + 1)
		return !v, err
	}
	if p.take("(") {
		v, err := p.or(depth + 1)
		if err == nil && !p.take(")") {
			err = invalid("Unclosed risk expression.")
		}
		return v, err
	}
	n := 0
	for _, c := range p.text {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			break
		}
		n++
	}
	id := p.text[:n]
	if n == 0 || !p.known[id] {
		return false, invalid("Risk rules must refer to a choice of this question.")
	}
	p.text = p.text[n:]
	return p.selected[id], nil
}
