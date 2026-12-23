package profiler

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type call struct {
	id         string // the profile named by the path of patch
	query      url.Values
	body       []byte
	permission string
	now        time.Time
}

type method struct {
	permission string
	query      []string
	run        func(*Engine, context.Context, call) (any, error)
}

// methods are all methods of the pinned cloudprofiler.v2 discovery document
// with the IAM permission that the reference names for each.
var methods = map[string]method{
	"POST profiles":               {"cloudprofiler.profiles.create", nil, (*Engine).create},
	"POST profiles:createOffline": {"cloudprofiler.profiles.create", nil, (*Engine).createOffline},
	"GET profiles":                {"cloudprofiler.profiles.list", []string{"pageSize", "pageToken"}, (*Engine).list},
	"PATCH profiles/{profile}":    {"cloudprofiler.profiles.update", []string{"updateMask"}, (*Engine).patch},
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply, err := e.handle(w, r)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err != nil {
		var f *apiError
		if !errors.As(err, &f) {
			f = &apiError{500, "INTERNAL", "The local profiler operation did not complete.", nil}
		}
		status := map[string]any{"code": f.code, "status": f.status, "message": f.message}
		if f.details != nil {
			status["details"] = f.details
		}
		w.WriteHeader(f.code)
		reply = map[string]any{"error": status}
	}
	_ = json.NewEncoder(w).Encode(reply)
}

func (e *Engine) handle(w http.ResponseWriter, r *http.Request) (any, error) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	if len(parts) < 5 || len(parts) > 6 || parts[0] != "cloudprofiler" || parts[1] != "v2" || parts[2] != "projects" {
		return nil, unsupported()
	}
	c := call{now: e.config.Now()}
	route := r.Method + " " + parts[4]
	if len(parts) == 6 {
		c.id, route = parts[5], route+"/{profile}"
	}
	m, served := methods[route]
	if !served {
		return nil, unsupported()
	}
	c.permission = m.permission
	// The owner of the configured project holds every permission of it, any
	// other subject none. New has compared the owner with the stored one.
	w.Header().Set("X-Simulator-GCP-Permission", m.permission)
	if subject, ok := e.config.Subject(r.Context()); !ok || subject != e.config.Owner || parts[3] != e.config.Project {
		return nil, denied(m.permission)
	}
	var err error
	if c.query, err = queryOptions(r.URL.RawQuery, m.query); err != nil {
		return nil, err
	}
	if c.body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody)); err != nil {
		return nil, invalid("The request exceeds the local limit or could not be read.")
	}
	if r.Method == http.MethodGet {
		if len(bytes.TrimSpace(c.body)) != 0 {
			return nil, invalid("The request body must be empty.")
		}
	} else if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return nil, invalid("Use application/json for the request body.")
	}
	return m.run(e, r.Context(), c)
}

func queryOptions(raw string, own []string) (url.Values, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, items := range values {
		system := name == "alt" && items[0] == "json" || name == "prettyPrint" && (items[0] == "true" || items[0] == "false")
		if len(items) != 1 || !system && !slices.Contains(own, name) {
			return nil, invalid("Unsupported or repeated query parameter.")
		}
	}
	return values, nil
}

// admit checks a deployment. The reference requires the permission on the
// project of the deployment as well as on the parent.
func (e *Engine) admit(d *deployment, permission string) error {
	if err := d.check(); err != nil {
		return err
	}
	if d.Project != e.config.Project {
		return denied(permission)
	}
	return nil
}

func (e *Engine) createOffline(ctx context.Context, c call) (any, error) {
	p, err := decodeProfile(c.body)
	if err != nil {
		return nil, err
	}
	if _, known := sessions[p.Type]; !known {
		return nil, invalid("An offline profile needs a profileType.")
	}
	if err = e.admit(p.Deployment, c.permission); err != nil {
		return nil, err
	}
	recorded, err := readContent(p.Content)
	if err != nil {
		return nil, err
	}
	p.Start = startTime(recorded, c.now)
	if err = e.transact(ctx, c.now, func(tx *sql.Tx) error { return e.insert(ctx, tx, &p, false, c.now) }); err != nil {
		return nil, err
	}
	return written(p), nil
}

// written leaves out the input-only members and startTime, which the
// reference limits to the answer of list.
func written(p profile) profile {
	return profile{Name: p.Name, Type: p.Type, Deployment: p.Deployment, Duration: p.Duration}
}

