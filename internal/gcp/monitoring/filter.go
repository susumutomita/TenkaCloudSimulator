package monitoring

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/filter"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxFilter = 8 << 10 // a local bound; a filter comes in the URL
	maxOneOf  = 100     // the limit of Cloud Monitoring
)

// identity is what makes a time series different from others, and what a filter
// looks at. As JSON it is the key of the series.
type identity struct {
	Metric         string     `json:"-"`
	MetricLabels   rest.Texts `json:"m,omitempty"`
	Resource       string     `json:"r,omitempty"`
	ResourceLabels rest.Texts `json:"l,omitempty"`
}

// comparison tests one part of an identity.
type comparison struct {
	object, label string
	exists        bool              // for the test of a label, not of its value
	matches       func(string) bool // for the value; a missing label has an empty one
	exact         string            // the value of a plain =
	program       int               // instructions of a regular expression
}

type query = filter.Node[*comparison]

type parser struct {
	filter.Parser[*comparison]
	objects []string // that the method lets a filter name
}

var seriesObjects = []string{"project", "metric.type", "metric.labels", "resource.type", "resource.labels"}

func parse(text string, objects ...string) (*query, error) {
	p := &parser{objects: objects}
	p.Plain = true
	return p.Parse(text, maxFilter, p.term)
}

// labelObject matches a label in a filter or grouping. Both label and labels are in use.
var labelObject = regexp.MustCompile(`^((?:metric|resource)\.label)s?(?:\.(.*))?$`)

func (p *parser) term() (*query, error) {
	word := p.Word()
	c := &comparison{object: word}
	if parts := labelObject.FindStringSubmatch(word); parts != nil {
		c.object, c.label = parts[1]+"s", parts[2]
	}
	if c.label == "" && strings.HasSuffix(word, ".") && p.Next(`"`) {
		var err error
		if c.label, err = p.Quoted(false); err != nil {
			return nil, err
		}
	}
	if !slices.Contains(p.objects, c.object) {
		return nil, rest.Invalid("The filter names %.200q. In this method of the simulator it can name %s.", word, strings.Join(p.objects, ", "))
	}
	op := p.Operator([]string{"<=", ">=", "!=", "=", ":", "<", ">"})
	if op == "" {
		return nil, p.Wrong("An operator is missing")
	}
	c.exists = strings.HasSuffix(c.object, "labels") && c.label == ""
	if c.exists && op != ":" {
		return nil, p.Wrong("The name of a label is missing")
	}
	value, function, err := p.value()
	if err != nil {
		return nil, err
	}
	if function != "" {
		if c.matches, err = p.call(function, c); err != nil {
			return nil, err
		}
		if equal := c.matches; op == "!=" {
			c.matches = func(text string) bool { return !equal(text) }
		} else if op != "=" {
			return nil, p.Wrong("A function can only come after = and !=")
		}
		return filter.Term(c), nil
	}
	switch op {
	case ":":
		if c.matches = func(text string) bool { return strings.Contains(text, value) }; c.exists {
			c.label = value
		}
	case "=":
		c.exact, c.matches = value, func(text string) bool { return text == value }
	case "!=":
		c.matches = func(text string) bool { return text != value }
	default:
		number, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return nil, p.Wrong("A number is missing")
		}
		c.matches = func(text string) bool {
			n, err := strconv.ParseFloat(text, 64)
			return err == nil && (op[0] == '<' && n < number || op[0] == '>' && n > number || len(op) == 2 && n == number)
		}
	}
	return filter.Term(c), nil
}

// value reads a text, a number, true or false, or the name of a function.
func (p *parser) value() (value, function string, err error) {
	if p.Next(`"`) {
		value, err = p.Quoted(false)
		return value, "", err
	}
	if value = p.Word(); value == "" {
		return "", "", p.Wrong("A value is missing")
	}
	if p.Next("(") {
		return "", value, nil
	}
	return value, "", nil
}

// call reads the arguments of a function and returns what it tests.
func (p *parser) call(name string, c *comparison) (func(string) bool, error) {
	arguments := []string{}
	for more := p.Take("("); more; more = p.Take(",") {
		if !p.Next(`"`) || len(arguments) == maxOneOf {
			return nil, p.Wrong("The function needs texts in double quotes, at most 100")
		}
		text, err := p.Quoted(name == "monitoring.regex.full_match")
		if err != nil {
			return nil, err
		}
		arguments = append(arguments, text)
	}
	if !p.Take(")") {
		return nil, p.Wrong("A closing parenthesis is missing")
	}
	if name == "one_of" {
		return func(text string) bool { return slices.Contains(arguments, text) }, nil
	}
	if len(arguments) != 1 {
		return nil, p.Wrong("The function needs one text")
	}
	argument := arguments[0]
	switch name {
	case "starts_with":
		return func(text string) bool { return strings.HasPrefix(text, argument) }, nil
	case "ends_with":
		return func(text string) bool { return strings.HasSuffix(text, argument) }, nil
	case "has_substring":
		return func(text string) bool { return strings.Contains(text, argument) }, nil
	case "monitoring.regex.full_match":
		pattern, program, err := filter.Expression("^(?:" + argument + ")$")
		if err != nil {
			return nil, err
		}
		c.program = program
		return pattern.MatchString, nil
	}
	return nil, rest.Invalid("The filter calls %.64q. The functions are starts_with, ends_with, has_substring, one_of and monitoring.regex.full_match.", name)
}

// selects reports whether a filter selects an identity of this project.
func (e *Engine) selects(b *budget.Budget, n *query, id *identity) (bool, error) {
	matches := n.Selects(func(c *comparison) bool {
		values := []string{}
		switch c.object {
		case "project":
			values = append(values, e.api.Config.Project, e.number)
		case "metric.type":
			values = append(values, id.Metric)
		case "resource.type":
			values = append(values, id.Resource)
		default:
			labels := id.MetricLabels
			if c.object == "resource.labels" {
				labels = id.ResourceLabels
			}
			if text, found := labels[c.label]; found || !c.exists {
				values = append(values, text)
			}
			if c.exists {
				return len(values) > 0
			}
		}
		return slices.ContainsFunc(values, func(text string) bool {
			return b.Spend(16+(len(text)+len(c.exact))*(1+c.program/8)) == nil && c.matches(text)
		})
	})
	return matches, b.Err()
}

// metricType returns the one type of metric that a filter for time series must
// select.
func metricType(n *query) (string, error) {
	parts, found := n.Parts, ""
	if n.Op != "AND" {
		parts = []*query{n}
	}
	for _, part := range parts {
		if c := part.Term; c != nil && c.object == "metric.type" && c.exact != "" {
			if found != "" && found != c.exact {
				return "", rest.Invalid("The filter selects two types of metrics. A request returns time series of one.")
			}
			found = c.exact
		}
	}
	if found == "" {
		return "", rest.Invalid(`The filter must select one type of metric, such as metric.type = "custom.googleapis.com/orders".`)
	}
	return found, nil
}
