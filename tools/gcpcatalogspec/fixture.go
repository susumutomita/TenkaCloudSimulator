package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"
	_ "github.com/ncruces/go-sqlite3/embed"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/catalog"
)

type request struct {
	Operation, Method, Path string
	Body                    json.RawMessage
}
type step struct {
	Request   request
	Status    int
	Response  json.RawMessage
	Resources []resource
}
type resource struct {
	API, Name, Parent, Collection, ID string
	Document                          json.RawMessage
	Seq, Generation                   int64
}

func snapshot(db *sql.DB) ([]resource, error) {
	rows, err := db.Query("SELECT api,name,parent,collection,id,document,seq,generation FROM gcp_catalog_resources ORDER BY api,name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []resource{}
	for rows.Next() {
		var r resource
		var document string
		if err := rows.Scan(&r.API, &r.Name, &r.Parent, &r.Collection, &r.ID, &document, &r.Seq, &r.Generation); err != nil {
			return nil, err
		}
		r.Document = json.RawMessage(document)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Capture configuration only. No log entries, cloud client or listening socket.
func fixture() ([]step, error) {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cfg := catalog.Config{Project: "tenkacloud-local", ProjectNumber: "100000000001", Owner: "owner", Locations: []string{"us-central1"},
		Subject: func(context.Context) (string, bool) { return "owner", true }, Now: func() time.Time { return now }}
	engine, err := catalog.New(db, cfg, catalog.APIs())
	if err != nil {
		return nil, err
	}
	// Use the bound discovery methods for verb, method ID and flat path.
	var collection catalog.CollectionDescriptor
	for _, api := range engine.Describe() {
		if api.Name == "logging" && api.Version == "v2" {
			for _, c := range api.Collections {
				if c.ID == "exclusions" {
					collection = c
				}
			}
		}
	}
	requests, err := lifecycle(cfg.Project, collection)
	if err != nil {
		return nil, err
	}
	var steps []step
	for _, req := range requests {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(req.Method, req.Path, strings.NewReader(string(req.Body)))
		if req.Body != nil {
			r.Header.Set("Content-Type", "application/json")
		}
		engine.ServeHTTP(w, r)
		if w.Code != 200 {
			return nil, fmt.Errorf("%s %s: %d %s", req.Method, req.Path, w.Code, w.Body.String())
		}
		saved, err := snapshot(db)
		if err != nil {
			return nil, err
		}
		steps = append(steps, step{req, w.Code, w.Body.Bytes(), saved})
	}
	return steps, nil
}

// Use a small reviewed vocabulary for ordinary metadata. Stop if the
// descriptor needs any other values, including nested required objects.
func lifecycle(project string, c catalog.CollectionDescriptor) ([]request, error) {
	if c.IDField == "" || len(c.Unformed) > 0 {
		return nil, fmt.Errorf("unsupported create shape for %s", c.ID)
	}
	const sample = "sample"
	create := map[string]string{c.IDField: sample}
	mutable := ""
	for _, f := range c.Fields {
		switch {
		case f.Name == "filter" && f.Type == "string":
			create[f.Name] = "severity<INFO"
		case f.Name == "description" && f.Type == "string" && slices.Contains(c.Mutable, f.Name):
			mutable = f.Name
			create[f.Name] = "first"
		case f.Required:
			return nil, fmt.Errorf("no synthetic value for %s", f.Name)
		}
	}
	if mutable == "" || !slices.Contains(c.Methods["patch"].Query, "updateMask") {
		return nil, fmt.Errorf("unsupported update for %s", c.ID)
	}
	expand := strings.NewReplacer("{projectsId}", project, "{"+c.ID+"Id}", sample)
	var out []request
	for _, kind := range []string{"create", "get", "list", "patch", "get", "delete", "list"} {
		m, ok := c.Methods[kind]
		path := "/logging/" + expand.Replace(m.Path)
		if !ok || strings.Contains(path, "{") {
			return nil, fmt.Errorf("unresolved %s route for %s", kind, c.ID)
		}
		req := request{Operation: "logging.v2:" + m.ID, Method: m.HTTPMethod, Path: path}
		var body map[string]string
		switch kind {
		case "create":
			body = create
		case "patch":
			req.Path += "?updateMask=" + mutable
			body = map[string]string{mutable: "second"}
		}
		if body != nil {
			data, err := json.Marshal(body)
			if err != nil {
				return nil, err
			}
			req.Body = data
		}
		out = append(out, req)
	}
	return out, nil
}
