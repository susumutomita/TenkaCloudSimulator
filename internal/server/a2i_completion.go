package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

const a2iCompletionPath = "/_simulator/v1/a2i/human-loops"

// a2iCompletion is the team operator's synthetic reviewer for Amazon
// Augmented AI human loops. It is not an AWS API: no worker portal exists,
// so a loop is completed only by an explicit operator request.
func a2iCompletion(engine *catalog.Engine) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		actor, trusted := provider.ActorFromContext(r.Context())
		if !trusted || actor.CredentialRole != provider.CredentialOperator || actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator || consoleScopeFromRequest(r) != nil {
			http.Error(w, "An authenticated team operator is required.", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "Use POST.", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.RawQuery != "" {
			http.Error(w, "The completion takes no query.", http.StatusBadRequest)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 4<<20+1))
		if err != nil || len(body) > 4<<20 {
			http.Error(w, "The request body must be at most 4 MiB.", http.StatusBadRequest)
			return
		}
		var request struct {
			Region        string              `json:"region"`
			HumanLoopName string              `json:"humanLoopName"`
			Answers       []catalog.A2IAnswer `json:"answers"`
		}
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "Send {\"region\", \"humanLoopName\", \"answers\": [{\"workerId\", \"answerContent\"}]}.", http.StatusBadRequest)
			return
		}
		if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
			http.Error(w, "Send exactly one JSON object.", http.StatusBadRequest)
			return
		}
		done, err := engine.A2ICompleteHumanLoop(r.Context(), request.Region, request.HumanLoopName, request.Answers)
		var refused *catalog.A2IControlError
		if errors.As(err, &refused) {
			http.Error(w, refused.Message, refused.Status)
			return
		}
		if err != nil {
			http.Error(w, "The human loop could not be completed.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(done)
	})
}
