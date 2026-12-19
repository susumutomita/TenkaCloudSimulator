"""Drive Amazon Bedrock AgentCore runtimes, versions and endpoints.

Run by hand against the built binary (no CI step runs it):
python -B test/e2e/agentcore_runtimes.py
"""
import os
import re
import tempfile
import time
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team

ROLE = 'arn:aws:iam::000000000000:role/agentcore-local'
ARTIFACT = {'containerConfiguration': {'containerUri': '000000000000.dkr.ecr.us-east-1.amazonaws.com/agents/support:v1'}}
NETWORK = {'networkMode': 'PUBLIC'}


def until(read, field, value):
    deadline = time.monotonic() + 15
    while True:
        result = read()
        if result[field] == value:
            return result
        assert time.monotonic() < deadline, (field, value, result)
        time.sleep(0.25)


def refused(code, status, call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return
    raise AssertionError('expected ' + code)


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('bedrock-agentcore-control')
            created = sdk.create_agent_runtime(agentRuntimeName='support_agent', agentRuntimeArtifact=ARTIFACT, roleArn=ROLE,
                                               networkConfiguration=NETWORK, tags={'team': 'support'})
            runtime = created['agentRuntimeId']
            assert created['status'] == 'CREATING' and created['agentRuntimeVersion'] == '1', created
            until(lambda: sdk.get_agent_runtime(agentRuntimeId=runtime), 'status', 'READY')
            identity = created['workloadIdentityDetails']['workloadIdentityArn']
            assert sdk.get_workload_identity(name=runtime)['workloadIdentityArn'] == identity
            sdk.create_agent_runtime_endpoint(agentRuntimeId=runtime, name='prod')
            until(lambda: sdk.get_agent_runtime_endpoint(agentRuntimeId=runtime, endpointName='prod'), 'status', 'READY')
            updated = sdk.update_agent_runtime(agentRuntimeId=runtime, agentRuntimeArtifact=ARTIFACT, roleArn=ROLE,
                                               networkConfiguration=NETWORK, description='second')
            assert updated['agentRuntimeVersion'] == '2', updated
            refused('ConflictException', 409, sdk.update_agent_runtime, agentRuntimeId=runtime, agentRuntimeArtifact=ARTIFACT,
                    roleArn=ROLE, networkConfiguration=NETWORK)
            default = until(lambda: sdk.get_agent_runtime_endpoint(agentRuntimeId=runtime, endpointName='DEFAULT'), 'status', 'READY')
            prod = sdk.get_agent_runtime_endpoint(agentRuntimeId=runtime, endpointName='prod')
            assert default['liveVersion'] == '2' and prod['liveVersion'] == '1', (default, prod)
            refused('ValidationException', 400, sdk.delete_agent_runtime_endpoint, agentRuntimeId=runtime, endpointName='DEFAULT')
            refused('ResourceNotFoundException', 404, team.client('bedrock-agentcore-control', region='ap-northeast-1').get_agent_runtime, agentRuntimeId=runtime)
            # The state survives a restart of the binary.
            team.stop()
            team.start()
            sdk = team.client('bedrock-agentcore-control')
            assert [v['agentRuntimeVersion'] for v in sdk.list_agent_runtime_versions(agentRuntimeId=runtime)['agentRuntimes']] == ['2', '1']
            with sync_playwright() as pw, pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
                outside, errors = [], []

                def guard(route):
                    parts = urlsplit(route.request.url)
                    if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
                        route.continue_()
                    else:
                        outside.append(parts.hostname)
                        route.abort()
                ctx.route('**/*', guard)
                assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
                page = ctx.new_page()
                page.on('pageerror', lambda error: errors.append(str(error)))
                page.goto(team.endpoint + '/_simulator/console/#/catalog')
                choose(page, 'Catalog service', 'Amazon Bedrock AgentCore Control')
                expect(page.get_by_text('support_agent', exact=True)).to_be_visible()
                page.get_by_label('Runtime name').fill('console_agent')
                page.get_by_label('Container image URI').fill('000000000000.dkr.ecr.us-east-1.amazonaws.com/agents/console:v1')
                page.get_by_label('Execution role ARN').fill(ROLE)
                page.get_by_role('button', name='Create runtime', exact=True).click()
                expect(page.get_by_text('console_agent', exact=True)).to_be_visible()
                page.get_by_role('radio', name='support_agent', exact=True).check()
                expect(page.get_by_role('cell', name='prod', exact=True)).to_be_visible()
                page.get_by_role('button', name='Move to latest', exact=True).click()
                expect(page.get_by_role('button', name='Move to latest', exact=True)).to_be_disabled()
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not outside and not errors, (outside, errors)
                ctx.close()
            prod = until(lambda: sdk.get_agent_runtime_endpoint(agentRuntimeId=runtime, endpointName='prod'), 'status', 'READY')
            assert prod['liveVersion'] == '2', prod
            names = sorted(r['agentRuntimeName'] for r in sdk.list_agent_runtimes()['agentRuntimes'])
            assert names == ['console_agent', 'support_agent'], names
            for item in sdk.list_agent_runtimes()['agentRuntimes']:
                until(lambda: sdk.get_agent_runtime(agentRuntimeId=item['agentRuntimeId']), 'status', 'READY')
                assert sdk.delete_agent_runtime(agentRuntimeId=item['agentRuntimeId'])['status'] == 'DELETING'
            assert sdk.list_agent_runtimes()['agentRuntimes'] == []
            assert sdk.list_workload_identities()['workloadIdentities'] == []
        finally:
            team.stop()
    print('AgentCore runtime versions, DEFAULT and pinned endpoints, refusals, Region isolation, restart, console create/move and cleanup passed.')


if __name__ == '__main__':
    main()
