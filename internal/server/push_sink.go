package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const pushSinkPrefix = "/_simulator/v1/push/sink/"

// pushSinkInspection serves the local delivery records of an AWS End User
// Messaging Push project.
func pushSinkInspection(engine *catalog.Engine) http.Handler {
	return operatorSink{prefix: pushSinkPrefix, name: "push", clear: engine.PushSinkClear,
		list: func(ctx context.Context, region, app string) (any, error) {
			return engine.PushSinkList(ctx, region, app)
		}}
}

// operatorSink lets the team operator read and clear the local messages of one
// resource at <prefix><region>/<resource>/messages. No AWS API returns sent
// messages. An unknown resource is sql.ErrNoRows.
type operatorSink struct {
	prefix, name string
	list         func(ctx context.Context, region, resource string) (any, error)
	clear        func(ctx context.Context, region, resource string) error
}

func (s operatorSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if actor, trusted := provider.ActorFromContext(r.Context()); !trusted || !hostsTheSimulator(actor) || consoleScopeFromRequest(r) != nil {
		http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
		return
	}
	path := strings.Split(strings.TrimPrefix(r.URL.Path, s.prefix), "/")
	if len(path) != 3 || path[2] != "messages" || !slices.Contains(aws.Regions, path[0]) {
		http.NotFound(w, r)
		return
	}
	if r.URL.RawQuery != "" || r.URL.RawPath != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		http.Error(w, "Use the canonical local record path without a request body.", 400)
		return
	}
	var messages any
	var err error
	switch r.Method {
	case http.MethodGet:
		messages, err = s.list(r.Context(), path[0], path[1])
	case http.MethodDelete:
		err = s.clear(r.Context(), path[0], path[1])
	default:
		http.Error(w, "Unsupported local record method.", 405)
		return
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case err != nil:
		http.Error(w, "Local "+s.name+" sink storage unavailable.", 500)
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"messages": messages})
	}
}
