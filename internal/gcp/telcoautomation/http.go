package telcoautomation

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const Prefix = "/telcoautomation/v1/"

type Config struct {
	Project, Number, Owner string
	Enable                 bool
	Subject                func(context.Context) (string, bool)
}

type Engine struct {
	db  *sql.DB
	api rest.API
}

func validID(collection, id string) bool {
	base, rev, hasRev := strings.Cut(id, "@")
	return identifier.MatchString(base) && (!hasRev || collection == "blueprints" && revision.MatchString(rev))
}

func New(db *sql.DB, cfg Config) (*Engine, error) {
	if db == nil || cfg.Number == "" {
		return nil, errors.New("Telco Automation requires a project number and database")
	}
	e := &Engine{db: db, api: rest.API{Name: "Telco Automation", Prefix: Prefix, ValidID: validID,
		Config: rest.Config{Project: cfg.Project, Owner: cfg.Owner, Subject: cfg.Subject, Locations: Regions, Now: time.Now}}}
	if cfg.Enable {
		const public = "locations/*/publicBlueprints"
		const collection = "locations/*/orchestrationClusters/*/blueprints"
		const item = collection + "/*"
		const limit = 128 << 10
		paging := []string{"pageSize", "pageToken"}
		e.api.Methods = map[string]rest.Method{
			"GET " + public:                  {ID: "ListPublicBlueprints", Permission: "telcoautomation.publicBlueprints.list", Query: paging, Serve: e.library},
			"GET " + public + "/*":           {ID: "GetPublicBlueprint", Permission: "telcoautomation.publicBlueprints.get", Serve: e.library},
			"GET " + collection:              {ID: "ListBlueprints", Permission: "telcoautomation.blueprints.list", Query: append(paging, "filter"), Serve: e.serve("list")},
			"POST " + collection:             {ID: "CreateBlueprint", Permission: "telcoautomation.blueprints.create", Query: []string{"blueprintId"}, Body: limit, Serve: e.serve("create")},
			"GET " + item:                    {ID: "GetBlueprint", Permission: "telcoautomation.blueprints.get", Query: []string{"view"}, Serve: e.serve("get")},
			"PATCH " + item:                  {ID: "UpdateBlueprint", Permission: "telcoautomation.blueprints.update", Query: []string{"updateMask"}, Body: limit, Serve: e.serve("update")},
			"DELETE " + item:                 {ID: "DeleteBlueprint", Permission: "telcoautomation.blueprints.delete", Serve: e.serve("delete")},
			"POST " + item + ":propose":      {ID: "ProposeBlueprint", Permission: "telcoautomation.blueprints.propose", Body: 256, Serve: e.serve("propose")},
			"POST " + item + ":reject":       {ID: "RejectBlueprint", Permission: "telcoautomation.blueprints.approve", Body: 256, Serve: e.serve("reject")},
			"POST " + item + ":approve":      {ID: "ApproveBlueprint", Permission: "telcoautomation.blueprints.approve", Body: 256, Serve: e.serve("approve")},
			"GET " + item + ":listRevisions": {ID: "ListBlueprintRevisions", Permission: "telcoautomation.blueprints.list", Query: paging, Serve: e.serve("history")},
		}
	}
	if err := e.api.Check(); err != nil {
		return nil, err
	}
	if cfg.Enable {
		if err := e.bind(cfg.Number); err != nil {
			return nil, err
		}
	}
	return e, nil
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	// Do not normalize missing project names, empty actions or version aliases
	// onto a different operation. Keep authorization and errors in the shared API.
	if !strings.HasPrefix(path, Prefix+"projects/") || strings.Contains(path, "//") || strings.HasSuffix(path, ":") {
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = Prefix, ""
	}
	e.api.ServeHTTP(w, r)
}

func (e *Engine) location(q *rest.Request) string {
	return "projects/" + e.api.Config.Project + "/locations/" + q.IDs[0]
}

func (e *Engine) parent(q *rest.Request) string {
	return e.location(q) + "/orchestrationClusters/" + Cluster + "/blueprints"
}

func page[T any](q *rest.Request, field, scope string, items []T, key func(T) string) (any, error) {
	if q.Query.Get("pageSize") == "" || q.Query.Get("pageSize") == "0" {
		q.Query.Set("pageSize", "20")
	}
	items, next, err := rest.Page(q, scope, 100, items, key)
	if err != nil {
		return nil, err
	}
	if items == nil {
		items = []T{}
	}
	out := map[string]any{field: items}
	if next != "" {
		out["nextPageToken"] = next
	}
	return out, nil
}

func (e *Engine) library(q *rest.Request) (any, error) {
	parent := e.location(q) + "/publicBlueprints"
	item := map[string]string{"name": parent + "/" + Source, "displayName": "Local example", "description": "An editable ConfigMap for local review. No deployment target.", "sourceProvider": "TenkaCloud Simulator"}
	if len(q.IDs) == 1 {
		return page(q, "publicBlueprints", parent, []map[string]string{item}, func(row map[string]string) string { return row["name"] })
	}
	if q.IDs[1] != Source {
		return nil, rest.NotFound("Public blueprint not found.")
	}
	return item, nil
}

func (e *Engine) serve(op string) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		if q.IDs[1] != Cluster {
			return nil, rest.NotFound("Only the local lab workspace is configured.")
		}
		if len(q.IDs) == 3 && strings.Contains(q.IDs[2], "@") && op != "get" {
			return nil, rest.Invalid("Only GetBlueprint accepts a revision ID.")
		}
		switch op {
		case "get":
			view, err := q.Enum("view", []string{"BLUEPRINT_VIEW_UNSPECIFIED", "BLUEPRINT_VIEW_BASIC", "BLUEPRINT_VIEW_FULL"})
			if err != nil {
				return nil, err
			}
			b, err := read(q.Context, e.db, e.parent(q)+"/"+q.IDs[2])
			if view != "BLUEPRINT_VIEW_FULL" {
				b.Files = nil
			}
			return b, err
		case "list", "history":
			return e.list(q, op == "history")
		case "approve", "reject", "propose":
			if len(q.Body) > 0 && q.Body[0] != '{' {
				return nil, rest.Invalid("The action body must be an empty JSON object.")
			}
			if err := q.Decode("request", "this action takes only the name in the URL.", &struct{}{}); err != nil {
				return nil, err
			}
		}
		return e.mutate(q, op)
	}
}
