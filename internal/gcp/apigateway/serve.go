package apigateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/dataplane"
)

// maxAnswer is shorter than the time in which the server cuts a reply.
const maxAnswer = 26 * time.Second

// problem is an answer of the gateway itself.
type problem struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (p *problem) Error() string { return p.Message }

// serve relays a request of the project owner to a backend.
func (e *Engine) serve(w http.ResponseWriter, r *http.Request) {
	reply, err := e.relay(w, r)
	if err == nil {
		reply.send(w, r)
		return
	}
	var refused *problem
	if !errors.As(err, &refused) {
		refused = &problem{http.StatusInternalServerError, "The simulator could not relay the request."}
	}
	dataplane.Protect(w.Header())
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(refused.Code)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(refused)
	}
}

func (e *Engine) relay(w http.ResponseWriter, r *http.Request) (*recorder, error) {
	subject, ok := e.config.Subject(r.Context())
	if !ok || subject == "" {
		return nil, &problem{http.StatusUnauthorized, "An authenticated simulator session is required."}
	}
	if subject != e.config.Owner {
		return nil, &problem{http.StatusForbidden, "Only the owner of the local project can call its gateways."}
	}
	host, path, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), ServePrefix), "/")
	routes, err := e.routes(r.Context(), host)
	if err != nil {
		return nil, err
	}
	q, refused := dataplane.Read(w, r, "/"+path)
	if refused.Status != 0 {
		return nil, &problem{refused.Status, refused.Failed}
	}
	chosen, names, values, status := find(routes, q.Method, q.Path)
	switch {
	case status == http.StatusMethodNotAllowed:
		return nil, &problem{status, "The path is defined by this API, but not for the method " + q.Method + "."}
	case chosen == nil:
		return nil, &problem{status, "The current request is not defined by this API."}
	}
	to, target, query := chosen.target(q.Path, q.Query, names, values)
	backend, mount := e.config.Backend(to)
	if backend == nil {
		return nil, &problem{http.StatusBadGateway, "The simulator has no backend at " + to + "."}
	}
	limit := time.Duration(min(chosen.Deadline, maxAnswer.Seconds()) * float64(time.Second))
	ctx, cancel := context.WithTimeout(r.Context(), limit)
	defer cancel()
	// The backend is the one that the owner would reach, with all of its own checks.
	inner := r.Clone(ctx)
	inner.URL = &url.URL{RawQuery: query}
	if inner.URL.Path, err = url.PathUnescape(mount + target); err != nil {
		return nil, &problem{http.StatusBadRequest, "The path of the request is not valid."}
	}
	inner.URL.RawPath, inner.RequestURI = mount+target, mount+target
	inner.Header, inner.Body, inner.ContentLength = q.Headers, io.NopCloser(bytes.NewReader(q.Body)), int64(len(q.Body))
	reply := &recorder{header: http.Header{}, status: http.StatusOK}
	backend.ServeHTTP(reply, inner)
	reply.header.Del("Set-Cookie") // It is for the address of the backend.
	if ctx.Err() != nil && r.Context().Err() == nil {
		return nil, &problem{http.StatusGatewayTimeout, "The backend did not answer within the deadline of " + limit.String() + "."}
	}
	return reply, nil
}

// routes reads what the config of the gateway at a host says.
func (e *Engine) routes(ctx context.Context, host string) ([]route, error) {
	missing := &problem{http.StatusNotFound, "There is no such gateway. Its address is " + ServePrefix + ", its defaultHostname and a path."}
	name, ours := strings.CutSuffix(host, ".gateway.dev")
	at := strings.LastIndexByte(name, '-')
	if len(host) > 253 || !ours || at < 0 {
		return nil, missing
	}
	var routes []route
	err := e.region.Transact(ctx, func(tx *sql.Tx) error {
		for _, region := range e.config.Regions {
			if !strings.HasSuffix(name, "."+regionCode(region)) {
				continue
			}
			g, err := e.load(tx, row{kind: gateways, location: region, id: name[:at]})
			if isNotFound(err) || err == nil && g.DefaultHostname != host {
				return missing
			}
			if err != nil {
				return err
			}
			api, config, _ := strings.Cut(g.used, "/")
			c, err := e.load(tx, row{kind: configs, location: "global", parent: api, id: config})
			if err != nil {
				return err
			}
			return json.Unmarshal([]byte(c.routes), &routes)
		}
		return missing
	})
	return routes, err
}

// recorder keeps the reply of a backend, whose size the backend itself bounds.
type recorder struct {
	header http.Header
	status int
	begun  bool
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if !r.begun {
		r.status, r.begun = status, true
	}
}

func (r *recorder) Write(data []byte) (int, error) {
	r.begun = true
	return r.body.Write(data)
}

// send passes the reply on. The backend has left only headers that may pass.
func (r *recorder) send(w http.ResponseWriter, to *http.Request) {
	for name, values := range r.header {
		w.Header()[name] = values
	}
	w.WriteHeader(r.status)
	if to.Method != http.MethodHead {
		_, _ = w.Write(r.body.Bytes())
	}
}
