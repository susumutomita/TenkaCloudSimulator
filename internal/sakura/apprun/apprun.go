// Package apprun serves the control API of Sakura AppRun (shared) from local
// SQLite rows. It keeps applications, versions, traffic and packet filters as
// configuration. No container runs and no public URL answers, and every status
// says so.
package apprun

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/control"
)

// Path is the literal prefix of the API.
const Path = "/cloud/api/apprun/1.0/apprun/api/"

const (
	maxApplications = 5
	maxVersions     = 5

	// Of the documented states only this one is true of an application that no
	// one started. Deploying would keep a client waiting for ever.
	status        = "UnHealthy"
	statusMessage = "The simulator saves this configuration and runs no container"
)

var schema = []string{
	`CREATE TABLE IF NOT EXISTS sakura_apprun_user(singleton INTEGER PRIMARY KEY CHECK(singleton=1))`,
	`CREATE TABLE IF NOT EXISTS sakura_apprun_applications(id TEXT PRIMARY KEY, resource_id TEXT NOT NULL UNIQUE, name TEXT NOT NULL UNIQUE, created TEXT NOT NULL, traffic TEXT NOT NULL, filter TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS sakura_apprun_versions(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, application TEXT NOT NULL REFERENCES sakura_apprun_applications(id) ON DELETE CASCADE, name TEXT NOT NULL, created TEXT NOT NULL, configuration TEXT NOT NULL)`,
}

type Handler struct {
	db  *sql.DB
	api control.API
	mux *http.ServeMux
	now func() time.Time
}

// New borrows db, whose owner scope the caller has already bound.
func New(db *sql.DB, owner string) (*Handler, error) {
	for _, statement := range schema {
		if _, err := db.Exec(statement); err != nil {
			return nil, err
		}
	}
	h := &Handler{db: db, api: control.API{Owner: owner, Domain: "apprun"}, now: time.Now}
	h.mux = h.routes()
	return h, nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	inner := r.Clone(r.Context())
	inner.URL.Path = strings.TrimPrefix(r.URL.Path, strings.TrimSuffix(Path, "/"))
	if h.api.Admit(w, inner) {
		h.api.Serve(h.mux, w, inner)
	}
}

type call struct {
	*http.Request
	tx *sql.Tx
}

type none = control.None

func (h *Handler) mustHaveUser(c call) error {
	var one int
	err := c.tx.QueryRowContext(c.Context(), "SELECT 1 FROM sakura_apprun_user").Scan(&one)
	if err == sql.ErrNoRows {
		err = control.Refuse(http.StatusForbidden, "Create the AppRun user first", "forbidden", "header", "Authorization")
	}
	return err
}

// route answers the result of f. Every operation but those of the user needs the
// user first, and only the lists read a query.
func route[In any](h *Handler, mux *http.ServeMux, pattern string, status int, f func(call, In) (any, error)) {
	_, path, _ := strings.Cut(pattern, " ")
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		lists := path == "/applications" || strings.HasSuffix(path, "/versions")
		if r.URL.RawQuery != "" && !(lists && r.Method == http.MethodGet) {
			h.api.Fail(w, control.Refuse(http.StatusBadRequest, "The operation takes no query parameter", "invalid", "query", ""))
			return
		}
		control.Handle(h.api, w, r, h.db, status, func(tx *sql.Tx, in In) (any, error) {
			c := call{r, tx}
			if path != "/user" {
				if err := h.mustHaveUser(c); err != nil {
					return nil, err
				}
			}
			return f(c, in)
		})
	})
}

