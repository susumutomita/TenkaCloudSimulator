// Package vmwarecloud serves a part of the VMware Cloud on AWS API: the
// organization, its connected AWS account, SDDCs with their clusters and hosts,
// and tasks. All of it is configuration. Nothing here runs vSphere, so an SDDC
// is FAILED and never READY. docs/vmware-cloud-on-aws.md lists every choice.
package vmwarecloud

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// ProviderName is the name of the provider below provider.Prefix.
const ProviderName = "vmware-cloud"

// The official client sends an API token of the Cloud Services Platform to
// TokenPath as refresh_token and gets an access token, which it then sends in
// TokenHeader. The host serves the exchange, because it knows the local tokens.
const (
	TokenPath   = "/csp/gateway/am/api/auth/api-tokens/authorize"
	TokenHeader = "csp-auth-token"
)

// Subnet is a subnet of the connected AWS account.
type Subnet struct{ ID, Name, CIDR, Zone, ZoneID, VPC, VPCCIDR string }

// Config binds the organization to the exercise identity that owns it.
type Config struct {
	Owner   string
	Subject func(context.Context) (string, bool)
	// Subnets reads the subnets of an AWS Region in the transaction of the request.
	Subnets func(ctx context.Context, tx *sql.Tx, region string) ([]Subnet, error)
	Now     func() time.Time
}

// ValidOwner reports whether an owner is an identity of this simulator.
func ValidOwner(owner string) bool {
	return len(owner) > 0 && len(owner) <= 64 && !strings.ContainsFunc(owner, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
	})
}

type Provider struct {
	db  *sql.DB
	cfg Config
	org organization
}

// New borrows db and never closes it.
func New(db *sql.DB, cfg Config) (*Provider, error) {
	if db == nil || !ValidOwner(cfg.Owner) || cfg.Subject == nil || cfg.Subnets == nil {
		return nil, errors.New("VMware Cloud on AWS needs a database, an owner of 1–64 ASCII letters, digits, underscores or hyphens, an authenticated subject and the subnets of the AWS account")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	org, err := openStore(db, stamp(cfg.Now()))
	return &Provider{db: db, cfg: cfg, org: org}, err
}

// Organization is the identifier of the only organization.
func (p *Provider) Organization() string { return p.org.ID }

// fault is a refusal with the error body of the API.
type fault struct {
	status        int
	code, message string
}

func (f *fault) Error() string { return f.message }

func invalid(format string, values ...any) error {
	return &fault{http.StatusBadRequest, "INVALID_REQUEST", fmt.Sprintf(format, values...)}
}

func missing(kind, id string) error {
	return &fault{http.StatusNotFound, "NOT_FOUND", "There is no " + kind + " " + id + "."}
}

func reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// Refuse writes an error as the API does.
func Refuse(w http.ResponseWriter, path string, status int, code, message string) {
	reply(w, status, map[string]any{"status": status, "path": path, "retryable": false, "error_code": code, "error_messages": []string{message}})
}

// Unauthenticated answers a request below the provider that has no valid token.
func Unauthenticated(w http.ResponseWriter, path string) {
	Refuse(w, path, http.StatusUnauthorized, "UNAUTHENTICATED", "A valid access token of this simulator is required.")
}

// RefuseToken answers a token exchange that failed. The simulator chose the
// text; the official client shows it as it is.
func RefuseToken(w http.ResponseWriter, status int, code, message string) {
	reply(w, status, map[string]any{"statusCode": status, "message": code + ": " + message})
}

// IssueToken answers a token exchange.
func IssueToken(w http.ResponseWriter, token string, lifetime time.Duration) {
	reply(w, http.StatusOK, map[string]any{"access_token": token, "token_type": "bearer", "expires_in": int(lifetime.Seconds())})
}

// call is one admitted request with its transaction.
type call struct {
	context.Context
	*Provider
	tx          *sql.Tx
	now         string
	subject     string
	path        map[string]string
	query, body map[string]any
}

func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, answer, err := p.answer(r)
	if err == nil {
		reply(w, status, answer)
		return
	}
	refusal := &fault{http.StatusInternalServerError, "INTERNAL_ERROR", "The simulator could not finish the request."}
	if !errors.As(err, &refusal) {
		slog.Error("VMware Cloud on AWS request failed", "error", err)
	}
	Refuse(w, r.URL.Path, refusal.status, refusal.code, refusal.message)
}

// answer asks who calls before anything else, so that nobody but the owner
// learns what the organization has.
func (p *Provider) answer(r *http.Request) (int, any, error) {
	subject, ok := p.cfg.Subject(r.Context())
	if !ok || subject == "" {
		return 0, nil, &fault{http.StatusUnauthorized, "UNAUTHENTICATED", "A valid access token of this simulator is required."}
	}
	segments := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for i := range segments {
		var err error
		if segments[i], err = url.PathUnescape(segments[i]); err != nil {
			return 0, nil, invalid("The path is not valid.")
		}
	}
	o, values, err := find(r.Method, segments)
	if subject != p.cfg.Owner {
		if o != nil && o.Name == "Orgs.List" {
			return http.StatusOK, []any{}, nil
		}
		return 0, nil, &fault{http.StatusForbidden, "FORBIDDEN", "The identity is not a member of the organization."}
	}
	if err != nil {
		return 0, nil, err
	}
	if org, named := values["org"]; named && org != p.org.ID {
		if o.Name == "Orgs.Get" {
			return 0, nil, missing("organization", "with this identifier")
		}
		return 0, nil, &fault{http.StatusForbidden, "FORBIDDEN", "The identity is not a member of the organization."}
	}
	c := &call{Context: r.Context(), Provider: p, now: stamp(p.cfg.Now()), subject: subject, path: values}
	if c.query, err = readQuery(o.Query, r.URL.RawQuery); err != nil {
		return 0, nil, err
	}
	if c.body, err = readBody(o.Body, r.Body); err != nil {
		return 0, nil, err
	}
	if c.tx, err = p.db.BeginTx(r.Context(), nil); err != nil {
		return 0, nil, err
	}
	defer func() { _ = c.tx.Rollback() }()
	answer, err := o.handle(c)
	if err == nil {
		err = c.tx.Commit()
	}
	return max(o.Status, http.StatusOK), answer, err
}

