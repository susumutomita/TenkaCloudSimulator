"""Built binary + official Anthropic SDK: Claude Platform on AWS.

Two teams, each with its own process, database and token. The SDK gets the
loopback address of the simulator, and a request to any other host fails.
A synthetic Ollama answers the messages. Nothing here contacts Anthropic or AWS
or runs a real model.
"""
import http.server
import json
import os
from pathlib import Path
import signal
import sqlite3
import tempfile
import threading
import time

for name in [name for name in os.environ if name.startswith(('ANTHROPIC_', 'AWS_'))]:
    del os.environ[name]
import anthropic
from anthropic import AnthropicAWS
from aws_catalog import Team

SERVICE = 'aws-external-anthropic'
BODY = b'synthetic-claude-file-4c1e'
MODEL = 'claude-sonnet-4-6'
PROMPT, REPLY = 'synthetic-claude-prompt-77a0', 'synthetic-claude-reply-b3d2'


def connect(team, workspace, token=None, region='us-west-2', **options):
    def loopback(request):
        assert (request.url.host, request.url.port) == ('127.0.0.1', team.port), 'the SDK left the owned loopback origin'

    client = anthropic.DefaultHttpxClient(trust_env=False, event_hooks={'request': [loopback]})
    return AnthropicAWS(base_url=team.endpoint, http_client=client, aws_region=region, workspace_id=workspace, aws_access_key='TCSIMCATALOG',
                        aws_secret_key='dummy-local-only', max_retries=0, default_headers={'X-Simulator-Token': token or team.token}, **options)


def refused(status, kind, call, code=None):
    try:
        call()
    except anthropic.APIStatusError as error:
        detail = error.body['error']
        assert (error.status_code, detail['type']) == (status, kind), error.body
        assert detail.get('details', {}).get('error_code') == code, error.body
        assert error.request_id == error.body['request_id'] and error.response.headers['x-amzn-requestid']
        return detail['message']
    raise AssertionError('the simulator accepted a call that it must refuse')


class FakeOllama(http.server.BaseHTTPRequestHandler):
    """Answers one local model. The prompt selects a failure or a delay."""
    requests = []

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        self.requests.append(body)
        text = body['messages'][-1]['content']
        if 'slow' in text:
            time.sleep(3)
        status, value = 200, {'model': body['model'], 'message': {'role': 'assistant', 'content': REPLY}, 'done': True, 'done_reason': 'stop', 'prompt_eval_count': 6, 'eval_count': 4}
        if 'fail' in text:
            status, value = 500, {'error': PROMPT}
        data = json.dumps(value).encode()
        try:
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        except OSError:
            pass  # The simulator stopped waiting.

    def log_message(self, *args):
        pass


def workspaces(team):
    client = connect(team, 'wrkspc_unused')
    api = client.organization.workspaces
    assert list(api.list()) == []
    default = list(api.list(include_default=True))[0]
    assert default.name == 'Default' and default.id == list(connect(team, 'x').organization.workspaces.list(include_default=True))[0].id
    refused(400, 'invalid_request_error', lambda: api.update(default.id, name='Other'))
    refused(400, 'invalid_request_error', lambda: api.archive(default.id))
    assert api.update(default.id, tags={'Environment': 'shared'}).tags == {'Environment': 'shared'}

    red = api.create(name='red', tags={'Environment': 'production', 'Owner': 'a'}, display_color='#112233')
    others = [api.create(name='blue %d' % n) for n in range(3)]
    assert (red.name, red.display_color, red.archived_at) == ('red', '#112233', None)
    assert api.update(red.id, name='crimson', tags={'Owner': None}).tags == {'Environment': 'production'}
    assert api.retrieve(red.id).name == 'crimson'
    everything = [red.id] + [w.id for w in others]
    assert [w.id for w in api.list(limit=1)] == everything
    assert [w.id for w in api.list(limit=1, before_id=others[2].id)] == everything[2::-1]
    assert [w.id for w in api.list(ids=[others[1].id, 'wrkspc_absent'])] == [others[1].id]
    archived = api.archive(others[0].id)
    assert archived.archived_at and api.archive(others[0].id).archived_at == archived.archived_at
    assert others[0].id not in [w.id for w in api.list()] and others[0].id in [w.id for w in api.list(include_archived=True)]
    refused(400, 'invalid_request_error', lambda: api.update(others[0].id, name='again'))
    refused(404, 'not_found_error', lambda: connect(team, red.id, region='us-east-1').organization.workspaces.retrieve(red.id))
    for wrong in ({'name': ''}, {'name': 'x', 'display_color': 'red'}, {'name': 'x', 'tags': {'anthropic-x': 'y'}}, {'name': 'x', 'external_key_id': 'k'},
                  {'name': 'x', 'data_residency': {'default_inference_geo': 'us'}}):
        refused(400, 'invalid_request_error', lambda: api.create(**wrong))
    return default, red, others


