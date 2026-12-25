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
	return NewIn(t, kind, func(db *sql.DB, cfg dataplane.Config, _ *arm.Engine) (http.Handler, error) { return open(db, cfg) })
}

// NewIn is New for a data plane that also serves actions of the resource
// catalog.
func NewIn(t *testing.T, kind string, open func(*sql.DB, dataplane.Config, *arm.Engine) (http.Handler, error)) *Host {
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
	h.manage("PUT", Group+"?api-version=2025-04-01", map[string]any{"location": "eastus"})
	h.manage("PUT", h.id(name)+"?api-version="+version, body)
}

// Delete deletes the resource in the resource catalog.
func (h *Host) Delete(version, name string) {
	h.t.Helper()
	h.manage("DELETE", h.id(name)+"?api-version="+version, nil)
}

func (h *Host) id(name string) string {
	return Group + "/providers/" + h.kind + "/" + name
}

func (h *Host) manage(method, path string, body map[string]any) {
	h.t.Helper()
	if w := h.Manage(method, path, body); w.Code >= 300 {
		h.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
}

// Group is the ID of the resource group of the test.
const Group = "/subscriptions/" + subscription + "/resourceGroups/rg"

// Manage sends a request to the resource catalog. The body is JSON, or a text
// as it is.
func (h *Host) Manage(method, path string, body any) *httptest.ResponseRecorder {
	h.t.Helper()
	text, plain := body.(string)
	if !plain {
		data, err := json.Marshal(body)
		if err != nil {
			h.t.Fatal(err)
		}
		if text = string(data); text == "null" {
			text = ""
		}
	}
	w := httptest.NewRecorder()
	h.catalog.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(text)))
	return w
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
