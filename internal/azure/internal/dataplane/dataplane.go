// Package dataplane holds what the data planes of Azure resources share: who
// may call them, strict reading of a request, and the description of their
// operations, from which the API reference is made.
package dataplane

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Config binds a data plane to the owner that the host configured. This is
// local authority: no key, signature, token or role of Azure is checked.
type Config struct {
	Owner   string
	Subject func(context.Context) (string, bool)
	// Resource finds the resource of the resource catalog that has the name. It
	// returns the key of its row and its document, or sql.ErrNoRows. It reads in
	// the transaction of the request, so that a resource cannot be deleted
	// between the look and the write.
	Resource func(tx *sql.Tx, name string) (key string, document map[string]any, err error)
	// Below calls visit with the resources of a type right below the one with
	// the key parent, in the order of their creation, or only with the one of a
	// name if it is not "".
	Below func(tx *sql.Tx, parent, resourceType, name string, visit func(key string, document map[string]any)) error
	Now   func() time.Time
}

// Ready checks the configuration and sets the clock.
func (c Config) Ready(db *sql.DB) (Config, error) {
	if db == nil || c.Owner == "" || c.Subject == nil {
		return c, errors.New("an Azure data plane needs a database, an owner and an authenticated subject")
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return c, nil
}

// Refused is 401 for a caller without an identity, 403 for one that is not the
// owner, and 0 for the owner. It is asked before anything else, so that nobody
// else learns which resources exist.
func (c Config) Refused(r *http.Request) int {
	switch subject, ok := c.Subject(r.Context()); {
	case !ok || subject == "":
		return http.StatusUnauthorized
	case subject != c.Owner:
		return http.StatusForbidden
	}
	return 0
}

// Network tells whether the settings of a resource shut out every caller of the
// simulator. All of them come over the public endpoint: there is no private
// endpoint, perimeter or trusted service, and no rule can name a local address.
// It looks at publicNetworkAccess and networkAcls.defaultAction only. A resource
// with other network settings, such as networkRuleSet, must check them itself.
func Network(document map[string]any) (private, firewall bool) {
	properties, _ := document["properties"].(map[string]any)
	access, _ := properties["publicNetworkAccess"].(string)
	rules, _ := properties["networkAcls"].(map[string]any)
	action, _ := rules["defaultAction"].(string)
	return access != "" && !strings.EqualFold(access, "Enabled"), strings.EqualFold(action, "Deny")
}

// ErrTooLarge says that a request body is over the limit of its operation.
var ErrTooLarge = errors.New("the request body is too large")

// Body reads the whole body of a request, which has at most limit bytes.
func Body(r *http.Request, limit int64) ([]byte, error) {
	if r.ContentLength > limit {
		return nil, ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		return nil, ErrTooLarge
	}
	return data, err
}

// maxDepth is far above the nesting of every message that is read here.
const maxDepth = 32

var errObject = errors.New("the body must be one JSON object without unknown or repeated members")

// Object reads data as exactly one JSON object into target. It refuses unknown
// and repeated members and values after the object. The standard decoder takes
// a name in any letter case, so two spellings of one name are a repetition too.
// Only directly below a member tags, whose names are data, the letter case counts.
// The error never holds a part of the data.
func Object(data []byte, target any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if token, err := d.Token(); !utf8.Valid(data) || err != nil || token != json.Delim('{') || members(d, '{', false, 1) != nil {
		return errObject
	}
	if _, err := d.Token(); err != io.EOF {
		return errObject
	}
	d = json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if d.Decode(target) != nil {
		return errObject
	}
	return nil
}

// fold is the same for all letters that encoding/json takes for one another in a
// name. For most letters that is their upper case, and for the long s an S.
func fold(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
}

// members reads the rest of the object or array whose opening token was read.
func members(d *json.Decoder, open json.Delim, data bool, depth int) error {
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		name := ""
		if err == nil && open == '{' {
			if name, _ = token.(string); !data {
				name = strings.Map(fold, name)
			}
			if seen[name] {
				return errObject
			}
			seen[name] = true
			token, err = d.Token()
		}
		if inner, nested := token.(json.Delim); err == nil && nested {
			if depth == maxDepth {
				return errObject
			}
			err = members(d, inner, name == "TAGS", depth+1)
		}
		if err != nil {
			return err
		}
	}
	_, err := d.Token()
	return err
}

// Operation describes one operation of a data plane. The names in braces of
// the path and the names of the query are those of the official specification.
type Operation struct {
	ID, Method, Path string
	Query            []string
	// Headers are the headers that every request needs, with an example.
	Headers map[string]string
	// Body is an example of the request body in the media type Media, which is
	// application/json when it is not set.
	Body  any
	Media string
}

var braces = regexp.MustCompile(`\{([^{}]+)\}`)

// Reference describes the operations as an OpenAPI document below base.
func Reference(title, version, base, about string, operations []Operation) map[string]any {
	paths := map[string]map[string]any{}
	for _, o := range operations {
		parameters := []any{}
		for _, name := range braces.FindAllStringSubmatch(o.Path, -1) {
			parameters = append(parameters, map[string]any{"name": name[1], "in": "path", "required": true, "schema": map[string]any{"type": "string"}})
		}
		for _, name := range o.Query {
			parameters = append(parameters, map[string]any{"name": name, "in": "query", "schema": map[string]any{"type": "string"}})
		}
		for name, example := range o.Headers {
			parameters = append(parameters, map[string]any{"name": name, "in": "header", "required": true, "schema": map[string]any{"type": "string", "default": example}})
		}
		operation := map[string]any{"operationId": o.ID, "summary": o.ID, "parameters": parameters,
			"responses": map[string]any{"default": map[string]any{"description": "The response of the simulator."}}}
		if o.Body != nil {
			media := o.Media
			if media == "" {
				media = "application/json"
			}
			operation["requestBody"] = map[string]any{"content": map[string]any{media: map[string]any{"example": o.Body}}}
		}
		if paths[o.Path] == nil {
			paths[o.Path] = map[string]any{}
		}
		paths[o.Path][strings.ToLower(o.Method)] = operation
	}
	return map[string]any{"openapi": "3.1.0", "info": map[string]any{"title": title, "version": version, "description": about},
		"servers": []any{map[string]any{"url": base}}, "paths": paths}
}
