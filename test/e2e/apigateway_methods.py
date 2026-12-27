"""Opt-in #1039 check against a disposable, loopback-only AWS Emulator.

Run test/e2e/apigateway_methods.py with the absolute path to its port directory.
Both simulator runs use the same emulator. Only the Cedar policy changes.
"""
import argparse
from contextlib import closing
import json
from pathlib import Path
import secrets
import tempfile
import time
from urllib.parse import urlsplit

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team, refused


AWS = 'permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource);\n'
TENKA = ''.join(f'''
forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::ApiGateway::{kind}");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::ApiGateway::{kind}");
''' for kind in ('Method', 'Resource'))


def client(team, service):
    # Ordinary operator SigV4 selects the delegated services. Team.client's
    # simulator token header would select the native CloudFormation engine.
    sdk = team.sdk.client(service, region_name='us-east-1', endpoint_url=team.endpoint,
                          aws_access_key_id='TCSIMOPERATOR', aws_secret_access_key=team.token,
                          config=Config(retries={'max_attempts': 0}, proxies={}))

    def loopback(request, **kwargs):
        assert urlsplit(request.url).netloc == f'127.0.0.1:{team.port}'

    sdk.meta.events.register('before-send.*.*', loopback)
    return sdk


def template(path, unrelated=False, changed=False):
    integration = {'Type': 'MOCK',
                   'RequestTemplates': {'application/json': '{"statusCode": 400}' if changed else '{"statusCode": 200}'},
                   'IntegrationResponses': [{'StatusCode': '200'}]}
    if changed:
        integration['IntegrationResponses'].append({'StatusCode': '400', 'SelectionPattern': '4..'})
    resources = {
        'Api': {'Type': 'AWS::ApiGateway::RestApi', 'Properties': {
            'Name': 'library', 'EndpointConfiguration': {'Types': ['REGIONAL']}}},
        'Path': {'Type': 'AWS::ApiGateway::Resource', 'Properties': {
            'RestApiId': {'Ref': 'Api'}, 'ParentId': {'Fn::GetAtt': ['Api', 'RootResourceId']}, 'PathPart': path}},
        'Read': {'Type': 'AWS::ApiGateway::Method', 'Properties': {
            'RestApiId': {'Ref': 'Api'}, 'ResourceId': {'Ref': 'Path'}, 'HttpMethod': 'GET',
            'AuthorizationType': 'NONE', 'Integration': integration,
            'MethodResponses': [{'StatusCode': item['StatusCode']} for item in integration['IntegrationResponses']]}},
    }
    if unrelated:
        resources['Topic'] = {'Type': 'AWS::SNS::Topic', 'Properties': {'DisplayName': 'New titles'}}
    return {'Resources': resources}


def wait(cfn, name, action):
    deadline = time.monotonic() + 120
    while True:
        try:
            status = cfn.describe_stacks(StackName=name)['Stacks'][0]['StackStatus']
        except ClientError as error:
            if action == 'DELETE' and error.response['Error']['Code'] == 'ValidationError':
                return
            raise
        if not status.endswith('_IN_PROGRESS'):
            assert status == action + '_COMPLETE', (action, status)
            return
        assert time.monotonic() < deadline, (action, status)
        time.sleep(0.5)


def check(cfn, gateway, name, wanted, owner):
    assert cfn.get_template(StackName=name)['TemplateBody'] == wanted
    rows = {item['LogicalResourceId']: item for item in
            cfn.list_stack_resources(StackName=name)['StackResourceSummaries']}
    assert rows['Read']['ResourceType'] == owner
    assert ('Topic' in rows) == ('Topic' in wanted['Resources'])
    api, path = (rows[key]['PhysicalResourceId'] for key in ('Api', 'Path'))
    paths = {item['path']: item['id'] for item in gateway.get_resources(restApiId=api)['items']}
    assert {p: value for p, value in paths.items() if p != '/'} == {
        '/' + wanted['Resources']['Path']['Properties']['PathPart']: path}
    method = gateway.get_method(restApiId=api, resourceId=path, httpMethod='GET')
    expected = wanted['Resources']['Read']['Properties']['Integration']
    actual = method['methodIntegration']
    assert actual['type'] == 'MOCK' and actual['requestTemplates'] == expected['RequestTemplates']
    codes = {entry['StatusCode']: entry.get('SelectionPattern') for entry in expected['IntegrationResponses']}
    assert set(method['methodResponses']) == set(codes)
    assert {k: v.get('selectionPattern') for k, v in actual['integrationResponses'].items()} == codes
    return api, path


def exercise(cfn, gateway, managed):
    name = 'library-' + secrets.token_hex(6)
    owner = 'Custom::TenkaApiGatewayMethod' if managed else 'AWS::ApiGateway::Method'

    def update(wanted):
        cfn.update_stack(StackName=name, TemplateBody=json.dumps(wanted))
        wait(cfn, name, 'UPDATE')
        return check(cfn, gateway, name, wanted, owner)

    original = template('books')
    cfn.create_stack(StackName=name, TemplateBody=json.dumps(original))
    try:
        wait(cfn, name, 'CREATE')
        api, path = check(cfn, gateway, name, original, owner)
        new_api, new_path = update(template('titles'))
        assert new_api == api and new_path != path
        if managed:
            # On stock 1.0.1358 the next update rolls back, even if all
            # it does is add an unrelated topic.
            other = template('titles', unrelated=True)
            assert update(other) == (api, new_path)
            added = template('titles', unrelated=True, changed=True)
            assert update(added) == (api, new_path)
            invalid = template('titles', unrelated=True)
            invalid['Resources']['Read']['Properties']['AuthorizationType'] = 'AWS_IAM'
            refused('ValidationError', lambda: cfn.update_stack(StackName=name, TemplateBody=json.dumps(invalid)), 400)
            assert check(cfn, gateway, name, added, owner) == (api, new_path)
            assert update(other) == (api, new_path)
    finally:
        cfn.delete_stack(StackName=name)
        wait(cfn, name, 'DELETE')
    refused('NotFoundException', lambda: gateway.get_rest_api(restApiId=api), 404)


def run(emulator_dir):
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        policy = Path(directory) / 'delegation.cedar'
        for managed in (True, False):
            policy.write_text(AWS + (TENKA if managed else ''))
            try:
                team.start(['--aws-emulator-dir', str(emulator_dir), '--aws-delegation-policy', str(policy)])
                with closing(client(team, 'cloudformation')) as cfn, closing(client(team, 'apigateway')) as gateway:
                    exercise(cfn, gateway, managed)
            finally:
                if team.process is not None and team.process.poll() is None:
                    team.stop()
    print('API Gateway method updates, policy handback and cleanup passed.')


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('emulator_dir', type=Path)
    run(parser.parse_args().emulator_dir.resolve(strict=True))
