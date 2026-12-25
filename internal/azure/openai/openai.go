// Package openai answers the chat completions of Azure OpenAI deployments with
// the local model that the operator of the simulator chose. It never answers
// without one, and it stores and logs no prompt and no answer.
package openai

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/inference"
)

// APIVersion is the served version of the official specification.
const APIVersion = "2024-10-21"

// ResourceType is the type of the accounts in the resource catalog.
const ResourceType = "Microsoft.CognitiveServices/accounts"

// MappingPrefix and the lower-case name of a model, such as gpt-4o, are the key
// by which the operator maps the model to a local one.
const MappingPrefix = "local.azure-openai."

const maxURL = 8 << 10

// Generate runs one request on a local model.
type Generate func(context.Context, http.ResponseWriter, inference.Request) (inference.Result, error)

// Config binds the service to the catalog and to the local models. Model
// returns nil for a key without a mapping. It is nil itself when the operator
// chose no backend.
type Config struct {
	dataplane.Config
	Catalog *arm.Engine
	Model   func(key string) Generate
}

// Engine serves "/<account>/openai/...".
type Engine struct {
	db  *sql.DB
	cfg Config
}

// New checks the configuration. The service has no tables.
func New(db *sql.DB, cfg Config) (*Engine, error) {
	var err error
	if cfg.Config, err = cfg.Ready(db); err != nil {
		return nil, err
	}
	if cfg.Resource == nil || cfg.Catalog == nil {
		return nil, errors.New("the Azure OpenAI service needs the resource catalog")
	}
	return &Engine{db: db, cfg: cfg}, nil
}

// failure is an error answer. Its text never has a part of a prompt.
type failure struct {
	status        int
	code, message string
}

func (f *failure) Error() string { return f.message }

func bad(format string, args ...any) error {
	return &failure{http.StatusBadRequest, "BadRequest", fmt.Sprintf(format, args...)}
}

func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Type", "application/json")
	status, body := http.StatusOK, any(nil)
	answer, err := e.serve(w, r)
	if body = answer; err != nil {
		known := &failure{}
		if errors.Is(err, dataplane.ErrTooLarge) {
			known = &failure{http.StatusRequestEntityTooLarge, "RequestEntityTooLarge", "The body of the request is larger than the limit of the simulator, 1 MiB."}
		} else if !errors.As(err, &known) {
			// The text of another error can name a file or a row of the host.
			known = &failure{http.StatusInternalServerError, "InternalServerError", "The simulator could not finish the request."}
		}
		if known.status == http.StatusTooManyRequests {
			header.Set("Retry-After", "1")
		}
		status, body = known.status, map[string]any{"error": map[string]any{"code": known.code, "message": known.message}}
	}
	data, err := json.Marshal(body)
	if err != nil {
		status, data = http.StatusInternalServerError, []byte(`{"error":{"code":"InternalServerError","message":"The simulator could not write the answer."}}`)
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (e *Engine) serve(w http.ResponseWriter, r *http.Request) (map[string]any, error) {
	switch e.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return nil, &failure{http.StatusUnauthorized, "401", "An authenticated simulator session is required."}
	case http.StatusForbidden:
		return nil, &failure{http.StatusForbidden, "403", "Only the configured local Azure owner may use Azure OpenAI."}
	}
	if len(r.URL.EscapedPath())+len(r.URL.RawQuery) > maxURL {
		return nil, &failure{http.StatusRequestURITooLong, "RequestUriTooLong", "The address is longer than the limit of the simulator, 8 KiB."}
	}
	words := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for i, word := range words {
		plain, err := url.PathUnescape(word)
		if err != nil {
			return nil, bad("The path of the request cannot be read.")
		}
		words[i] = plain
	}
	if len(words) != 6 || words[1] != "openai" || words[2] != "deployments" || words[4] != "chat" || words[5] != "completions" {
		return nil, &failure{http.StatusNotImplemented, "NotImplemented", "The simulator serves POST /openai/deployments/{deployment-id}/chat/completions of an account only: no embeddings, images, audio, files, assistants, responses or addresses below /openai/v1."}
	}
	if r.Method != http.MethodPost {
		return nil, &failure{http.StatusMethodNotAllowed, "MethodNotAllowed", "A chat completion is a POST request."}
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query) != 1 || len(query["api-version"]) != 1 || query.Get("api-version") != APIVersion {
		return nil, bad("The query must be api-version=%s, the version that the simulator serves.", APIVersion)
	}
	if r.Header.Get("api-key") != "" {
		return nil, &failure{http.StatusUnauthorized, "401", "The simulator has no keys, so it refuses the header api-key. Do not send a real key. Use the access token of the simulator."}
	}
	model, version, err := e.deployment(r.Context(), words[0], words[3])
	if err != nil {
		return nil, err
	}
	data, err := dataplane.Body(r, maxBody)
	if err != nil {
		return nil, err
	}
	request, err := read(data)
	if err != nil {
		return nil, err
	}
	generate, err := e.model(model)
	if err != nil {
		return nil, err
	}
	result, err := generate(r.Context(), w, request)
	if err != nil {
		return nil, generationFailure(err)
	}
	// The answer names the model of the deployment, as Azure does. The header
	// says that another model wrote it.
	w.Header().Set("X-Simulator-Inference", "local-model")
	if version != "" {
		model += "-" + version
	}
	return completion(model, e.cfg.Now(), result), nil
}

