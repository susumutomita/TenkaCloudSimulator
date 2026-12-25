"""Azure OpenAI: chat completions of a deployment, answered by a fake Ollama.

FakeOllama is a test double of the local backend: no real model runs, and no
answer is judged. Team a maps the model gpt-4o to it, team b starts without a
backend. The script checks what the backend receives, the refusals, a restart,
the second team, the deletion, and that no file of the simulator holds the prompt
or the answer.
"""
import json
from pathlib import Path
import tempfile
import urllib.error
import urllib.request

from aws_catalog import Team
from azure_catalog_fixtures import client as management
from azure_data import GROUP, outsider
from bedrock_runtime import REPLY, FakeOllama

ACCOUNT = 'account-1'
PROMPT = 'synthetic-azure-question-5c1d'
KEY = 'local.azure-openai.gpt-4o'


def flags(url):
    return ['--bedrock-runtime-backend', 'ollama', '--bedrock-ollama-url', url, '--bedrock-model', KEY + '=synthetic:latest', '--bedrock-model', 'local.azure-openai.gpt-4.1=missing:latest']


def deploy(team, name, model):
    openai = management(team, 'cognitiveservices')
    openai.accounts.begin_create(GROUP, ACCOUNT, {'location': 'eastus', 'kind': 'OpenAI', 'sku': {'name': 'S0'}, 'properties': {}}).result()
    openai.deployments.begin_create_or_update(GROUP, ACCOUNT, name, {
        'sku': {'name': 'Standard', 'capacity': 1}, 'properties': {'model': {'format': 'OpenAI', 'name': model, 'version': '2024-08-06'}}}).result()


def ask(team, deployment='chat', status=200, token=None, headers=(), version='2024-10-21', route='chat/completions', **body):
    body = {'messages': [{'role': 'user', 'content': PROMPT}], **body}
    address = f'{team.endpoint}/_simulator/providers/azure-openai/{ACCOUNT}/openai/deployments/{deployment}/{route}?api-version={version}'
    sent = {'Content-Type': 'application/json', **dict(headers)}
    if token != '':
        sent['X-Simulator-Token'] = token or team.token
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    try:
        with opener.open(urllib.request.Request(address, json.dumps(body).encode(), sent), timeout=30) as response:
            code, headers, data = response.status, response.headers, json.load(response)
    except urllib.error.HTTPError as error:
        code, headers, data = error.code, error.headers, json.load(error)
        assert PROMPT not in json.dumps(data), data
    assert code == status, (code, data)
    if status == 200:
        assert headers['X-Simulator-Inference'] == 'local-model'
    return data


def main():
    ollama = FakeOllama()
    with tempfile.TemporaryDirectory(prefix='tcsim-openai-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-openai-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        try:
            a.start(flags(ollama.url))
            b.start()
            for team in (a, b):
                management(team, 'resources').resource_groups.create_or_update(GROUP, {'location': 'eastus'})
            deploy(a, 'chat', 'gpt-4o')
            answer = ask(a, max_tokens=50, temperature=0.2, messages=[{'role': 'system', 'content': 'Be short.'}, {'role': 'user', 'content': PROMPT}])
            choice, = answer['choices']
            assert choice['message'] == {'role': 'assistant', 'content': f'{REPLY}:{PROMPT}', 'refusal': None} and choice['finish_reason'] == 'stop', answer
            assert answer['model'] == 'gpt-4o-2024-08-06' and answer['usage'] == {'prompt_tokens': 6, 'completion_tokens': 4, 'total_tokens': 10}, answer
            (where, sent), = ollama.requests
            assert where == '/api/chat' and sent == {
                'model': 'synthetic:latest', 'stream': False, 'options': {'num_predict': 50, 'temperature': 0.2},
                'messages': [{'role': 'system', 'content': 'Be short.'}, {'role': 'user', 'content': PROMPT}]}, sent

            for refusal in ({'stream': True}, {'tools': []}, {'n': 2}, {'messages': []}):
                ask(a, status=400, **refusal)
            ask(a, status=400, version='2020-01-01')
            ask(a, status=501, route='embeddings')
            ask(a, 'other', status=404)
            ask(a, status=401, headers={'api-key': 'dummy'})
            ask(a, status=401, token='')
            ask(a, status=401, token=b.token)
            ask(a, status=403, token=outsider(a))
            deploy(a, 'unmapped', 'gpt-4')
            assert 'local.azure-openai.gpt-4=' in ask(a, 'unmapped', status=503)['error']['message']
            deploy(a, 'missing', 'gpt-4.1')
            assert len(ollama.requests) == 1, 'a refused request reached the backend'
            ask(a, 'missing', status=503)

            assert not list(management(b, 'cognitiveservices').accounts.list())
            ask(b, status=404)
            deploy(b, 'chat', 'gpt-4o')
            assert '--bedrock-runtime-backend' in ask(b, status=503)['error']['message']

            a.stop()
            a.start(flags(ollama.url))
            ask(a)
            ollama.close()
            ask(a, status=503)
            management(a, 'cognitiveservices').accounts.begin_delete(GROUP, ACCOUNT).result()
            ask(a, status=404)
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
        for file in (p for root in (a_dir, b_dir) for p in Path(root).rglob('*') if p.is_file()):
            data = file.read_bytes()
            assert PROMPT.encode() not in data and REPLY.encode() not in data, f'{file.name} holds the conversation'
    print('Azure OpenAI chat completions passed on a fake Ollama')


if __name__ == '__main__':
    main()
