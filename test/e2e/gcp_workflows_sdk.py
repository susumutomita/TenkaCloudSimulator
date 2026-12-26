"""Workflows and Workflow Executions through the official Google client.

google-api-python-client with its pinned discovery documents deploys workflows
and runs them on two real binaries. An execution that waits goes on after a
restart and keeps what it did before. Another identity and another team see
nothing. No Google account, network or billing.
"""
import json
import tempfile
import time

from googleapiclient.errors import HttpError

from aws_catalog import Team
from gcp_catalog_fixtures import client

PARENT = 'projects/tenkacloud-local/locations/us-central1'
ORDERS = '''
main:
  params: [args]
  steps:
    - init:
        assign:
          - total: 0
          - failures: 0
          - ticket: ${uuid.generate()}
    - prices:
        parallel:
          shared: [total]
          for:
            value: item
            in: ${args.items}
            steps:
              - price:
                  call: price_of
                  args: {item: "${item}"}
                  result: price
              - add:
                  assign:
                    - total: ${total + price}
    - pay:
        try:
          steps:
            - count:
                assign:
                  - failures: ${failures + 1}
            - refuse:
                switch:
                  - condition: ${failures < 3}
                    raise: {code: 503, message: busy}
        retry:
          predicate: ${http.default_retry_predicate}
          max_retries: 3
          backoff: {initial_delay: 0.2, max_delay: 1, multiplier: 2}
    - check:
        try:
          raise: {code: 404, message: "no stock"}
        except:
          as: e
          steps:
            - only_known:
                switch:
                  - condition: ${e.code != 404}
                    raise: ${e}
    - wait:
        call: sys.sleep
        args: {seconds: "${args.seconds}"}
    - done:
        return: {total: "${total}", failures: "${failures}", ticket: "${ticket}", region: "${sys.get_env(\\"GOOGLE_CLOUD_LOCATION\\")}", shop: "${sys.get_env(\\"SHOP\\")}"}
price_of:
  params: [item, tax: 1]
  steps:
    - result:
        return: ${item.price * item.count + tax}
'''
BROKEN = '- a:\n    call: http.get\n    args: {url: "https://example.com"}\n'


def refused(request):
    try:
        request.execute(num_retries=0)
    except HttpError as error:
        reply = json.loads(error.content)['error']
        return reply['code'], reply['status'], reply['message']
    raise AssertionError('the call succeeded')


class Workflows:
    def __init__(self, team, token=None):
        self.workflows = client(team, {'api': 'workflows.v1'}, token).projects().locations().workflows()
        self.operations = client(team, {'api': 'workflows.v1'}, token).projects().locations().operations()
        self.executions = client(team, {'api': 'workflowexecutions.v1'}, token).projects().locations().workflows().executions()

    def deploy(self, name, source, **members):
        operation = self.workflows.create(parent=PARENT, workflowId=name, body={'sourceContents': source, **members}).execute()
        assert operation['done'] and self.operations.get(name=operation['name']).execute() == operation, operation
        return operation['response']

    def start(self, name, argument=None):
        body = {} if argument is None else {'argument': json.dumps(argument)}
        return self.executions.create(parent=f'{PARENT}/workflows/{name}', body=body).execute()['name']

    def until(self, name, done, seconds=20):
        deadline = time.monotonic() + seconds
        while time.monotonic() < deadline:
            execution = self.executions.get(name=name).execute()
            if done(execution):
                return execution
            time.sleep(0.1)
        raise AssertionError(execution)

    def steps(self, name):
        return self.executions.stepEntries().list(parent=name).execute().get('stepEntries', [])