// deployment finds the model of a deployment.
func (e *Engine) deployment(ctx context.Context, account, name string) (model, version string, err error) {
	tx, err := e.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	key, document, err := e.cfg.Resource(tx, account)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", &failure{http.StatusNotFound, "404", "The account does not exist. Create it through Azure Resource Manager as " + ResourceType + "."}
	}
	if err != nil {
		return "", "", err
	}
	if private, firewall := dataplane.Network(document); private || firewall {
		return "", "", &failure{http.StatusForbidden, "403", "Access denied due to Virtual Network/Firewall rules."}
	}
	missing := &failure{http.StatusNotFound, "DeploymentNotFound", "The API deployment for this resource does not exist."}
	if name == "" || strings.Contains(name, "/") {
		return "", "", missing
	}
	document, err = e.cfg.Catalog.Lookup(tx, key+"/deployments/"+name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", missing
	}
	if err != nil {
		return "", "", err
	}
	properties, _ := document["properties"].(map[string]any)
	chosen, _ := properties["model"].(map[string]any)
	model, _ = chosen["name"].(string)
	version, _ = chosen["version"].(string)
	return model, version, nil
}

// model finds the local model of the operator. There is no other answer: the
// simulator makes up no text and calls no cloud.
func (e *Engine) model(name string) (Generate, error) {
	key := MappingPrefix + strings.ToLower(name)
	if e.cfg.Model == nil {
		return nil, &failure{http.StatusServiceUnavailable, "ServiceUnavailable", "No model runs. The operator has to start the simulator with --bedrock-runtime-backend ollama and --bedrock-model " + key + "=<local model>."}
	}
	if generate := e.cfg.Model(key); generate != nil {
		return generate, nil
	}
	return nil, &failure{http.StatusServiceUnavailable, "ServiceUnavailable", "The operator of the simulator mapped no local model to this model: --bedrock-model " + key + "=<local model> is missing."}
}

// generationFailure is the answer to a failed generation. The messages of the
// package inference never quote a prompt or an answer.
func generationFailure(err error) error {
	status, code := http.StatusInternalServerError, "InternalServerError"
	switch inference.KindOf(err) {
	case inference.Unavailable, inference.ModelMissing, inference.Canceled:
		status, code = http.StatusServiceUnavailable, "ServiceUnavailable"
	case inference.Timeout:
		status, code = http.StatusRequestTimeout, "Timeout"
	case inference.Busy:
		status, code = http.StatusTooManyRequests, "429"
	case inference.TooLarge:
		status, code = http.StatusBadRequest, "BadRequest"
	}
	return &failure{status, code, err.Error()}
}
