// Package localapi supplies a private request adapter for operator-owned Lambda
// runtimes. It never executes guest code, opens a listener or dials an upstream.
package localapi

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/apirouting"
)

type route struct {
	Method, Path, Authorization, Integration string
	Scopes                                   []string
}
type config struct {
	Host, Region string
	iam          *aws.LocalExecuteAPI
	Version      string
	Routes       []route
	Authorizer   *authorizer
}

type request struct {
	Method, Target, Body string
	Headers              map[string]string
}

type reply struct {
	Status      int             `json:"status"`
	Integration string          `json:"integration,omitempty"`
	Event       json.RawMessage `json:"event,omitempty"`
}

var (
	method  = regexp.MustCompile("^(GET|POST|DELETE|HEAD|OPTIONS|PATCH|PUT)$")
	segment = regexp.MustCompile("^(?:[A-Za-z0-9_.:~-]+|\\{[A-Za-z0-9_-]+[+]?\\})$")
)

func (c *config) validate() error {
	if c.Version != "1.0" && c.Version != "2.0" || len(c.Routes) == 0 || len(c.Routes) > 1024 {
		return errConfig
	}
	if c.Authorizer != nil {
		if err := c.Authorizer.init(); err != nil {
			return err
		}
	}
	seen := map[string]bool{}
	for _, r := range c.Routes {
		if !method.MatchString(r.Method) || r.Integration == "" || !strings.HasPrefix(r.Path, "/") || len(r.Path) > 1024 || strings.Contains(r.Path, "//") || len(r.Path) > 1 && strings.HasSuffix(r.Path, "/") {
			return errConfig
		}
		switch r.Authorization {
		case "AWS_IAM":
			if c.iam == nil || len(r.Scopes) > 0 {
				return errConfig
			}
		case "NONE":
			if len(r.Scopes) != 0 {
				return errConfig
			}
		case "JWT":
			if c.Version != "2.0" || c.Authorizer == nil || c.Authorizer.ClientCredentials && len(r.Scopes) == 0 {
				return errConfig
			}
		case "COGNITO_USER_POOLS":
			if c.Version != "1.0" || c.Authorizer == nil || c.Authorizer.ClientCredentials && len(r.Scopes) == 0 {
				return errConfig
			}
		default:
			return errConfig
		}
		shape := r.Method
		names := map[string]bool{}
		parts := apirouting.SplitPath(r.Path)
		for i, v := range parts {
			if !segment.MatchString(v) || v == "." || v == ".." {
				return errConfig
			}
			if strings.HasPrefix(v, "{") {
				name := strings.TrimSuffix(v[1:len(v)-1], "+")
				if names[name] {
					return errConfig
				}
				names[name] = true
				if strings.HasSuffix(v, "+}") {
					if i+1 != len(parts) {
						return errConfig
					}
					v = "{+}"
				} else {
					v = "{}"
				}
			}
			shape += "/" + v
		}
		if seen[shape] {
			return errConfig
		}
		seen[shape] = true
	}
	return nil
}

func (c *config) project(in request) reply {
	u, err := url.ParseRequestURI(in.Target)
	if err != nil || u.IsAbs() || !method.MatchString(in.Method) || !strings.HasPrefix(u.Path, "/") || len(u.Path) > 1024 || strings.Contains(u.Path, "//") || strings.ContainsAny(u.Path, "?#\x00\\") || strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") {
		return reply{Status: 400}
	}
	parts := apirouting.SplitPath(u.Path)
	for _, v := range parts {
		if v == "." || v == ".." {
			return reply{Status: 400}
		}
	}
	var selected *route
	var params map[string]string
	rank := ""
	for i := range c.Routes {
		r := &c.Routes[i]
		if c.Version == "2.0" && r.Method != in.Method {
			continue
		}
		captured, _, ok := apirouting.MatchPath(r.Path, parts)
		if !ok {
			continue
		}
		score := apirouting.Specificity(r.Path)
		if selected != nil && (score < rank || score == rank && selected.Method == in.Method) {
			continue
		}
		selected, params, rank = r, captured, score
	}
	if selected == nil || selected.Method != in.Method {
		return reply{Status: 404}
	}
	h := make(http.Header)
	for k, v := range in.Headers {
		if h.Values(k) != nil || strings.ContainsAny(k+v, "\r\n\x00") {
			return reply{Status: 400}
		}
		h.Set(k, v)
	}
	var claims map[string]string
	req := &http.Request{Method: in.Method, URL: u, Header: h, Host: h.Get("Host"), Proto: "HTTP/1.1"}
	if selected.Authorization == "AWS_IAM" {
		if !c.iam.Authorize(req, []byte(in.Body)) {
			return reply{Status: 403}
		}
		h.Del("X-Amz-Date")
		h.Del("X-Amz-Content-Sha256")
	} else if selected.Authorization != "NONE" {
		var status int
		claims, status = c.Authorizer.verify(h.Get("Authorization"), selected.Scopes)
		if status != 200 {
			return reply{Status: status}
		}
	}
	h.Del("Authorization")

	route := apirouting.ProxyRequest{APIID: "local", Stage: "$default", Path: u.Path, RequestID: rand.Text(), ResourcePath: selected.Path, PathParameters: params}
	event, err := apirouting.BuildGatewayEvent(req, route, []byte(in.Body), c.Version, claims)
	if err != nil {
		return reply{Status: 400}
	}
	return reply{Status: 200, Integration: selected.Integration, Event: event}
}

func decode(line []byte, target any) bool {
	if !utf8.Valid(line) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	return dec.Decode(target) == nil && dec.Decode(new(any)) == io.EOF
}

// Run exchanges bounded JSON lines in order. Only the first frame supplies a
// route table and trust anchors. Malformed requests cannot replace that table.
func Run(input io.Reader, output io.Writer, operatorToken string) error {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(nil, 2*apirouting.MaxProxyEventBytes)
	var c config
	if !scanner.Scan() || !decode(scanner.Bytes(), &c) {
		return errConfig
	}
	if operatorToken != "" {
		verifier, err := aws.NewLocalExecuteAPI(operatorToken, c.Host, c.Region)
		if err != nil {
			return errConfig
		}
		c.iam = verifier
	}
	if c.validate() != nil {
		return errConfig
	}
	out := json.NewEncoder(output)
	if err := out.Encode(reply{Status: 204}); err != nil {
		return err
	}
	for scanner.Scan() {
		var in request
		result := reply{Status: 400}
		if decode(scanner.Bytes(), &in) {
			result = c.project(in)
		}
		if err := out.Encode(result); err != nil {
			return err
		}
	}
	if scanner.Err() != nil {
		return errors.New("local API input interrupted or too large")
	}
	return nil
}
