// Package control holds what the Sakura control APIs that answer an "error"
// object share: who may call them, how a body is read, and how they refuse.
package control

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"reflect"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/iaas"
)

// MaxBody is the largest JSON body a control API reads.
const MaxBody = 64 << 10

// marker is the fixed public Basic value of the local provider. It selects the
// provider and authenticates nobody; the host token does.
var marker = "Basic " + base64.StdEncoding.EncodeToString([]byte("TCSIMSAKURA:dummy-local-only"))

type Detail struct {
	Domain       string `json:"domain"`
	Reason       string `json:"reason"`
	Message      string `json:"message"`
	LocationType string `json:"location_type"`
	Location     string `json:"location"`
}

// Failure is a refusal the caller reads. Any other error is answered 500
// without its text.
type Failure struct {
	Status  int
	Message string
	Details []Detail
}

func (f *Failure) Error() string { return f.Message }

// Refuse names the place of the request that is refused: its type (path_parameter,
// body, …) and name. Without a type the failure is about no single input.
func Refuse(status int, message, reason, locationType, location string) *Failure {
	f := &Failure{Status: status, Message: message}
	if locationType != "" {
		f.Details = []Detail{{Reason: reason, Message: message, LocationType: locationType, Location: location}}
	}
	return f
}

// API answers for one control API: Domain is written in its error details, and
// Trace adds the trace_id that only some of them have.
type API struct {
	Owner  string
	Domain string
	Trace  bool
}

// IsOwner reports whether the authenticated identity is the configured owner.
func IsOwner(r *http.Request, owner string) bool {
	actor, ok := provider.ActorFromContext(r.Context())
	return ok && owner != "" && actor.ExerciseIdentity == owner
}

// Admit reports whether the owner sent the request, and answers it if not.
func (a API) Admit(w http.ResponseWriter, r *http.Request) bool {
	if !IsOwner(r, a.Owner) {
		a.Fail(w, Refuse(http.StatusForbidden, "The request requires the configured local owner", "forbidden", "header", "Authorization"))
		return false
	}
	if values := r.Header.Values("Authorization"); len(values) != 1 || values[0] != marker {
		a.Fail(w, Refuse(http.StatusUnauthorized, "Login Required", "required", "header", "Authorization"))
		return false
	}
	return true
}

func (a API) Reply(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func (a API) Fail(w http.ResponseWriter, err error) {
	var f *Failure
	if !errors.As(err, &f) {
		slog.Error("sakura control operation failed", "error", err)
		f = &Failure{Status: http.StatusInternalServerError, Message: "The local operation failed"}
	}
	details := make([]Detail, len(f.Details))
	for i, d := range f.Details {
		d.Domain = a.Domain
		details[i] = d
	}
	body := map[string]any{"code": f.Status, "message": f.Message, "errors": details}
	if a.Trace {
		var id [16]byte
		_, _ = rand.Read(id[:])
		body["trace_id"] = hex.EncodeToString(id[:])
	}
	a.Reply(w, f.Status, map[string]any{"error": body})
}

// Decode reads exactly one JSON value of known fields, in the way of the Disk
// API. A field that is unknown, repeated or in another case is refused, so no
// setting is dropped without a word.
func Decode(w http.ResponseWriter, r *http.Request, value any) error {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBody))
	if err == nil {
		parsed, invalid := iaas.ParseJSON(body)
		if invalid == nil && parsed != nil && known(parsed, reflect.TypeOf(value)) && json.Unmarshal(body, value) == nil {
			return nil
		}
	}
	if tooLarge := new(http.MaxBytesError); errors.As(err, &tooLarge) {
		return Refuse(http.StatusRequestEntityTooLarge, "The request body is larger than 64 KiB", "too_large", "body", "")
	}
	return Refuse(http.StatusBadRequest, "The request body is not one JSON value with supported fields", "invalid", "body", "")
}

// known reports whether t has every member of v by its exact name. The standard
// decoder would also take PORT for port.
func known(v any, t reflect.Type) bool {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch v := v.(type) {
	case map[string]any:
		if t.Kind() != reflect.Struct {
			return false
		}
		fields := map[string]reflect.Type{}
		for _, f := range reflect.VisibleFields(t) {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			fields[name] = f.Type
		}
		for name, member := range v {
			if of := fields[name]; name == "" || of == nil || !known(member, of) {
				return false
			}
		}
	case []any:
		return t.Kind() == reflect.Slice && !slices.ContainsFunc(v, func(item any) bool { return !known(item, t.Elem()) })
	}
	return true
}

// None is the input of an operation without a body.
type None struct{}

// OptionalBody marks an input whose body may be left out.
type OptionalBody struct{}

func (OptionalBody) mayBeEmpty() {}

func noBody(w http.ResponseWriter, r *http.Request) error {
	var one [1]byte
	if n, err := http.MaxBytesReader(w, r.Body, 1).Read(one[:]); n != 0 || err != io.EOF {
		return Refuse(http.StatusBadRequest, "The operation takes no request body", "invalid", "body", "")
	}
	return nil
}

// OneRow is the refusal if the write touched no row; a failed write stays a
// failure.
func OneRow(result sql.Result, err, refusal error) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 0 {
		return err
	}
	return refusal
}

// Change commits what f wrote, or nothing if f fails.
func Change(ctx context.Context, db *sql.DB, f func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Handle reads the whole input before it opens the transaction in which f runs,
// and answers a result only once that is committed.
func Handle[In any](a API, w http.ResponseWriter, r *http.Request, db *sql.DB, status int, f func(*sql.Tx, In) (any, error)) {
	var in In
	var out any
	var err error
	_, none := any(in).(None)
	_, optional := any(in).(interface{ mayBeEmpty() })
	if none || optional && r.ContentLength == 0 {
		err = noBody(w, r)
	} else {
		err = Decode(w, r, &in)
	}
	if err == nil {
		err = Change(r.Context(), db, func(tx *sql.Tx) (err error) {
			out, err = f(tx, in)
			return err
		})
	}
	switch {
	case err != nil:
		a.Fail(w, err)
	case status == http.StatusNoContent:
		w.WriteHeader(status)
	default:
		a.Reply(w, status, out)
	}
}

// statusOnly learns whether a mux refuses the path or only the method.
type statusOnly struct {
	header http.Header
	status int
}

func (s *statusOnly) Header() http.Header         { return s.header }
func (s *statusOnly) Write(p []byte) (int, error) { return len(p), nil }
func (s *statusOnly) WriteHeader(status int)      { s.status = status }

// Below is the request as an API under prefix sees it. The registry keeps the
// escaped path beside the decoded one, so both lose the prefix.
func Below(r *http.Request, prefix string) *http.Request {
	inner := r.Clone(r.Context())
	inner.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
	inner.URL.RawPath = strings.TrimPrefix(r.URL.EscapedPath(), prefix)
	return inner
}

// Serve routes by the literal path: an escaped or unclean one is another
// resource, not another way to write the same.
func (a API) Serve(mux *http.ServeMux, w http.ResponseWriter, r *http.Request) {
	refused := statusOnly{http.Header{}, http.StatusNotFound}
	if r.URL.EscapedPath() == r.URL.Path && path.Clean(r.URL.Path) == r.URL.Path {
		handler, pattern := mux.Handler(r)
		if pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		handler.ServeHTTP(&refused, r)
	}
	if allow := refused.header.Get("Allow"); allow != "" {
		w.Header().Set("Allow", allow)
	}
	a.Fail(w, Refuse(refused.status, http.StatusText(refused.status), "", "", ""))
}