def run():
    with tempfile.TemporaryDirectory(prefix='tcsim-flow-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-flow-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            flows = Workflows(a)
            capability = a.control('GET', '/_simulator/v1/capabilities')['gcpWorkflows']
            assert 'projects.locations.workflows.create' in capability['methods'] and 'projects.locations.workflows.executions.cancel' in capability['executionsMethods'], capability

            # The source is built when it is deployed.
            code, status, message = refused(flows.workflows.create(parent=PARENT, workflowId='broken', body={'sourceContents': BROKEN}))
            assert (code, status) == (400, 'INVALID_ARGUMENT') and 'step a' in message and 'http.get' in message, message
            workflow = flows.deploy('orders', ORDERS, userEnvVars={'SHOP': 'north'}, labels={'team': 'a'})
            assert workflow['state'] == 'ACTIVE' and workflow['revisionId'].startswith('000001-'), workflow
            assert refused(flows.workflows.create(parent=PARENT, workflowId='orders', body={'sourceContents': ORDERS}))[:2] == (409, 'ALREADY_EXISTS')

            # An execution goes on in the wait where a restart found it.
            items = [{'price': 10, 'count': 2}, {'price': 5, 'count': 1}]
            name = flows.start('orders', {'items': items, 'seconds': 4})
            flows.until(name, lambda x: x.get('status', {}).get('currentSteps') == [{'routine': 'main', 'step': 'wait'}])
            before = flows.steps(name)
            other = flows.start('orders', {'items': items, 'seconds': 3000})
            a.stop()
            a.start()
            flows = Workflows(a)
            result = json.loads(flows.until(name, lambda x: x['state'] == 'SUCCEEDED')['result'])
            assert result.pop('ticket') and result == {'total': 27, 'failures': 3, 'region': 'us-central1', 'shop': 'north'}, result
            after = flows.steps(name)
            assert [(s['step'], s['createTime']) for s in after[:len(before)]] == [(s['step'], s['createTime']) for s in before]
            assert after[-1]['step'] == 'done' and {s['state'] for s in after} == {'STATE_SUCCEEDED', 'STATE_FAILED'}, after

            # Cancel, a failure with its place, another revision.
            cancelled = flows.executions.cancel(name=other, body={}).execute()
            assert cancelled['state'] == 'CANCELLED' and cancelled['endTime'], cancelled
            assert refused(flows.executions.cancel(name=other, body={}))[:2] == (400, 'FAILED_PRECONDITION')
            failed = flows.until(flows.start('orders', {'items': 7}), lambda x: x['state'] == 'FAILED')
            assert failed['error']['stackTrace']['elements'][0]['step'] == 'prices' and json.loads(failed['error']['payload'])['tags'] == ['TypeError'], failed
            changed = flows.workflows.patch(name=workflow['name'], updateMask='sourceContents', body={'sourceContents': '- r:\n    return: 2\n'}).execute()
            assert changed['response']['revisionId'].startswith('000002-') and changed['response']['labels'] == {'team': 'a'}, changed
            assert flows.until(flows.start('orders'), lambda x: x['state'] == 'SUCCEEDED')['result'] == '2'
            executions = flows.executions.list(parent=workflow['name'], pageSize=3).execute()
            assert len(executions['executions']) == 3 and executions['nextPageToken'] and 'argument' not in executions['executions'][0], executions

            # Another identity and another team.
            a.control('PUT', '/_simulator/v1/iam/principals/gcp-outsider/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
            guest = a.control('POST', '/_simulator/v1/access', {'Principal': 'gcp-outsider'})['AccessToken']
            assert refused(Workflows(a, guest).workflows.list(parent=PARENT))[:2] == (403, 'PERMISSION_DENIED')
            assert refused(Workflows(a, guest).executions.create(parent=workflow['name'], body={}))[:2] == (403, 'PERMISSION_DENIED')
            assert 'gcpWorkflows' not in a.control('GET', '/_simulator/v1/capabilities', token=guest)
            assert Workflows(b).workflows.list(parent=PARENT).execute() == {}

            # What a delete leaves.
            flows.workflows.delete(name=workflow['name']).execute()
            assert refused(flows.executions.get(name=name))[:2] == (404, 'NOT_FOUND')
            a.stop()
            a.start()
            assert Workflows(a).workflows.list(parent=PARENT).execute() == {}
            print('workflows: deploy, run, wait over a restart, retry, cancel, revisions, refusals and delete ok')
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()


if __name__ == '__main__':
    run()
