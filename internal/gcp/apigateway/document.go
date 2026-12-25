package apigateway

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxDocument = 128 << 10
	maxNodes    = 20_000 // YAML values of a document
	maxRoutes   = 200
	maxPath     = 1024
	// maxDeadline is that of API Gateway. A request ends earlier in the simulator.
	maxDeadline     = 600
	defaultDeadline = 15
)

// route is an operation of an API: which requests it takes and where they go.
type route struct {
	Method   string  `json:"method"`
	Template string  `json:"template"`           // the path with its base path
	Address  string  `json:"address"`            // the URL of the backend
	Constant bool    `json:"constant,omitempty"` // the path of the request becomes query parameters
	Deadline float64 `json:"deadline"`           // seconds
}

// document has the parts of an OpenAPI 2.0 document that decide where a request
// goes. The others describe the API, and nothing here reads them.
type document struct {
	Swagger  string                          `yaml:"swagger"`
	OpenAPI  string                          `yaml:"openapi"`
	BasePath string                          `yaml:"basePath"`
	Schemes  []string                        `yaml:"schemes"`
	Security yaml.Node                       `yaml:"security"`
	Schemas  yaml.Node                       `yaml:"securityDefinitions"`
	Backend  *backend                        `yaml:"x-google-backend"`
	Paths    map[string]map[string]yaml.Node `yaml:"paths"`
	Others   map[string]yaml.Node            `yaml:",inline"`
}

type operation struct {
	Security yaml.Node            `yaml:"security"`
	Backend  *backend             `yaml:"x-google-backend"`
	Others   map[string]yaml.Node `yaml:",inline"`
}

type backend struct {
	Address         string               `yaml:"address"`
	PathTranslation string               `yaml:"path_translation"`
	Deadline        float64              `yaml:"deadline"`
	Protocol        string               `yaml:"protocol"`
	JWTAudience     string               `yaml:"jwt_audience"`
	DisableAuth     bool                 `yaml:"disable_auth"`
	Others          map[string]yaml.Node `yaml:",inline"`
}

var (
	verbs    = []string{"get", "put", "post", "delete", "options", "head", "patch"}
	segment  = regexp.MustCompile(`^(?:[A-Za-z0-9._~!$&'()*+,;=:@%-]+|\{[A-Za-z_][A-Za-z0-9_.-]*\})$`)
	basePath = regexp.MustCompile(`^(?:/[A-Za-z0-9._~-]+)*/?$`)
)