func (h *Handler) routes() *http.ServeMux {
	mux := http.NewServeMux()
	limits := map[string]any{"limit": map[string]any{"application_count": maxApplications}}
	route(h, mux, "GET /user", 200, func(c call, _ none) (any, error) {
		if h.mustHaveUser(c) != nil {
			return nil, control.Refuse(http.StatusNotFound, "The user does not exist", "not_found", "parameter", "user")
		}
		return limits, nil
	})
	route(h, mux, "POST /user", 201, func(c call, _ none) (any, error) {
		result, err := c.tx.ExecContext(c.Context(), "INSERT INTO sakura_apprun_user VALUES(1) ON CONFLICT DO NOTHING")
		if err != nil {
			return nil, err
		}
		if n, err := result.RowsAffected(); err != nil || n == 0 {
			return nil, control.Refuse(http.StatusConflict, "The user already exists", "already_exists", "parameter", "user")
		}
		return limits, nil
	})

	route(h, mux, "GET /applications", 200, h.listApplications)
	route(h, mux, "POST /applications", 201, h.createApplication)
	route(h, mux, "GET /applications/{id}", 200, func(c call, _ none) (any, error) {
		a, err := readApplication(c)
		if err != nil {
			return nil, err
		}
		return a.detail("created_at", a.created), nil
	})
	route(h, mux, "PATCH /applications/{id}", 200, h.patchApplication)
	route(h, mux, "DELETE /applications/{id}", 204, func(c call, _ none) (any, error) {
		a, err := readApplication(c)
		if err != nil {
			return nil, err
		}
		return nil, c.exec("DELETE FROM sakura_apprun_applications WHERE id=?", a.id)
	})
	route(h, mux, "GET /applications/{id}/status", 200, func(c call, _ none) (any, error) {
		_, err := readApplication(c)
		return map[string]string{"status": status, "message": statusMessage}, err
	})

	route(h, mux, "GET /applications/{id}/traffics", 200, func(c call, _ none) (any, error) {
		a, err := readApplication(c)
		if err != nil {
			return nil, err
		}
		return a.traffics(), nil
	})
	route(h, mux, "PUT /applications/{id}/traffics", 200, func(c call, in []targetInput) (any, error) {
		a, err := readApplication(c)
		if err != nil {
			return nil, err
		}
		if a.traffic, err = readTargets(in, a.versions); err != nil {
			return nil, err
		}
		return a.traffics(), a.saveTraffic(c)
	})

	route(h, mux, "GET /applications/{id}/versions", 200, func(c call, _ none) (any, error) {
		a, err := readApplication(c)
		if err != nil {
			return nil, err
		}
		return list(c.URL.Query(), a.versions, func(v version) (string, string) { return v.Name, v.Created }, func(v version) any { return v })
	})
	route(h, mux, "GET /applications/{id}/versions/{version}", 200, func(c call, _ none) (any, error) {
		a, i, err := readVersion(c)
		if err != nil {
			return nil, err
		}
		v := a.versions[i]
		return struct {
			version
			configuration
		}{v, v.configuration}, nil
	})
	route(h, mux, "DELETE /applications/{id}/versions/{version}", 204, h.deleteVersion)
	route(h, mux, "GET /applications/{id}/versions/{version}/status", 200, func(c call, _ none) (any, error) {
		_, _, err := readVersion(c)
		return map[string]string{"status": status, "message": statusMessage}, err
	})

	route(h, mux, "GET /applications/{id}/packet_filter", 200, func(c call, _ none) (any, error) {
		a, err := readApplication(c)
		return a.filter, err
	})
	route(h, mux, "PATCH /applications/{id}/packet_filter", 200, func(c call, in filterInput) (any, error) {
		a, err := readApplication(c)
		if err != nil {
			return nil, err
		}
		if a.filter, err = in.apply(a.filter); err != nil {
			return nil, err
		}
		text, _ := json.Marshal(a.filter)
		return a.filter, c.exec("UPDATE sakura_apprun_applications SET filter=? WHERE id=?", string(text), a.id)
	})
	return mux
}

func (c call) exec(statement string, args ...any) error {
	_, err := c.tx.ExecContext(c.Context(), statement, args...)
	return err
}

type application struct {
	id, resource, name, created string
	traffic                     []target
	filter                      packetFilter
	versions                    []version // oldest first, never empty
}

type version struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Created string `json:"created_at"`

	configuration configuration
}

func (a application) latest() version { return a.versions[len(a.versions)-1] }

func readApplication(c call) (application, error) {
	return findApplication(c.Context(), c.tx, c.PathValue("id"))
}

func findApplication(ctx context.Context, tx *sql.Tx, id string) (application, error) {
	a := application{id: id}
	var traffic, filter []byte
	err := tx.QueryRowContext(ctx, "SELECT resource_id,name,created,traffic,filter FROM sakura_apprun_applications WHERE id=?", id).Scan(&a.resource, &a.name, &a.created, &traffic, &filter)
	if err == sql.ErrNoRows {
		return a, control.Refuse(http.StatusNotFound, "The application was not found", "not_found", "parameter", "id")
	}
	if err == nil {
		err = json.Unmarshal(traffic, &a.traffic)
	}
	if err == nil {
		err = json.Unmarshal(filter, &a.filter)
	}
	if err != nil {
		return a, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id,name,created,configuration FROM sakura_apprun_versions WHERE application=? ORDER BY seq", id)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		v := version{Status: status}
		var text []byte
		if err = rows.Scan(&v.ID, &v.Name, &v.Created, &text); err != nil {
			return a, err
		}
		if err = json.Unmarshal(text, &v.configuration); err != nil {
			return a, err
		}
		a.versions = append(a.versions, v)
	}
	return a, rows.Err()
}

