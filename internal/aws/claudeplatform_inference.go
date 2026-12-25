package aws

import (
	"crypto/rand"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/claudeplatform"
	"github.com/susumutomita/TenkaCloudSimulator/internal/inference"
)

// The simulator has no Claude model. When the operator maps a Claude model ID to
// a local model, that model answers under the requested ID, through the backend,
// the slots and the deadline that Bedrock Runtime uses. Every answer and every
// model entry says so. Prompts and answers are neither stored nor logged.

var claudeModelID = regexp.MustCompile(`^claude-[a-z0-9-]{1,120}$`)

// ClaudeModelIDs lists the Claude model IDs that the operator mapped.
func (b *BedrockRuntime) ClaudeModelIDs() []string {
	if b == nil {
		return []string{}
	}
	return sortedModelIDs(b.claude)
}

func (c *claudeCall) localNotice() string {
	return "a local " + c.g.BedrockRuntime.BackendName() + " model answers, not Claude"
}

// claudeMessage decodes the envelope of a request. The caller resolves the model
// before the messages are decoded.
func claudeMessage(data []byte, version string) (model string, fields anthropicFields, failure *bedrockError) {
	optional := []string{"system", "stream"}
	if version == claudeVersions[1] { // Later versions have no sampling parameters.
		optional = append(optional, "temperature", "top_p", "top_k")
	}
	if fields, failure = decodeAnthropic(data, []string{"model", "max_tokens", "messages"}, optional); failure != nil {
		return "", nil, failure
	}
	if model, failure = bedrockString(fields["model"], "model"); failure != nil {
		return "", nil, failure
	}
	if fields["stream"] != nil && string(fields["stream"]) != "false" {
		return "", nil, bedrockInvalid("stream must be false. The simulator does not stream answers.")
	}
	return model, fields, nil
}

func (c *claudeCall) createMessage() (any, error) {
	runtime := c.g.BedrockRuntime
	if len(runtime.ClaudeModelIDs()) == 0 {
		return nil, claudeUnimplemented("Inference is disabled. The operator can map a Claude model ID to a local model; the simulator never contacts Claude.")
	}
	if err := c.g.ClaudePlatform.Admit(c.r.Context(), c.region, c.workspace, "CreateInference", c.allow); err != nil {
		return nil, err
	}
	data, err := c.body(BedrockRuntimeRequestBytes)
	if err != nil {
		return nil, err
	}
	model, fields, failure := claudeMessage(data, c.version)
	if failure != nil {
		return nil, claudeplatform.Invalid("%s", failure.message)
	}
	local, mapped := runtime.claude[model]
	if !mapped {
		return nil, claudeplatform.Missing("The operator has not mapped the model %q to a local model.", model)
	}
	request, failure := fields.request()
	if failure != nil {
		return nil, claudeplatform.Invalid("%s", failure.message)
	}
	request.Model = local
	result, err := runtime.generate(c.r.Context(), c.w, request)
	if err != nil {
		return nil, claudeInferenceFault(err)
	}
	c.w.Header().Set("X-Simulator-Inference", c.localNotice())
	return anthropicMessage("msg_01"+rand.Text()[:22], model, result), nil
}

func claudeInferenceFault(err error) error {
	fault := claudeplatform.Fault{Status: http.StatusInternalServerError, Type: "api_error", Message: err.Error()}
	switch inference.KindOf(err) {
	case inference.Busy:
		fault.Status, fault.Type = 529, "overloaded_error"
	case inference.Timeout:
		// A repeat would hold a slot for the whole deadline again.
		fault.Status, fault.Type, fault.Final = http.StatusGatewayTimeout, "timeout_error", true
	case inference.Unrepresentable:
		fault.Final = true
	case inference.ModelMissing:
		fault.Status, fault.Type = http.StatusNotFound, "not_found_error"
	case inference.TooLarge:
		fault.Status, fault.Type = http.StatusRequestEntityTooLarge, "request_too_large"
	}
	return fault
}

type claudeModel struct {
	Type           string    `json:"type"`
	ID             string    `json:"id"`
	DisplayName    string    `json:"display_name"`
	CreatedAt      time.Time `json:"created_at"` // The epoch, which the API uses for an unknown date.
	Lifecycle      string    `json:"lifecycle"`
	MaxTokens      int       `json:"max_tokens"`
	MaxInputTokens *int      `json:"max_input_tokens"`
	Capabilities   *struct{} `json:"capabilities"`
	Line           *string   `json:"line"`
	DeprecatedAt   *string   `json:"deprecated_at"`
	RetiresAt      *string   `json:"retires_at"`
}

func (c *claudeCall) model(id string) claudeModel {
	return claudeModel{Type: "model", ID: id, DisplayName: id + " (simulator: " + c.localNotice() + ")", CreatedAt: time.Unix(0, 0).UTC(), Lifecycle: "active", MaxTokens: BedrockMaxOutputTokens}
}

func (c *claudeCall) getModel() (any, error) {
	if err := c.g.ClaudePlatform.Admit(c.r.Context(), c.region, c.workspace, "GetModel", c.allow); err != nil {
		return nil, err
	}
	if !slices.Contains(c.g.BedrockRuntime.ClaudeModelIDs(), c.object) {
		return nil, claudeplatform.Missing("The operator has not mapped the model %q to a local model.", c.object)
	}
	return c.model(c.object), nil
}

func (c *claudeCall) listModels() (any, error) {
	limit, err := c.limit()
	if err != nil {
		return nil, err
	}
	states := c.query["lifecycle[]"]
	for _, state := range states {
		if !slices.Contains([]string{"active", "deprecated", "retired"}, state) {
			return nil, claudeplatform.Invalid("lifecycle[] must be active, deprecated or retired.")
		}
	}
	if err := c.g.ClaudePlatform.Admit(c.r.Context(), c.region, c.workspace, "ListModels", c.allow); err != nil {
		return nil, err
	}
	listed := func(string) bool { return len(states) == 0 || slices.Contains(states, "active") }
	ids, more, err := claudeplatform.Window(c.g.BedrockRuntime.ClaudeModelIDs(), listed, c.query.Get("after_id"), c.query.Get("before_id"), limit)
	if err != nil {
		return nil, err
	}
	page := struct {
		Data    []claudeModel `json:"data"`
		FirstID *string       `json:"first_id"`
		HasMore bool          `json:"has_more"`
		LastID  *string       `json:"last_id"`
	}{Data: []claudeModel{}, HasMore: more}
	for _, id := range ids {
		page.Data = append(page.Data, c.model(id))
	}
	if len(ids) > 0 {
		page.FirstID, page.LastID = &ids[0], &ids[len(ids)-1]
	}
	return page, nil
}