// read reads the routes of a document. reachable says why a host cannot be a backend.
func read(raw []byte, reachable func(host string) string) ([]route, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil, rest.Invalid("The OpenAPI document is not valid YAML or JSON: %.300s.", err.Error())
	}
	// An alias would let a small document stand for a huge one.
	if nodes := maxNodes; !plain(&root, &nodes) {
		return nil, rest.Invalid("The simulator takes an OpenAPI document of at most %d values and without YAML aliases.", maxNodes)
	}
	var d document
	if err := root.Decode(&d); err != nil {
		var wrong *yaml.TypeError
		if errors.As(err, &wrong) && len(wrong.Errors) > 0 {
			return nil, rest.Invalid("The OpenAPI document has a value of the wrong type: %.300s.", wrong.Errors[0])
		}
		return nil, rest.Invalid("The OpenAPI document cannot be read: %.300s.", err.Error())
	}
	switch {
	case d.OpenAPI != "":
		return nil, rest.Invalid("The simulator reads OpenAPI 2.0, which begins with swagger: \"2.0\". It does not read OpenAPI %.16s.", d.OpenAPI)
	case d.Swagger != "2.0":
		return nil, rest.Invalid("The document must be OpenAPI 2.0, with swagger: \"2.0\".")
	case !d.Security.IsZero() || !d.Schemas.IsZero():
		return nil, rest.Invalid("The simulator has no API keys and fetches no keys of an issuer, so the document can have neither security nor securityDefinitions. Only the owner of the project can call a gateway.")
	case len(d.BasePath) > maxPath || !basePath.MatchString(d.BasePath):
		return nil, rest.Invalid("basePath must be a path without parameters.")
	case len(d.Paths) == 0:
		return nil, rest.Invalid("The document has no paths.")
	}
	if err := extensions("", d.Others); err != nil {
		return nil, err
	}
	routes, shapes := []route{}, map[string]string{}
	for _, path := range sorted(d.Paths) {
		full := strings.TrimSuffix(d.BasePath, "/") + path
		shape, err := shapeOf(full)
		if err != nil {
			return nil, err
		}
		if other, twice := shapes[shape]; twice {
			return nil, rest.Invalid("The paths %.200s and %.200s take the same requests.", other, path)
		}
		shapes[shape] = path
		others := map[string]yaml.Node{}
		for name, node := range d.Paths[path] {
			if !slices.Contains(verbs, name) {
				others[name] = node
				continue
			}
			where := name + " " + path
			var o operation
			if err := node.Decode(&o); err != nil {
				return nil, rest.Invalid("%.200s cannot be read: %.300s.", where, err.Error())
			}
			if !o.Security.IsZero() {
				return nil, rest.Invalid("%.200s: the simulator has no API keys and fetches no keys of an issuer, so an operation can have no security.", where)
			}
			if err := extensions(where+": ", o.Others); err != nil {
				return nil, err
			}
			r := route{Method: strings.ToUpper(name), Template: full}
			switch {
			case o.Backend != nil:
				err = o.Backend.into(&r, true, reachable)
			case d.Backend != nil:
				err = d.Backend.into(&r, false, reachable)
			default:
				err = rest.Invalid("it has no x-google-backend, and neither has the document.")
			}
			if err != nil {
				return nil, rest.Invalid("%.200s: %s", where, err.Error())
			}
			if routes = append(routes, r); len(routes) > maxRoutes {
				return nil, rest.Invalid("The simulator takes at most %d operations in an API config.", maxRoutes)
			}
		}
		if _, linked := others["$ref"]; linked {
			return nil, rest.Invalid("%.200s: the simulator does not follow $ref in paths.", path)
		}
		if err := extensions(path+": ", others); err != nil {
			return nil, err
		}
	}
	if len(routes) == 0 {
		return nil, rest.Invalid("The document has no operations.")
	}
	slices.SortFunc(routes, func(a, b route) int { return strings.Compare(a.Template+" "+a.Method, b.Template+" "+b.Method) })
	return routes, nil
}

func plain(n *yaml.Node, left *int) bool {
	if *left--; *left < 0 || n.Kind == yaml.AliasNode {
		return false
	}
	return !slices.ContainsFunc(n.Content, func(child *yaml.Node) bool { return !plain(child, left) })
}

func sorted[V any](m map[string]V) []string {
	all := make([]string, 0, len(m))
	for name := range m {
		all = append(all, name)
	}
	slices.Sort(all)
	return all
}

// extensions refuses the settings of Google that the simulator would ignore.
func extensions(where string, others map[string]yaml.Node) error {
	for _, name := range sorted(others) {
		if strings.HasPrefix(name, "x-google-") {
			return rest.Invalid("%.200s%.64s is not supported: of the extensions of Google the simulator reads only x-google-backend.", where, name)
		}
	}
	return nil
}

// shapeOf checks a path and returns it with a star for every parameter.
func shapeOf(path string) (string, error) {
	if len(path) > maxPath || !strings.HasPrefix(path, "/") {
		return "", rest.Invalid("A path must begin with a slash and have at most %d bytes: %.200q.", maxPath, path)
	}
	parts, seen := strings.Split(path[1:], "/"), map[string]bool{}
	for i, part := range parts {
		if part == "" && i == len(parts)-1 {
			continue
		}
		if !segment.MatchString(part) {
			return "", rest.Invalid("The path %.200q has a segment that is neither a text nor one parameter, such as {name}.", path)
		}
		if part[0] == '{' {
			if seen[part] {
				return "", rest.Invalid("The path %.200q has %.64s twice.", path, part)
			}
			seen[part], parts[i] = true, "*"
		}
	}
	return "/" + strings.Join(parts, "/"), nil
}

