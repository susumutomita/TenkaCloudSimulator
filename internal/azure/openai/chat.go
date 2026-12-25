package openai

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/inference"
)

// These are limits of the simulator, not quotas of Azure.
const (
	maxBody       = 1 << 20
	maxMessages   = 500
	maxParts      = 64
	maxTokens     = 8192
	defaultTokens = 1024
	maxUser       = 512
)

// chat is the official createChatCompletionRequest. The raw members are those
// that a local model cannot follow through the text contract of the package
// inference. They may only be absent or null.
type chat struct {
	Model     *string         `json:"model"`
	Messages  json.RawMessage `json:"messages"`
	User      *string         `json:"user"`
	Stream    *bool           `json:"stream"`
	N         *int64          `json:"n"`
	Tokens    *int64          `json:"max_tokens"`
	AllTokens *int64          `json:"max_completion_tokens"`

	Temperature      *float64 `json:"temperature"`
	TopP             *float64 `json:"top_p"`
	PresencePenalty  *float64 `json:"presence_penalty"`
	FrequencyPenalty *float64 `json:"frequency_penalty"`
	Logprobs         *bool    `json:"logprobs"`

	ResponseFormat    json.RawMessage `json:"response_format"`
	Stop              json.RawMessage `json:"stop"`
	Seed              json.RawMessage `json:"seed"`
	LogitBias         json.RawMessage `json:"logit_bias"`
	TopLogprobs       json.RawMessage `json:"top_logprobs"`
	Tools             json.RawMessage `json:"tools"`
	ToolChoice        json.RawMessage `json:"tool_choice"`
	ParallelToolCalls json.RawMessage `json:"parallel_tool_calls"`
	Functions         json.RawMessage `json:"functions"`
	FunctionCall      json.RawMessage `json:"function_call"`
	DataSources       json.RawMessage `json:"data_sources"`
	StreamOptions     json.RawMessage `json:"stream_options"`
}

// message is a message of the request. The raw members besides the content are
// in the answers that a client sends back, where they are null.
type message struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Name         json.RawMessage `json:"name"`
	Refusal      json.RawMessage `json:"refusal"`
	Audio        json.RawMessage `json:"audio"`
	Annotations  json.RawMessage `json:"annotations"`
	ToolCalls    json.RawMessage `json:"tool_calls"`
	ToolCallID   json.RawMessage `json:"tool_call_id"`
	FunctionCall json.RawMessage `json:"function_call"`
}

func given(raw json.RawMessage) bool { return len(raw) > 0 && string(raw) != "null" }

// read checks a request and translates it for the local model.
func read(data []byte) (out inference.Request, err error) {
	var c chat
	if dataplane.Object(data, &c) != nil {
		return out, bad("The body must be the JSON object of a chat completion: a member is unknown, given twice or of another type.")
	}
	for _, member := range []struct {
		name  string
		given bool
	}{
		{"response_format", given(c.ResponseFormat) && !plainText(c.ResponseFormat)}, {"stop", given(c.Stop)}, {"seed", given(c.Seed)}, {"logit_bias", given(c.LogitBias)},
		{"top_logprobs", given(c.TopLogprobs)}, {"tools", given(c.Tools)}, {"tool_choice", given(c.ToolChoice)}, {"parallel_tool_calls", given(c.ParallelToolCalls)},
		{"functions", given(c.Functions)}, {"function_call", given(c.FunctionCall)}, {"data_sources", given(c.DataSources)}, {"stream_options", given(c.StreamOptions)},
		{"stream", c.Stream != nil && *c.Stream}, {"logprobs", c.Logprobs != nil && *c.Logprobs}, {"n", c.N != nil && *c.N != 1},
		{"presence_penalty", c.PresencePenalty != nil && *c.PresencePenalty != 0}, {"frequency_penalty", c.FrequencyPenalty != nil && *c.FrequencyPenalty != 0},
	} {
		if member.given {
			return out, bad("The simulator cannot follow the member %s, so it refuses it. It returns one answer in plain text, without streaming, tools or penalties.", member.name)
		}
	}
	if c.User != nil && len(*c.User) > maxUser {
		return out, bad("The member user has at most %d bytes in the simulator.", maxUser)
	}
	if c.Tokens != nil && c.AllTokens != nil {
		return out, bad("Set max_tokens or max_completion_tokens, not both.")
	}
	limit := c.Tokens
	if limit == nil {
		limit = c.AllTokens
	}
	out.MaxTokens = defaultTokens
	if limit != nil {
		if *limit < 1 || *limit > maxTokens {
			return out, bad("The number of tokens must be between 1 and %d in the simulator.", maxTokens)
		}
		out.MaxTokens = int(*limit)
	}
	if c.Temperature != nil && !(*c.Temperature >= 0 && *c.Temperature <= 2) {
		return out, bad("The member temperature must be between 0 and 2.")
	}
	if c.TopP != nil && !(*c.TopP >= 0 && *c.TopP <= 1) {
		return out, bad("The member top_p must be between 0 and 1.")
	}
	out.Temperature, out.TopP = c.Temperature, c.TopP
	out.System, out.Messages, err = conversation(c.Messages)
	return out, err
}

