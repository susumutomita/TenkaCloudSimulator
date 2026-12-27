"""Exercise the local GitHub App from the AWS Emulator and an offline build."""
from contextlib import ExitStack, closing
import hashlib
import json
from pathlib import Path
import re
import secrets
import shlex
import subprocess
import tempfile
import time
from urllib.parse import urlsplit

from botocore.config import Config

from apigateway_methods import wait as wait_stack
from aws_catalog import BINARY, local_sdk_session
from codebuild_s3_download import IMAGE

POLICY = '''permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource);
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"codebuild");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"codebuild");
permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"sts.assumed-roles");
forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::Lambda::Function");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::Lambda::Function");
'''

HANDLER = """
exports.handler = async event => {
    const response = await fetch('https://api.github.com/installation/repositories', {
        headers: {Authorization: 'Bearer ' + event.token}, redirect: 'error'
    });
    if (response.status !== 200) throw new Error('Repository list: ' + response.status);
    return (await response.json()).repositories.map(repo => repo.full_name);
};
"""

# The helper reads the installation token from the build's parameter-store
# variable. Neither the helper file nor the clone URL contains the token.
CLONE = r"""
const fs = require('node:fs');
const {spawnSync} = require('node:child_process');
const ask = process.cwd() + '/askpass';
fs.writeFileSync(ask, '#!/bin/sh\nprintf "%s\\n" "$APP_TOKEN"\n', {mode: 0o700});
function clone(repo, dir) {
    const url = 'https://x-access-token@github.com/' + repo + '.git';
    return spawnSync('git', ['-c', 'http.followRedirects=false', 'clone', '--quiet', url, dir], {
        encoding: 'utf8', env: {...process.env, GIT_ASKPASS: ask, GIT_TERMINAL_PROMPT: '0',
            GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null', LC_ALL: 'C'}
    });
}
if (clone(process.env.ALLOWED, 'books').status !== 0) throw new Error('Allowed clone failed');
const denied = clone(process.env.FORBIDDEN, 'other');
if (denied.status !== 128 || !/returned error: 404|repository .* not found/i.test(denied.stderr)
    || fs.existsSync('other/.git'))
    throw new Error('Expected the sibling repository to be hidden');
process.stdout.write(require('node:crypto').createHash('sha256').update(fs.readFileSync('books/sample.txt')).digest('hex'));
"""


def check_guests(emulator_dir, engine, image, endpoint, ca, token, owner, repo, other, expected):
    if not re.fullmatch(r'https://127\.0\.0\.1:\d+', endpoint):
        raise ValueError('Guest routes require a local HTTPS endpoint')
    with tempfile.TemporaryDirectory() as temp, ExitStack() as cleanup:
        root = Path(temp)
        sdk, operator, policy = root / 'sdk', root / 'operator', root / 'delegation.cedar'
        policy.write_text(POLICY)
        process = cleanup.enter_context(subprocess.Popen(
            [str(BINARY), '--listen', '127.0.0.1:0', '--state', ':memory:', '--token-file', str(operator),
             '--aws-sdk-dir', str(sdk), '--aws-emulator-dir', str(emulator_dir),
             '--aws-delegation-policy', str(policy), '--aws-lambda-host', 'api.github.com=' + endpoint,
             '--aws-lambda-host', 'github.com=' + endpoint, '--aws-lambda-host-ca', str(ca),
             '--build-engine', str(engine), '--build-image', IMAGE + '=' + image,
             '--build-host', f'github.com={endpoint},{ca}', '--build-host', f'api.github.com={endpoint},{ca}'],
            cwd=root, stdout=subprocess.PIPE, text=True,
            env={'HOME': temp, 'PATH': '/nonexistent'}))
        cleanup.callback(process.terminate)
        for line in process.stdout:
            match = re.fullmatch(r'AWS simulation endpoint (https://127\.0\.0\.1:\d+)', line.strip())
            if match:
                break
        else:
            raise RuntimeError('no local simulator endpoint')
        origin = match.group(1)
        session = local_sdk_session()

        def local(request, **kwargs):
            assert urlsplit(request.url)[:2] == urlsplit(origin)[:2]

        def client(service):
            c = session.client(service, region_name='us-east-1', endpoint_url=origin, verify=str(sdk / 'ca.pem'),
                               aws_access_key_id='TCSIMOPERATOR', aws_secret_access_key=operator.read_text().strip(),
                               config=Config(retries={'max_attempts': 0}, proxies={}))
            c.meta.events.register('before-send.*.*', local)
            return cleanup.enter_context(closing(c))

        name = 'library-' + secrets.token_hex(6)
        allowed, forbidden = f'{owner}/{repo}', f'{owner}/{other}'
        check_lambda(client, cleanup, name, token, allowed, forbidden)
        check_clone(client, cleanup, name, token, allowed, forbidden, expected)
    assert process.returncode == 0, 'simulator shutdown failed'


