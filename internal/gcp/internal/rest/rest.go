// Package rest is the entry of the Google APIs whose resources live under
// projects/{project}. It decides who may call, which methods exist, which query
// parameters and IDs they take and how large a body may be. A service sees a
// request only after that, so none can forget one of these checks.
package rest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// Error is a refusal in the form of google.rpc.Status.
type Error struct {
	Code            int
	Status, Message string
	Details         []any
}

func (e *Error) Error() string { return e.Message }

func Invalid(format string, args ...any) error {
	return &Error{Code: 400, Status: "INVALID_ARGUMENT", Message: fmt.Sprintf(format, args...)}
}

func FailedPrecondition(format string, args ...any) error {
	return &Error{Code: 400, Status: "FAILED_PRECONDITION", Message: fmt.Sprintf(format, args...)}
}

func NotFound(format string, args ...any) error {
	return &Error{Code: 404, Status: "NOT_FOUND", Message: fmt.Sprintf(format, args...)}
}

func Exists(format string, args ...any) error {
	return &Error{Code: 409, Status: "ALREADY_EXISTS", Message: fmt.Sprintf(format, args...)}
}

func Exhausted(format string, args ...any) error {
	return &Error{Code: 429, Status: "RESOURCE_EXHAUSTED", Message: fmt.Sprintf(format, args...)}
}

// Config is host composition; no request selects the project or its owner.
type Config struct {
	Project, Owner string
	Locations      []string // of an API with locations
	Subject        func(context.Context) (string, bool)
	Now            func() time.Time
}

// Method is a served method.
type Method struct {
	ID         string   // as in the discovery document, without the name of the API
	Permission string   // the first IAM permission that it requires
	Query      []string // the query parameters that it reads
	Body       int64    // the most bytes of a body, 0 for a method without one
	Serve      func(*Request) (any, error)
}

// API serves the methods of one API.
type API struct {
	Name, Prefix string // Prefix is the provider-relative path up to "projects/"
	Config       Config
	// Methods has the HTTP method and the path after the project as its key,
	// with a star for every ID: "POST topics/*:publish".
	Methods map[string]Method
	// Unserved says why, for the methods that a caller is most likely to try.
	Unserved map[string]string
	// ValidID checks an ID of a collection in the path. Locations are checked here.
	ValidID func(collection, id string) bool
}

// Check reports an API that is not completely composed, before it serves.
func (a *API) Check() error {
	if a.Config.Project == "" || a.Config.Owner == "" || a.Config.Subject == nil || a.Config.Now == nil || a.ValidID == nil {
		return errors.New(a.Name + " requires a project, owner, authenticated subject, clock and rule for IDs")
	}
	for key, m := range a.Methods {
		if m.ID == "" || m.Permission == "" || m.Serve == nil || strings.Contains(key, "locations") && len(a.Config.Locations) == 0 {
			return errors.New(a.Name + " method " + key + " is not complete")
		}
	}
	return nil
}

// IDs lists the served methods.
func (a *API) IDs() []string {
	ids := []string{}
	for m := range maps.Values(a.Methods) {
		ids = append(ids, m.ID)
	}
	slices.Sort(ids)
	return ids
}

// Request is an authorized request to a served method.
type Request struct {
	Context context.Context
	IDs     []string // of the path after the project
	Query   url.Values
	Body    []byte
	Now     time.Time
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply, err := a.handle(w, r)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	if err != nil {
		var refusal *Error
		if !errors.As(err, &refusal) {
			if r.Context().Err() == nil {
				slog.Error("A Google Cloud request failed", "service", a.Name, "error", err)
			}
			refusal = &Error{Code: 500, Status: "INTERNAL", Message: "The local " + a.Name + " operation did not complete."}
		}
		body := map[string]any{"code": refusal.Code, "status": refusal.Status, "message": refusal.Message}
		if refusal.Details != nil {
			body["details"] = refusal.Details
		}
		w.WriteHeader(refusal.Code)
		reply = map[string]any{"error": body}
	}
	_ = json.NewEncoder(w).Encode(reply)
}

// maxSegments is more than any served path has after the project.
const maxSegments = 9