// into writes where a backend sends the requests of a route.
func (b *backend) into(r *route, own bool, reachable func(string) string) error {
	for _, name := range sorted(b.Others) {
		return fmt.Errorf("x-google-backend.%.64s is not supported", name)
	}
	at, err := url.Parse(b.Address)
	switch {
	case b.Address == "" || len(b.Address) > 2048 || err != nil || at.Scheme != "https" || at.User != nil || at.Port() != "" || at.RawQuery != "" || at.Fragment != "":
		return errors.New("x-google-backend.address must be an https URL with a host and a path, without a query")
	case b.Protocol != "" && b.Protocol != "http/1.1" && b.Protocol != "h2":
		return errors.New("x-google-backend.protocol must be http/1.1 or h2")
	case b.JWTAudience != "" && b.DisableAuth:
		return errors.New("x-google-backend can have only one of jwt_audience and disable_auth")
	case !(b.Deadline <= maxDeadline):
		return fmt.Errorf("x-google-backend.deadline must be at most %d seconds", maxDeadline)
	}
	if why := reachable(at.Hostname()); why != "" {
		return errors.New("x-google-backend.address: " + why)
	}
	switch b.PathTranslation {
	case "":
		r.Constant = own
	case "CONSTANT_ADDRESS":
		r.Constant = true
	case "APPEND_PATH_TO_ADDRESS":
	default:
		return errors.New("x-google-backend.path_translation must be APPEND_PATH_TO_ADDRESS or CONSTANT_ADDRESS")
	}
	r.Address, r.Deadline = "https://"+at.Host+at.EscapedPath(), defaultDeadline
	if b.Deadline > 0 {
		r.Deadline = b.Deadline
	}
	return nil
}

// match returns the values of the parameters when the route takes an escaped path.
func (r *route) match(path string) (names, values []string, ok bool) {
	want, given := strings.Split(r.Template, "/"), strings.Split(path, "/")
	if len(want) != len(given) {
		return nil, nil, false
	}
	for i, part := range want {
		if part != "" && part[0] == '{' {
			if given[i] == "" {
				return nil, nil, false
			}
			names, values = append(names, part[1:len(part)-1]), append(values, given[i])
		} else if text, err := url.PathUnescape(given[i]); err != nil || text != unescaped(part) {
			return nil, nil, false
		}
	}
	return names, values, true
}

func unescaped(part string) string {
	if text, err := url.PathUnescape(part); err == nil {
		return text
	}
	return part
}

// find returns the route of a request. A path with fewer parameters comes
// first. The status says why there is none.
func find(routes []route, method, path string) (chosen *route, names, values []string, status int) {
	status = http.StatusNotFound
	for i := range routes {
		n, v, ok := routes[i].match(path)
		if !ok {
			continue
		}
		if routes[i].Method != method {
			if chosen == nil {
				status = http.StatusMethodNotAllowed
			}
			continue
		}
		if chosen == nil || len(n) < len(names) {
			chosen, names, values, status = &routes[i], n, v, http.StatusOK
		}
	}
	return chosen, names, values, status
}

// target is the escaped path and the query of the request to the backend.
func (r *route) target(path, query string, names, values []string) (host, to, q string) {
	host, own, _ := strings.Cut(strings.TrimPrefix(r.Address, "https://"), "/")
	if own != "" {
		own = "/" + own
	}
	if !r.Constant {
		return host, strings.TrimSuffix(own, "/") + path, query
	}
	parameters := []string{}
	for i, name := range names {
		value, err := url.PathUnescape(values[i])
		if err != nil {
			value = values[i]
		}
		parameters = append(parameters, url.QueryEscape(name)+"="+url.QueryEscape(value))
	}
	if query != "" {
		parameters = append(parameters, query)
	}
	if own == "" {
		own = "/"
	}
	return host, own, strings.Join(parameters, "&")
}