// plainText reports whether response_format asks for what the simulator returns.
func plainText(raw json.RawMessage) bool {
	var format struct {
		Type string `json:"type"`
	}
	return dataplane.Object(raw, &format) == nil && format.Type == "text"
}

// entries reads the entries of a list, and no more of them than the limit.
func entries(raw json.RawMessage, limit int) ([]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('[') {
		return nil, false
	}
	var out []json.RawMessage
	for d.More() {
		var entry json.RawMessage
		if len(out) == limit || d.Decode(&entry) != nil {
			return nil, false
		}
		out = append(out, entry)
	}
	return out, len(out) > 0
}

// conversation reads the messages. An error names the number of a message and
// nothing that it holds.
func conversation(raw json.RawMessage) (system string, turns []inference.Message, err error) {
	list, ok := entries(raw, maxMessages)
	if !ok {
		return "", nil, bad("The member messages must be a list of 1 to %d messages.", maxMessages)
	}
	var instructions []string
	for i, entry := range list {
		var m message
		if dataplane.Object(entry, &m) != nil {
			return "", nil, bad("messages[%d] must be an object with a role and a content.", i)
		}
		for _, other := range []json.RawMessage{m.Name, m.Refusal, m.Audio, m.Annotations, m.ToolCalls, m.ToolCallID, m.FunctionCall} {
			if given(other) && string(other) != "[]" {
				return "", nil, bad("messages[%d] has a member besides role and content, which the local model cannot get.", i)
			}
		}
		text, ok := content(m.Content)
		if !ok {
			return "", nil, bad("The content of messages[%d] must be a text, or a list of 1 to %d parts of the type text. There are no images, no audio and no files.", i, maxParts)
		}
		switch m.Role {
		case "system":
			if len(turns) > 0 {
				return "", nil, bad("messages[%d] is a system message after another message. The local model gets one instruction, before the conversation.", i)
			}
			instructions = append(instructions, text)
		case "user", "assistant":
			turns = append(turns, inference.Message{Role: inference.Role(m.Role), Text: text})
		default:
			return "", nil, bad("The role of messages[%d] must be system, user or assistant.", i)
		}
	}
	if len(turns) == 0 || turns[len(turns)-1].Role != inference.RoleUser {
		return "", nil, bad("The last message must have the role user: the local model would go on with an answer that is already there.")
	}
	return strings.Join(instructions, "\n\n"), turns, nil
}

// content is the text of a message, which cannot be empty.
func content(raw json.RawMessage) (string, bool) {
	var text string
	if given(raw) && raw[0] == '"' {
		err := json.Unmarshal(raw, &text)
		return text, err == nil && text != ""
	}
	parts, ok := entries(raw, maxParts)
	for _, entry := range parts {
		var part struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if dataplane.Object(entry, &part) != nil || part.Type != "text" {
			return "", false
		}
		text += part.Text
	}
	return text, ok && text != ""
}

// completion is the official createChatCompletionResponse. It has no results of
// a content filter, because none ran.
func completion(model string, now time.Time, result inference.Result) map[string]any {
	reason := "stop"
	if result.Stop == inference.StopLength {
		reason = "length"
	}
	return map[string]any{
		"id": "chatcmpl-" + strings.ReplaceAll(arm.NewID(), "-", ""), "object": "chat.completion", "created": now.Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "finish_reason": reason, "logprobs": nil,
			"message": map[string]any{"role": "assistant", "content": result.Text, "refusal": nil}}},
		"usage": map[string]any{"prompt_tokens": result.InputTokens, "completion_tokens": result.OutputTokens, "total_tokens": result.InputTokens + result.OutputTokens},
	}
}