func (a *API) handle(w http.ResponseWriter, r *http.Request) (any, error) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), a.Prefix), "/")
	key, project, verb := r.Method, "", ""
	collections, q := []string{}, &Request{Context: r.Context(), Now: a.Config.Now()}
	if len(parts) > 2 && len(parts) <= maxSegments+2 && parts[0] == "projects" {
		project = parts[1]
		last := len(parts) - 1
		parts[last], verb, _ = strings.Cut(parts[last], ":")
		for i, part := range parts[2:] {
			if i%2 == 0 {
				collections = append(collections, part)
				key += map[bool]string{true: " ", false: "/"}[i == 0] + part
				continue
			}
			id, err := url.PathUnescape(part)
			if err != nil {
				return nil, Invalid("Invalid path.")
			}
			q.IDs, key = append(q.IDs, id), key+"/*"
		}
		if verb != "" {
			key += ":" + verb
		}
	}
	m, served := a.Methods[key]
	subject, ok := a.Config.Subject(r.Context())
	if !ok || subject != a.Config.Owner || project != "" && project != a.Config.Project {
		message := "The local project owner is required."
		if served {
			w.Header().Set("X-Simulator-GCP-Permission", m.Permission)
			message = "Permission " + m.Permission + " denied on the project: " + message
		}
		return nil, &Error{Code: 403, Status: "PERMISSION_DENIED", Message: message}
	}
	if !served {
		reason := a.Unserved[key]
		if reason == "" && slices.Contains([]string{"getIamPolicy", "setIamPolicy", "testIamPermissions"}, verb) {
			reason = "The simulator does not evaluate Google IAM. The owner of the local project may do everything, and no one else anything."
		}
		if reason == "" {
			reason = "The simulator does not serve this " + a.Name + " method."
		}
		return nil, &Error{Code: 501, Status: "UNIMPLEMENTED", Message: reason}
	}
	for i, id := range q.IDs {
		if collections[i] == "locations" {
			if !slices.Contains(a.Config.Locations, id) {
				return nil, Invalid("The simulator serves %s only in %s.", a.Name, strings.Join(a.Config.Locations, ", "))
			}
		} else if !a.ValidID(collections[i], id) {
			return nil, Invalid("The ID of the %s in the path is not valid.", strings.TrimSuffix(collections[i], "s"))
		}
	}
	var err error
	if q.Query, err = readQuery(r, m.Query); err != nil {
		return nil, err
	}
	if q.Body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, max(m.Body, 1))); err != nil {
		return nil, Invalid("The request body is larger than the limit of this method, %d bytes, or could not be read.", m.Body)
	}
	if q.Body = bytes.TrimSpace(q.Body); m.Body == 0 && len(q.Body) > 0 {
		return nil, Invalid("The request body must be empty.")
	}
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); len(q.Body) > 0 && (err != nil || kind != "application/json") {
		return nil, Invalid("The request body must be application/json.")
	}
	return m.Serve(q)
}

func readQuery(r *http.Request, known []string) (url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, Invalid("Malformed query parameters.")
	}
	for name, given := range values {
		// The generated Python clients send $alt. They read the names of enum values as well as their numbers.
		common := name == "prettyPrint" || (name == "alt" || name == "$alt") && (given[0] == "json" || given[0] == "json;enum-encoding=int")
		if !common && !slices.Contains(known, name) {
			return nil, Invalid("Query parameter %.64q is not supported by this method of the simulator.", name)
		}
		if len(given) != 1 {
			return nil, Invalid("Query parameter %s must appear once.", name)
		}
	}
	return values, nil
}

// Decode reads the body, a message of the API with this name, into target, a
// pointer to a struct. An empty body is an empty message. why completes the
// refusal of a member that the struct does not have.
func (q *Request) Decode(name, why string, target any) error {
	raw := q.Body
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	err := jsonwire.ShapeOf(reflect.TypeOf(target).Elem()).Decode(raw, name, why, target)
	var refusal jsonwire.Refusal
	if errors.As(err, &refusal) {
		return Invalid("%s", string(refusal))
	}
	return err
}

// Page returns the part of all that the request asks for, and the token of the
// next page. all is sorted by key. A token holds the name of the list and the
// key of the last item. The reader is the owner, so a changed token shows
// nothing new.
func Page[T any](q *Request, list string, most int, all []T, key func(T) string) ([]T, string, error) {
	size := most
	if text := q.Query.Get("pageSize"); text != "" {
		n, err := strconv.ParseInt(text, 10, 32)
		if err != nil || n < 0 {
			return nil, "", Invalid("pageSize must be a whole number that is not negative.")
		}
		if n > 0 {
			size = min(int(n), most)
		}
	}
	if text := q.Query.Get("pageToken"); text != "" {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		last, same := strings.CutPrefix(string(raw), list+"\n")
		if err != nil || !same {
			return nil, "", Invalid("The page token is not one of this list.")
		}
		// The item of the token may be gone: skip all that is not after it.
		from, found := slices.BinarySearchFunc(all, last, func(item T, last string) int { return strings.Compare(key(item), last) })
		if found {
			from++
		}
		all = all[from:]
	}
	if len(all) <= size {
		return all, "", nil
	}
	return all[:size], base64.RawURLEncoding.EncodeToString([]byte(list + "\n" + key(all[size-1]))), nil
}

// List is the reply of a list method.
func List[T any](q *Request, member string, most int, all []T, key func(T) string) (any, error) {
	items, next, err := Page(q, member, most, all, key)
	reply := map[string]any{}
	if len(items) > 0 {
		reply[member] = items
	}
	if next != "" {
		reply["nextPageToken"] = next
	}
	return reply, err
}