def files(team, red, blue, archived):
    client = connect(team, red.id)
    first = client.files.upload(file=('notes/one.txt', BODY, 'text/plain'), expires_in_seconds=3600)
    assert (first.filename, first.mime_type, first.size_bytes, first.downloadable) == ('one.txt', 'text/plain', len(BODY), False)
    assert (first.expires_at - first.created_at).total_seconds() == 3600
    second = client.files.upload(file=('two', b'{}'))
    assert second.expires_at is None
    assert [f.id for f in client.files.list(limit=1)] == [second.id, first.id]
    assert [f.id for f in client.files.list(ids=[first.id, 'file_absent'])] == [first.id]
    assert client.files.retrieve_metadata(first.id) == first
    refused(400, 'invalid_request_error', lambda: client.files.download(first.id), 'file_not_downloadable')
    other = connect(team, blue.id)
    assert list(other.files.list()) == []
    refused(404, 'not_found_error', lambda: other.files.retrieve_metadata(first.id))
    refused(404, 'not_found_error', lambda: other.files.delete(first.id))
    refused(400, 'invalid_request_error', lambda: client.files.upload(file=('a:b', b'')))
    refused(400, 'invalid_request_error', lambda: client.files.upload(file=('a', b''), expires_in_seconds=60))
    refused(413, 'request_too_large', lambda: client.files.upload(file=('big', b'0' * (8 * 1024 * 1024 + 1))))
    refused(400, 'invalid_request_error', lambda: connect(team, 'other_id').files.list())
    refused(404, 'not_found_error', lambda: connect(team, 'wrkspc_absent').files.list())
    refused(404, 'not_found_error', lambda: connect(team, red.id, region='us-east-1').files.list())
    refused(400, 'invalid_request_error', lambda: connect(team, archived.id).files.list())
    refused(501, 'api_error', lambda: client.skills.list())
    refused(400, 'invalid_request_error', lambda: client.beta.files.list(betas=['files-api-2025-04-14']))
    key = connect(team, red.id)
    refused(401, 'authentication_error', lambda: AnthropicAWS(base_url=team.endpoint, http_client=key._client, api_key='synthetic', aws_region='us-west-2',
                                                              workspace_id=red.id, max_retries=0, default_headers={'X-Simulator-Token': team.token}).files.list())
    return first, second


def stop(team):
    """Stops the process and returns what it logged."""
    process, team.process = team.process, None
    process.send_signal(signal.SIGTERM)
    _, log = process.communicate(timeout=10)
    assert process.returncode == 0, log
    return log


def messages(team, red, token):
    client = connect(team, red.id)

    def ask(text, client=client, **options):
        return client.messages.create(**{'model': MODEL, 'max_tokens': 64, 'messages': [{'role': 'user', 'content': text}], **options})

    answer = ask(PROMPT, system='Answer briefly.')
    assert (answer.model, answer.stop_reason, answer.content[0].text) == (MODEL, 'end_turn', REPLY)
    assert (answer.usage.input_tokens, answer.usage.output_tokens) == (6, 4)
    assert FakeOllama.requests[-1]['model'] == 'synthetic:latest' and FakeOllama.requests[-1]['messages'][-1]['content'] == PROMPT
    raw = client.messages.with_raw_response.create(model=MODEL, max_tokens=64, messages=[{'role': 'user', 'content': PROMPT}])
    assert raw.headers['x-simulator-inference'] == 'a local ollama model answers, not Claude'
    (model,) = client.models.list()
    assert model.id == MODEL and 'not Claude' in model.display_name and client.models.retrieve(MODEL) == model
    calls = len(FakeOllama.requests)
    refused(404, 'not_found_error', lambda: ask(PROMPT, model='claude-opus-4-6'))
    refused(404, 'not_found_error', lambda: client.models.retrieve('claude-opus-4-6'))
    refused(400, 'invalid_request_error', lambda: ask(PROMPT, stream=True))
    refused(400, 'invalid_request_error', lambda: ask(PROMPT, thinking={'type': 'adaptive'}))
    refused(400, 'invalid_request_error', lambda: ask([{'type': 'image', 'source': {'type': 'url', 'url': 'http://127.0.0.1/a.png'}}]))
    refused(501, 'api_error', lambda: client.messages.count_tokens(model=MODEL, messages=[{'role': 'user', 'content': PROMPT}]))
    refused(501, 'api_error', lambda: client.messages.batches.list())
    refused(403, 'permission_error', lambda: ask(PROMPT, connect(team, red.id, token)))
    assert len(FakeOllama.requests) == calls, 'a refused request reached the local model'
    assert PROMPT not in refused(500, 'api_error', lambda: ask('fail'))
    outcomes = []

    def slow():  # An official client repeats most failures of a server, but not this one.
        outcomes.append(refused(504, 'timeout_error', lambda: ask('slow', client.with_options(max_retries=2))))

    waiting = threading.Thread(target=slow)
    waiting.start()
    time.sleep(0.5)
    refused(529, 'overloaded_error', lambda: ask(PROMPT))  # The only slot is in use.
    waiting.join()
    assert len(outcomes) == 1 and ask(PROMPT).content[0].text == REPLY
    assert sum(request['messages'][-1]['content'] == 'slow' for request in FakeOllama.requests) == 1
    try:
        ask('slow', timeout=0.5)
        raise AssertionError('the client did not give up')
    except anthropic.APITimeoutError:
        time.sleep(0.5)
    assert ask(PROMPT).content[0].text == REPLY, 'a client that left still holds the slot'