func readQuery(fields []Field, raw string) (map[string]any, error) {
	sent, err := url.ParseQuery(raw)
	if err != nil {
		return nil, invalid("The query is not valid.")
	}
	values := map[string]any{}
	for name, items := range sent {
		if len(items) != 1 {
			return nil, invalid("The query parameter %.64q is there more than once.", name)
		}
		values[name] = items[0]
		if i := slices.IndexFunc(fields, func(f Field) bool { return f.Name == name }); i >= 0 && items[0] != "" {
			switch fields[i].Type {
			case "integer":
				values[name] = json.Number(items[0])
			case "boolean":
				if items[0] == "true" || items[0] == "false" {
					values[name] = items[0] == "true"
				}
			}
		}
	}
	return check(fields, values, "The query parameter ")
}

const maxBody = 64 << 10

func readBody(fields []Field, body io.Reader) (map[string]any, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err != nil {
		return nil, invalid("The request body could not be read.")
	}
	if len(data) > maxBody {
		return nil, &fault{http.StatusRequestEntityTooLarge, "INVALID_REQUEST", "The request body is larger than 64 KiB."}
	}
	if len(fields) == 0 && len(bytes.TrimSpace(data)) == 0 {
		return nil, nil
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	value, err := readValue(d, 0)
	object, ok := value.(map[string]any)
	if _, end := d.Token(); err != nil || !ok || end != io.EOF || !utf8.Valid(data) {
		return nil, invalid("The request body must be one JSON object without repeated members.")
	}
	return check(fields, object, "The member ")
}

// readValue reads one JSON value and refuses repeated members.
func readValue(d *json.Decoder, depth int) (any, error) {
	token, err := d.Token()
	open, nested := token.(json.Delim)
	if err != nil || !nested {
		return token, err
	}
	if depth == 8 {
		return nil, errors.New("nested too deeply")
	}
	object, list := map[string]any{}, []any{}
	for d.More() {
		name := ""
		if open == '{' {
			if token, err = d.Token(); err != nil {
				return nil, err
			}
			name, _ = token.(string)
			if _, repeated := object[name]; repeated {
				return nil, errors.New("repeated member")
			}
		}
		value, err := readValue(d, depth+1)
		if err != nil {
			return nil, err
		}
		if open == '{' {
			object[name] = value
		} else {
			list = append(list, value)
		}
	}
	if _, err = d.Token(); err != nil {
		return nil, err
	}
	if open == '{' {
		return object, nil
	}
	return list, nil
}

// check holds the values of a request against their description. A null and an
// empty text say that a member is not there: official clients send both.
func check(fields []Field, values map[string]any, at string) (map[string]any, error) {
	for name := range values {
		if !slices.ContainsFunc(fields, func(f Field) bool { return f.Name == name }) {
			return nil, invalid("%s%.64q is not known.", at, name)
		}
	}
	checked := map[string]any{}
	for _, f := range fields {
		value := values[f.Name]
		if list, ok := value.([]any); value == nil || value == "" || ok && len(list) == 0 {
			if f.Required {
				return nil, invalid("%s%s is required.", at, f.Name)
			}
			continue
		}
		if f.Unserved {
			return nil, &fault{http.StatusNotImplemented, "NOT_SUPPORTED", at + f.Name + " is not served by TenkaCloud Simulator."}
		}
		var err error
		if checked[f.Name], err = f.value(value, at+f.Name); err != nil {
			return nil, err
		}
	}
	return checked, nil
}

func (f Field) value(value any, at string) (any, error) {
	if f.List {
		items, ok := value.([]any)
		if !ok || len(items) > maxHosts {
			return nil, invalid("%s must be a list of at most %d values.", at, maxHosts)
		}
		f.List = false
		for i, item := range items {
			var err error
			if items[i], err = f.value(item, at); err != nil {
				return nil, err
			}
		}
		return items, nil
	}
	switch f.Type {
	case "string":
		text, ok := value.(string)
		if !ok || text == "" || utf8.RuneCountInString(text) > 128 || strings.ContainsFunc(text, func(r rune) bool { return r < ' ' || r == 0x7f }) {
			return nil, invalid("%s must be a text of 1 to 128 characters.", at)
		}
		if len(f.Enum) > 0 && !slices.Contains(f.Enum, text) {
			return nil, invalid("%s must be one of %s.", at, strings.Join(f.Enum, ", "))
		}
		return text, nil
	case "integer":
		number, _ := value.(json.Number)
		n, err := number.Int64()
		if err != nil || n < 0 || n > math.MaxInt32 {
			return nil, invalid("%s must be a whole number.", at)
		}
		return int(n), nil
	case "boolean":
		if _, ok := value.(bool); !ok {
			return nil, invalid("%s must be true or false.", at)
		}
		return value, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, invalid("%s must be an object.", at)
	}
	return check(f.Fields, object, at+".")
}

// into copies checked values to a type with the same member names.
func into(values map[string]any, target any) error {
	data, err := json.Marshal(values)
	if err == nil {
		err = json.Unmarshal(data, target)
	}
	return err
}

// stamp is the time format of the official client.
func stamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
