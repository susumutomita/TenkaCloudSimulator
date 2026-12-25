// Package datatest runs a data plane of Azure next to the real resource
// catalog, for the tests of the data planes.
package datatest

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	subscription = "00000000-0000-4000-8000-000000000001"
	tenant       = "00000000-0000-4000-8000-000000000000"
	group        = "/subscriptions/" + subscription + "/resourceGroups/rg"
)

// Host is a state file with a resource catalog and one data plane. Now and
// Subject are the time and the caller of the next request.
type Host struct {
	t       *testing.T
	path    string
	store   *core.Store
	catalog *arm.Engine
	plane   http.Handler
	open    func(*sql.DB, dataplane.Config, *arm.Engine) (http.Handler, error)
	kind    string
	Now     time.Time
	Subject string
}

// New opens the data plane of the resources of a type, such as
// "Microsoft.KeyVault/vaults", in a new state file.
func New(t *testing.T, kind string, open func(*sql.DB, dataplane.Config) (http.Handler, error)) *Host {
	t.Helper()
	return NewWithCatalog(t, kind, func(db *sql.DB, cfg dataplane.Config, _ *arm.Engine) (http.Handler, error) { return open(db, cfg) })
}

// NewWithCatalog is New for a data plane that reads more of the catalog.
func NewWithCatalog(t *testing.T, kind string, open func(*sql.DB, dataplane.Config, *arm.Engine) (http.Handler, error)) *Host {
	t.Helper()
	h := &Host{t: t, kind: kind, open: open, path: filepath.Join(t.TempDir(), "state.db"), Now: time.UnixMilli(1_800_000_000_000).UTC(), Subject: "owner"}
	h.start()
	t.Cleanup(func() { _ = h.store.Close() })
	return h
}

func (h *Host) start() {
	h.t.Helper()
	store, err := core.New(h.path)
	if err != nil {
		h.t.Fatal(err)
	}
	h.store = store
	subject := func(context.Context) (string, bool) { return h.Subject, h.Subject != "" }
	now := func() time.Time { return h.Now }
	h.catalog, err = arm.New(store.Database(), arm.Config{Environment: "local", Subscription: subscription, Tenant: tenant, Owner: "owner",
		Locations: []string{"eastus"}, BasePath: "/azure-arm", Subject: subject, Now: now}, arm.Providers())
	if err != nil {
		h.t.Fatal(err)
	}
	h.plane, err = h.open(store.Database(), dataplane.Config{Owner: "owner", Subject: subject, Now: now,
		Resource: func(tx *sql.Tx, name string) (string, map[string]any, error) {
			return h.catalog.Named(tx, h.kind, name)
		}}, h.catalog)
	if err != nil {
		h.t.Fatal(err)
	}
}

// Restart closes the state file and opens it again.
func (h *Host) Restart() {
	h.t.Helper()
	if err := h.store.Close(); err != nil {
		h.t.Fatal(err)
	}
	h.start()
}

// DB is the open state file.
func (h *Host) DB() *sql.DB { return h.store.Database() }

// Resource creates the resource, or changes it, in the resource group "rg".
func (h *Host) Resource(version, name string, body map[string]any) {
	h.t.Helper()
	h.manage("PUT", group+"?api-version=2025-04-01", map[string]any{"location": "eastus"})
	h.Manage("PUT "+h.kind+"/"+name+"?api-version="+version, body)
}

// Delete deletes the resource in the resource catalog.
func (h *Host) Delete(version, name string) {
	h.t.Helper()
	h.Manage("DELETE "+h.kind+"/"+name+"?api-version="+version, nil)
}

// Manage sends a request, "METHOD type/name?query", for a resource of the
// resource group "rg" to the resource catalog. It returns the resource.
func (h *Host) Manage(request string, body map[string]any) map[string]any {
	h.t.Helper()
	method, path, _ := strings.Cut(request, " ")
	return h.manage(method, group+"/providers/"+path, body)
}

func (h *Host) manage(method, path string, body map[string]any) map[string]any {
	h.t.Helper()
	text := ""
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		text = string(data)
	}
	w := httptest.NewRecorder()
	h.catalog.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(text)))
	if w.Code >= 300 {
		h.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	var out map[string]any
	if w.Body.Len() > 0 {
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			h.t.Fatal(err)
		}
	}
	return out
}

// Call sends a request, "METHOD path", to the data plane. The headers are
// "Name: value"; the body is JSON unless one of them says otherwise.
func (h *Host) Call(request, body string, headers ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	method, path, _ := strings.Cut(request, " ")
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, header := range headers {
		name, value, _ := strings.Cut(header, ": ")
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	h.plane.ServeHTTP(w, r)
	return w
}

// Want sends a request and checks the status and, in their order, the parts of
// the response body. It returns the response.
func (h *Host) Want(request, body string, status int, parts ...string) *httptest.ResponseRecorder {
	h.t.Helper()
	w := h.Call(request, body)
	Check(h.t, request, w, status, parts...)
	return w
}

// Check checks the status of a response and the parts of its body.
func Check(t *testing.T, request string, w *httptest.ResponseRecorder, status int, parts ...string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("%s: %d %.600s, want %d", request, w.Code, w.Body, status)
	}
	rest := w.Body.String()
	for _, part := range parts {
		_, after, found := strings.Cut(rest, part)
		if !found {
			t.Fatalf("%s: %q is not at its place in %.900s", request, part, w.Body)
		}
		rest = after
	}
}