// readVersion returns the application of the path and the index of its version.
func readVersion(c call) (application, int, error) {
	a, err := readApplication(c)
	if err != nil {
		return a, 0, err
	}
	i := slices.IndexFunc(a.versions, func(v version) bool { return v.ID == c.PathValue("version") })
	if i < 0 {
		err = control.Refuse(http.StatusNotFound, "The version was not found", "not_found", "parameter", "version_id")
	}
	return a, i, err
}

// detail is the answer about one application. The public URL is empty, because
// nothing would answer at one.
func (a application) detail(stamp, at string) any {
	answer := struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		configuration
		Status   string `json:"status"`
		URL      string `json:"public_url"`
		Resource string `json:"resource_id"`
		Created  string `json:"created_at,omitempty"`
		Updated  string `json:"updated_at,omitempty"`
	}{ID: a.id, Name: a.name, configuration: a.latest().configuration, Status: status, Resource: a.resource}
	if stamp == "created_at" {
		answer.Created = at
	} else {
		answer.Updated = at
	}
	return answer
}

// traffics names the version that gets each share now.
func (a application) traffics() any {
	data := make([]map[string]any, len(a.traffic))
	for i, t := range a.traffic {
		name := t.Version
		if name == "" {
			name = a.latest().Name
		}
		data[i] = map[string]any{"version_name": name, "is_latest_version": t.Version == "", "percent": t.Percent}
	}
	return map[string]any{"meta": nil, "data": data}
}

func (a application) saveTraffic(c call) error {
	text, _ := json.Marshal(a.traffic)
	return c.exec("UPDATE sakura_apprun_applications SET traffic=? WHERE id=?", string(text), a.id)
}

// names reports whether a share of the traffic is pinned to the version.
func (a application) names(v version) bool {
	return slices.ContainsFunc(a.traffic, func(t target) bool { return t.Version == v.Name })
}

type createInput struct {
	Name string `json:"name"`
	settings
}

type patchInput struct {
	settings
	AllTraffic *bool `json:"all_traffic_available"`
}

func (h *Handler) createApplication(c call, in createInput) (any, error) {
	for name, given := range map[string]bool{"timeout_seconds": in.Timeout != nil, "port": in.Port != nil, "min_scale": in.MinScale != nil, "max_scale": in.MaxScale != nil, "components": in.Components != nil} {
		if !given {
			return nil, invalid(name, "timeout_seconds, port, min_scale, max_scale and components are required")
		}
	}
	if !length(in.Name, 1, 255) {
		return nil, invalid("name", "The name must have 1 to 255 characters")
	}
	next, _, err := in.apply(configuration{Concurrency: 100})
	if err != nil {
		return nil, err
	}
	for _, component := range *in.Components {
		if component.Source.Registry.Action != nil {
			return nil, invalid("components.deploy_source.container_registry.action", "action belongs to a change of an application")
		}
	}
	var used, held int
	if err = c.tx.QueryRowContext(c.Context(), "SELECT count(*) FILTER (WHERE name=?),count(*) FROM sakura_apprun_applications", in.Name).Scan(&used, &held); err != nil {
		return nil, err
	}
	switch {
	case used != 0:
		return nil, control.Refuse(http.StatusConflict, "An application of the name exists", "already_exists", "body", "name")
	case held >= maxApplications:
		return nil, control.Refuse(http.StatusConflict, "The number of applications reached its limit", "quota_exceeded", "body", "name")
	}
	resource, _ := rand.Int(rand.Reader, big.NewInt(900_000_000_000))
	a := application{id: h.newID(), name: in.Name, created: h.stamp(), resource: resource.Add(resource, big.NewInt(100_000_000_000)).String()}
	if err = c.exec(`INSERT INTO sakura_apprun_applications VALUES(?,?,?,?,'[{"percent":100}]','{"is_enabled":false,"settings":[]}')`, a.id, a.resource, a.name, a.created); err != nil {
		return nil, err
	}
	if err = h.addVersion(c, &a, next); err != nil {
		return nil, err
	}
	return a.detail("created_at", a.created), nil
}

func (h *Handler) patchApplication(c call, in patchInput) (any, error) {
	a, err := readApplication(c)
	if err != nil {
		return nil, err
	}
	latest := a.latest().configuration
	next, replaced, err := in.apply(latest)
	if err != nil {
		return nil, err
	}
	// The same configuration makes no new version.
	if replaced || !reflect.DeepEqual(next, latest) {
		if err = h.addVersion(c, &a, next); err != nil {
			return nil, err
		}
	}
	if in.AllTraffic != nil && *in.AllTraffic {
		a.traffic = []target{{Percent: 100}}
		if err = a.saveTraffic(c); err != nil {
			return nil, err
		}
	}
	return a.detail("updated_at", h.stamp()), nil
}

