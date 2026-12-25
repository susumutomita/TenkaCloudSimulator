package openai

import "github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"

var operations = []dataplane.Operation{{
	ID: "ChatCompletions_Create", Method: "POST", Path: "/{account}/openai/deployments/{deployment-id}/chat/completions", Query: []string{"api-version"},
	Body: map[string]any{"messages": []any{map[string]any{"role": "user", "content": "Hello"}}, "max_tokens": 100},
}}

// Reference is the OpenAPI document of the service below base.
func Reference(base string) map[string]any {
	return dataplane.Reference("Azure OpenAI", APIVersion, base,
		"Replace {account} with the name of an account of kind OpenAI that was created through Azure Resource Manager. No keys exist. A local model of the operator answers, or the request fails.", operations)
}

// Operations are the official names of the served operations.
func Operations() []string { return []string{operations[0].ID} }

// Bounds are the limits of the service in the simulator, for its users.
var Bounds = []string{
	"A chat completion is answered by the local model that the operator mapped to the name of the deployment's model, for example --bedrock-model " + MappingPrefix + "gpt-4o=llama3.2:3b. Without a backend or a mapping the answer is 503. There is no cloud model and no made-up answer.",
	"The answer names the model of the deployment, and the header X-Simulator-Inference: local-model says that another model wrote it. The numbers of tokens are those of the local model.",
	"Prompts and answers are not stored and not logged.",
	"Text only, one answer, without streaming, tools, functions, response formats, stop sequences, seed, penalties, log probabilities or data sources; each of them is refused by name. System messages come first, and the last message is from the user.",
	"1 MiB for a request, 500 messages with 64 parts each, and 8192 tokens for an answer, 1024 when the request sets no number. The time and the number of simultaneous requests are those of the operator's Bedrock Runtime settings, which share the backend.",
	"Only the configured local Azure owner may call. The simulator makes no keys and refuses the header api-key; it does not read a bearer token.",
	"No embeddings, completions of the older kind, images, audio, assistants, responses, batches, files, fine-tuning, content filters or quotas.",
}