func (e *Engine) create(ctx context.Context, c call) (any, error) {
	var in sessionRequest
	if err := decode(c.body, &in); err != nil {
		return nil, err
	}
	if len(in.Types) == 0 || len(in.Types) > len(sessions) {
		return nil, invalid("Name between one and seven profile types.")
	}
	for _, t := range in.Types {
		if _, known := sessions[t]; !known {
			return nil, invalid("Unknown profile type.")
		}
	}
	if err := e.admit(in.Deployment, c.permission); err != nil {
		return nil, err
	}
	key, err := in.Deployment.key()
	if err != nil {
		return nil, err
	}
	p := profile{Deployment: in.Deployment}
	err = e.transact(ctx, c.now, func(tx *sql.Tx) error {
		if p.Type, err = e.nextSession(ctx, tx, key, in.Types, c.now); err != nil {
			return err
		}
		p.Duration = wireDuration(sessions[p.Type])
		return e.insert(ctx, tx, &p, true, c.now)
	})
	if err != nil {
		return nil, err
	}
	return written(p), nil
}

func (e *Engine) patch(ctx context.Context, c call) (any, error) {
	in, err := decodeProfile(c.body)
	if err != nil {
		return nil, err
	}
	if in.Name != "" && in.Name != e.name(c.id) {
		return nil, invalid("The profile name must match the path.")
	}
	mask := c.query.Get("updateMask")
	setContent, setLabels := mask == "", mask == ""
	if mask != "" {
		for _, path := range strings.Split(mask, ",") {
			switch path {
			case "profileBytes", "profile_bytes":
				setContent = true
			case "labels":
				setLabels = true
			default:
				return nil, invalid("Only profileBytes and labels can be updated.")
			}
		}
	}
	var recorded int64
	if setContent {
		if recorded, err = readContent(in.Content); err != nil {
			return nil, err
		}
	}
	labels, err := json.Marshal(in.Labels)
	if err != nil {
		return nil, err
	}
	var saved storedProfile
	err = e.transact(ctx, c.now, func(tx *sql.Tx) error {
		if saved, err = e.find(ctx, tx, c.id); err != nil {
			return err
		}
		if !saved.online {
			return &apiError{http.StatusBadRequest, "FAILED_PRECONDITION", "Only a profile created in the online mode can be updated.", nil}
		}
		if mask == "" {
			if err := sameSession(in, saved.profile); err != nil {
				return err
			}
		}
		if setContent {
			if _, err := tx.ExecContext(ctx, "UPDATE gcp_profiler_profiles SET content=?, start_time=? WHERE project=? AND id=?",
				[]byte(in.Content), startTime(recorded, saved.created), e.config.Project, c.id); err != nil {
				return err
			}
		}
		if setLabels {
			if _, err := tx.ExecContext(ctx, "UPDATE gcp_profiler_profiles SET labels=? WHERE project=? AND id=?", string(labels), e.config.Project, c.id); err != nil {
				return err
			}
		}
		return e.checkCapacity(ctx, tx)
	})
	if err != nil {
		return nil, err
	}
	return written(saved.profile), nil
}

// sameSession accepts the members that agents send back unchanged. Without a
// mask all fields are overwritten, but only the bytes and labels can change.
func sameSession(in, saved profile) error {
	same := (in.Type == "" || in.Type == saved.Type) && (in.Duration == "" || in.Duration == saved.Duration)
	if in.Deployment != nil {
		a, errA := in.Deployment.key()
		b, errB := saved.Deployment.key()
		if err := errors.Join(errA, errB); err != nil {
			return err
		}
		same = same && a == b
	}
	if !same {
		return invalid("Only profileBytes and labels can be updated.")
	}
	return nil
}

func (e *Engine) list(ctx context.Context, c call) (any, error) {
	size := int64(0)
	if raw := c.query.Get("pageSize"); raw != "" {
		var err error
		if size, err = strconv.ParseInt(raw, 10, 32); err != nil || size < 0 {
			return nil, invalid("Invalid pageSize.")
		}
	}
	if size == 0 || size > pageLimit {
		size = pageLimit
	}
	// The first page starts after every storable year.
	p := position{Project: e.config.Project, PageSize: int(size), Start: "9999", Sequence: math.MaxInt64}
	if token := c.query.Get("pageToken"); token != "" {
		if err := p.resume(token); err != nil {
			return nil, err
		}
	}
	var reply listResponse
	err := e.transact(ctx, c.now, func(tx *sql.Tx) (err error) {
		reply, err = e.page(ctx, tx, p)
		return err
	})
	return reply, err
}