// addVersion saves the configuration as the latest version. If the application
// has all its versions, the oldest one that no traffic is pinned to goes; the
// limits leave one, since the traffic has fewer targets than there are versions.
func (h *Handler) addVersion(c call, a *application, next configuration) error {
	if len(a.versions) >= maxVersions {
		i := slices.IndexFunc(a.versions, func(v version) bool { return !a.names(v) })
		if err := c.exec("DELETE FROM sakura_apprun_versions WHERE id=?", a.versions[i].ID); err != nil {
			return err
		}
		a.versions = slices.Delete(a.versions, i, i+1)
	}
	v := version{ID: h.newID(), Status: status, Created: h.stamp(), configuration: next}
	v.Name = a.name + "-" + v.ID + "-" + strconv.FormatInt(h.now().Unix(), 10)
	a.versions = append(a.versions, v)
	text, err := json.Marshal(next)
	if err != nil {
		return err
	}
	return c.exec("INSERT INTO sakura_apprun_versions(id,application,name,created,configuration) VALUES(?,?,?,?,?)", v.ID, a.id, v.Name, v.Created, string(text))
}

func (h *Handler) deleteVersion(c call, _ none) (any, error) {
	a, i, err := readVersion(c)
	if err != nil {
		return nil, err
	}
	if i == len(a.versions)-1 || a.names(a.versions[i]) {
		return nil, control.Refuse(http.StatusBadRequest, "The latest version and a version with traffic cannot be deleted", "conflict", "parameter", "version_id")
	}
	return nil, c.exec("DELETE FROM sakura_apprun_versions WHERE id=?", a.versions[i].ID)
}

func (h *Handler) listApplications(c call, _ none) (any, error) {
	rows, err := c.tx.QueryContext(c.Context(), "SELECT id,name,created FROM sakura_apprun_applications ORDER BY rowid")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []application{}
	for rows.Next() {
		var a application
		if err = rows.Scan(&a.id, &a.name, &a.created); err != nil {
			return nil, err
		}
		all = append(all, a)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return list(c.URL.Query(), all, func(a application) (string, string) { return a.name, a.created }, func(a application) any {
		return map[string]string{"id": a.id, "name": a.name, "status": status, "public_url": "", "created_at": a.created}
	})
}

// list answers one page of the items, which come oldest first.
func list[T any](query url.Values, items []T, order func(T) (name, created string), show func(T) any) (any, error) {
	number, size, field, direction := 1, 50, "created_at", "desc"
	for name, values := range query {
		n, err := strconv.Atoi(values[0])
		ok := len(values) == 1
		switch name {
		case "page_num":
			ok, number = ok && err == nil && n >= 1 && n <= 1_000_000, n
		case "page_size":
			ok, size = ok && err == nil && n >= 1 && n <= 100, n
		case "sort_field":
			field = values[0]
			ok = ok && (field == "created_at" || field == "name")
		case "sort_order":
			direction = values[0]
			ok = ok && (direction == "asc" || direction == "desc")
		default:
			ok = false
		}
		if !ok {
			return nil, control.Refuse(http.StatusBadRequest, fmt.Sprintf("The query parameter %q is not supported or out of its range", name), "invalid", "query", name)
		}
	}
	slices.SortStableFunc(items, func(a, b T) int {
		nameA, createdA := order(a)
		nameB, createdB := order(b)
		if field == "name" {
			return strings.Compare(nameA, nameB)
		}
		return strings.Compare(createdA, createdB)
	})
	if direction == "desc" {
		slices.Reverse(items)
	}
	start := min((number-1)*size, len(items))
	data := []any{}
	for _, item := range items[start:min(start+size, len(items))] {
		data = append(data, show(item))
	}
	return map[string]any{
		"meta": map[string]any{"page_num": number, "page_size": size, "object_total": len(items), "sort_field": field, "sort_order": direction},
		"data": data,
	}, nil
}

func (h *Handler) stamp() string { return h.now().UTC().Format("2006-01-02T15:04:05.000000Z") }

// newID is a UUID of version 7, the form in the documented version names.
func (h *Handler) newID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	at := h.now().UnixMilli()
	for i := range 6 {
		b[i] = byte(at >> (8 * (5 - i)))
	}
	b[6], b[8] = b[6]&0x0f|0x70, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