def check_lambda(client, cleanup, name, token, allowed, forbidden):
    cfn = client('cloudformation')
    trust = {'Version': '2012-10-17', 'Statement': [{
        'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'Service': 'lambda.amazonaws.com'}}]}
    template = {'Resources': {
        'Role': {'Type': 'AWS::IAM::Role', 'Properties': {'AssumeRolePolicyDocument': trust}},
        'ListRepos': {'Type': 'AWS::Lambda::Function', 'Properties': {
            'FunctionName': name, 'Role': {'Fn::GetAtt': ['Role', 'Arn']}, 'Runtime': 'nodejs22.x',
            'Handler': 'index.handler', 'Timeout': 45, 'Code': {'ZipFile': HANDLER}}},
    }}
    cfn.create_stack(StackName=name, TemplateBody=json.dumps(template), Capabilities=['CAPABILITY_IAM'])
    cleanup.callback(wait_stack, cfn, name, 'DELETE')
    cleanup.callback(cfn.delete_stack, StackName=name)
    wait_stack(cfn, name, 'CREATE')
    response = client('lambda').invoke(FunctionName=name, Payload=json.dumps({'token': token}).encode())
    with closing(response['Payload']) as payload:
        assert response['StatusCode'] == 200 and 'FunctionError' not in response, 'repository lookup failed'
        repos = json.loads(payload.read())
    assert isinstance(repos, list) and allowed in repos and forbidden not in repos


def check_clone(client, cleanup, name, token, allowed, forbidden, expected):
    ssm, iam, builds = client('ssm'), client('iam'), client('codebuild')
    caller = client('sts').get_caller_identity()
    parameter = '/' + name + '/installation'
    ssm.put_parameter(Name=parameter, Type='SecureString', Value=token)
    cleanup.callback(ssm.delete_parameter, Name=parameter)
    trust = {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {kind: who}}
        for kind, who in [('Service', 'codebuild.amazonaws.com'), ('AWS', caller['Arn'])]]}
    role = iam.create_role(RoleName=name, AssumeRolePolicyDocument=json.dumps(trust))['Role']['Arn']
    cleanup.callback(iam.delete_role, RoleName=name)
    grant = {'Version': '2012-10-17', 'Statement': [{
        'Effect': 'Allow', 'Action': 'ssm:GetParameter',
        'Resource': f"arn:aws:ssm:us-east-1:{caller['Account']}:parameter{parameter}"}]}
    iam.put_role_policy(RoleName=name, PolicyName='installation', PolicyDocument=json.dumps(grant))
    cleanup.callback(iam.delete_role_policy, RoleName=name, PolicyName='installation')
    spec = {'version': '0.2', 'env': {'variables': {'ALLOWED': allowed, 'FORBIDDEN': forbidden},
                                    'parameter-store': {'APP_TOKEN': parameter}, 'exported-variables': ['DIGEST']},
            'phases': {'build': {'commands': ['DIGEST=$(node -e ' + shlex.quote(CLONE) + ')']}}}
    builds.create_project(name=name, serviceRole=role, artifacts={'type': 'NO_ARTIFACTS'},
                          source={'type': 'NO_SOURCE', 'buildspec': json.dumps(spec)},
                          environment={'type': 'LINUX_CONTAINER', 'image': IMAGE, 'computeType': 'BUILD_GENERAL1_SMALL'},
                          logsConfig={'cloudWatchLogs': {'status': 'DISABLED'}})
    cleanup.callback(builds.delete_project, name=name)
    build = builds.start_build(projectName=name)['build']
    deadline = time.monotonic() + 120
    while not build['buildComplete']:
        if time.monotonic() >= deadline:
            builds.stop_build(id=build['id'])
            raise AssertionError('Timed out waiting for the clone')
        time.sleep(0.5)
        build, = builds.batch_get_builds(ids=[build['id']])['builds']
    assert build['buildStatus'] == 'SUCCEEDED', [(p['phaseType'], p.get('phaseStatus')) for p in build['phases']]
    assert build['exportedEnvironmentVariables'] == [{'name': 'DIGEST', 'value': hashlib.sha256(expected).hexdigest()}]
