# Azure OpenAI

Part of [#316](https://github.com/susumutomita/TenkaCloudSimulator/issues/316). An Azure OpenAI account has deployments, and a deployment answers chat completions with a model that runs on your own machine.

It is **off by default**. The operator chooses the local backend and maps each model name. Without them the answer is `503`. There is no cloud model and no made-up answer. The simulator does not store or log prompts and answers.

## Start

Azure OpenAI uses the backend of [Bedrock Runtime](bedrock-runtime.md), with the same flags, time limit and number of simultaneous requests. Install [Ollama](https://ollama.com/) and pull a model yourself. Then map the Azure model name in lower case, after `local.azure-openai.`:

```sh
./dist/tenkacloud-simulator --state ./practice.db --token-file ./simulator-token \
  --bedrock-runtime-backend ollama \
  --bedrock-model local.azure-openai.gpt-4o=llama3.2:3b
```

Such a key is also a Bedrock model ID. An AWS identity of the simulator whose policy allows `bedrock:InvokeModel` on it can call the same local model through Bedrock Runtime.

## Connect

1. Create an account and a deployment through [Azure Resource Manager](azure-catalog.md), `Microsoft.CognitiveServices` `2025-09-01`. The account has the kind `OpenAI` and the SKU `S0`. The deployment names the model.
2. Use the endpoint `http://127.0.0.1:<port>/_simulator/providers/azure-openai/<account>`.
3. Send the header `X-Simulator-Token` and `api-version=2024-10-21`.

```python
from openai import AzureOpenAI, DefaultHttpxClient

client = AzureOpenAI(
    azure_endpoint='http://127.0.0.1:4566/_simulator/providers/azure-openai/my-account',
    api_version='2024-10-21',
    azure_ad_token='not-checked',
    default_headers={'X-Simulator-Token': token},
    http_client=DefaultHttpxClient(trust_env=False),  # no proxy of the environment gets the token
)
answer = client.chat.completions.create(model='my-deployment', messages=[{'role': 'user', 'content': 'Hello'}])
print(answer.choices[0].message.content)
```

Only the configured Azure owner (`--cloud-storage-owner`) may call. The simulator makes no keys: `listKeys` is `501`, and a request with the header `api-key` is refused with `401`, so do not set `api_key` or the environment variable `AZURE_OPENAI_API_KEY`. The simulator does not read the bearer token.

## What works

- `POST /openai/deployments/{deployment-id}/chat/completions` with messages of the roles `system`, `user` and `assistant`, in text or in parts of the type `text`.
- `temperature`, `top_p`, and `max_tokens` or `max_completion_tokens`. `user` is accepted and not used.
- `finish_reason` is `stop` or `length`. The numbers in `usage` are those of the local model.

The member `model` of an answer names the model and version of the deployment, as in Azure. The header `X-Simulator-Inference: local-model` says that another model wrote the text.

## Limits

| Item | Limit |
| --- | --- |
| Accounts and deployments | 10 accounts with 32 deployments each |
| Request | 1 MiB, 500 messages, 64 parts in a message |
| Answer | 8,192 tokens. 1,024 when the request sets no number |
| Time and simultaneous requests | Those of the operator, `--bedrock-runtime-timeout` and `--bedrock-runtime-concurrency`. `408` and `429` after them |

A local model can have a shorter context than the model that the deployment names. Ollama can leave out the start of a longer conversation without an error.

## What is refused

- `400` with the name of the member: `stream`, `tools`, `tool_choice`, `functions`, `response_format` other than `text`, `stop`, `seed`, `n` over 1, penalties, `logit_bias`, `logprobs` and `data_sources`.
- `400`: images and other parts, names of participants, a system message after another message, and a conversation that does not end with the user.
- `501`: embeddings, images, audio, files, assistants, responses, batches, and the addresses below `/openai/v1`.
- Other kinds of Azure AI services, content filters, projects, fine-tuned models and provisioned throughput. The capacity of a deployment is stored, but no quota is applied.

## Test

`test/e2e/azure_openai.py` calls the built simulator with a fake Ollama, so it does not judge the answers of a real model. `test/e2e/azure_catalog_fixtures/Microsoft.CognitiveServices.json` calls the operations of accounts and deployments with the official client.