def participant(team, name, statements):
    team.control('PUT', '/_simulator/v1/iam/principals/%s/policy' % name, {'Version': '2012-10-17', 'Statement': statements})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def permissions(team, red, blue):
    """A tag condition admits one workspace; everything else is denied before it is looked up."""
    token = participant(team, 'claude-reader', [
        {'Effect': 'Allow', 'Action': [SERVICE + ':ListFiles', SERVICE + ':GetFile', SERVICE + ':GetWorkspace'],
         'Resource': 'arn:aws:%s:us-west-2:000000000000:workspace/*' % SERVICE, 'Condition': {'StringEquals': {'aws:ResourceTag/Environment': 'production'}}},
        {'Effect': 'Allow', 'Action': SERVICE + ':List*', 'Resource': 'arn:aws:%s:*:*:workspace/%s' % (SERVICE, red.id)}])
    reader = connect(team, red.id, token)
    assert len(list(reader.files.list())) == 2 and reader.organization.workspaces.retrieve(red.id).name == 'crimson'
    for call in (lambda: reader.files.upload(file=('a', b'x')), lambda: reader.organization.workspaces.create(name='x'),
                 lambda: reader.organization.workspaces.list(), lambda: reader.organization.workspaces.retrieve(blue.id),
                 lambda: connect(team, blue.id, token).files.list()):
        assert 'IAM evaluation: implicitDeny' in refused(403, 'permission_error', call)
    known = refused(403, 'permission_error', lambda: reader.organization.workspaces.retrieve(blue.id))
    unknown = refused(403, 'permission_error', lambda: reader.organization.workspaces.retrieve('wrkspc_absent'))
    assert known.replace(blue.id, 'wrkspc_absent') == unknown, 'a denial shows whether a workspace exists'
    connect(team, red.id).organization.workspaces.update(red.id, tags={'Environment': 'test'})
    refused(403, 'permission_error', lambda: reader.files.retrieve_metadata('file_absent'))
    return token


def stored(team, value):
    return any(value in path.read_bytes() for path in team.directory.iterdir() if path.name.startswith('state.sqlite'))


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-claude-') as a, tempfile.TemporaryDirectory(prefix='tcsim-claude-') as b:
        team, peer = Team(a), Team(b)
        ollama = http.server.ThreadingHTTPServer(('127.0.0.1', 0), FakeOllama)
        threading.Thread(target=ollama.serve_forever, daemon=True).start()
        try:
            team.start(['--bedrock-runtime-backend', 'ollama', '--bedrock-ollama-url', 'http://127.0.0.1:%d' % ollama.server_port, '--bedrock-runtime-timeout', '2s',
                        '--bedrock-runtime-concurrency', '1', '--claude-platform-model', MODEL + '=synthetic:latest'])
            peer.start()
            default, red, others = workspaces(team)
            first, second = files(team, red, others[1], others[0])
            token = permissions(team, red, others[1])
            messages(team, red, token)
            assert PROMPT.encode() not in stop(team), 'the simulator logged a prompt'
            for text in (PROMPT, REPLY):
                assert not stored(team, text.encode()), 'the simulator stored a prompt or an answer'
            team.start()
            client = connect(team, red.id)
            assert list(client.models.list()) == []
            refused(501, 'api_error', lambda: client.messages.create(model=MODEL, max_tokens=1, messages=[{'role': 'user', 'content': PROMPT}]))
            assert client.organization.workspaces.retrieve(red.id).tags == {'Environment': 'test'}
            assert client.organization.workspaces.retrieve(default.id).tags == {'Environment': 'shared'}
            assert [f.id for f in client.files.list()] == [second.id, first.id]
            assert list(connect(peer, red.id).organization.workspaces.list()) == []
            refused(404, 'not_found_error', lambda: connect(peer, red.id).files.list())
            team.stop()
            with sqlite3.connect(team.database) as database:  # Two hours pass.
                database.execute('UPDATE aws_claude_files SET expires_ms=? WHERE id=?', (int(time.time() * 1000) - 1000, first.id))
            team.start()
            client = connect(team, red.id)
            refused(404, 'not_found_error', lambda: client.files.download(first.id), 'file_expired')
            assert [f.id for f in client.files.list()] == [second.id, first.id], 'the metadata of an expired file stays'
            for file in (first, second):
                assert client.files.delete(file.id).type == 'file_deleted'
            assert list(client.files.list()) == []
            team.stop()
            with sqlite3.connect(team.database) as database:
                assert database.execute('SELECT count(*) FROM aws_claude_files').fetchone() == (0,)
                database.execute('VACUUM')
            assert not stored(team, BODY)
        finally:
            for running in (team, peer):
                if running.process:
                    running.stop()
            ollama.shutdown()
    print('Claude Platform on AWS: passed')


if __name__ == '__main__':
    main()
