package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

const (
	cloudShellPath        = "/_simulator/v1/cloudshell"
	cloudShellChannelPath = cloudShellPath + "/channel"
)

// cloudShellHandler is what the page of AWS CloudShell calls. AWS publishes no API
// for it. Access marks the requests of a participant's console sign-in, and only
// those pass: GET reads the state, POST opens, DELETE stops, and the channel is the
// terminal.
type cloudShellHandler struct {
	shell    *aws.CloudShell
	terminal terminalHandler
}

func (h *cloudShellHandler) available() bool { return h != nil && h.shell != nil }

func (h *cloudShellHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.available() {
		http.Error(w, "CloudShell needs a virtual machine. Start the simulator with a battle bundle.", http.StatusNotImplemented)
		return
	}
	if r.URL.Path == cloudShellChannelPath {
		h.terminal.serve(w, r, func(ctx context.Context, first terminalOpening) (terminalPeer, error) {
			if first.Token != "" || !terminalSize(first.Rows, first.Cols) {
				return nil, errors.New("invalid opening")
			}
			return h.shell.Attach(ctx, first.Rows, first.Cols)
		})
		return
	}
	operations := map[string]func(context.Context) (aws.CloudShellStatus, error){http.MethodGet: h.shell.Status, http.MethodPost: h.shell.Open, http.MethodDelete: h.shell.Stop}
	operation := operations[r.Method]
	if operation == nil {
		w.Header().Set("Allow", "GET, POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	status, err := operation(r.Context())
	var denied aws.CloudShellDenied
	switch {
	case errors.As(err, &denied), errors.Is(err, aws.ErrCloudShellVisit):
		http.Error(w, err.Error(), http.StatusForbidden)
	case errors.Is(err, aws.ErrCloudShellBusy):
		http.Error(w, "CloudShell is open with another role or in another region. Close its page, then try again.", http.StatusLocked)
	case err != nil:
		slog.Error("CloudShell refused a request", "method", r.Method, "error", err)
		http.Error(w, "CloudShell is unavailable", http.StatusConflict)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(status)
	}
}

// cloudShellRequestAllowed lists what a console session may ask of CloudShell. The
// role decides in CloudShell itself.
func cloudShellRequestAllowed(r *http.Request) bool {
	if r.URL.RawPath != "" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-Amz-Security-Token") != "" {
		return false
	}
	switch r.URL.Path {
	case cloudShellPath:
		return r.Method == http.MethodGet || r.Header.Get("Origin") != ""
	case cloudShellChannelPath:
		return r.Method == http.MethodGet && r.Header.Get("Origin") != ""
	}
	return false
}
