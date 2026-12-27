"""Check #929 with a disposable AWS Emulator, local container engine and real guest CLI."""
import argparse
from contextlib import ExitStack, closing
import hashlib
import json
from pathlib import Path
import re
import secrets
import subprocess
import tempfile
import time
from urllib.parse import urlsplit

from botocore.config import Config

from apigateway_methods import wait as wait_stack
from aws_catalog import BINARY, local_sdk_session

IMAGE = 'aws/codebuild/standard:7.0'
POLICY = '''permit (principal == Emulator::"aws", action in [Action::"serve", Action::"provision"], resource);
forbid (principal == Emulator::"aws", action == Action::"serve", resource == Service::"codebuild");
permit (principal == Emulator::"tenka", action == Action::"serve", resource == Service::"codebuild");
permit (principal == Emulator::"aws", action == Action::"expose", resource == Feature::"sts.assumed-roles");
forbid (principal == Emulator::"aws", action == Action::"provision", resource == ResourceType::"AWS::StepFunctions::StateMachine");
permit (principal == Emulator::"tenka", action == Action::"provision", resource == ResourceType::"AWS::StepFunctions::StateMachine");
'''


def run(emulator_dir, engine, image):
    with tempfile.TemporaryDirectory() as temp, ExitStack() as cleanup:
        root = Path(temp)
        sdk, token, policy = root / 'sdk', root / 'operator', root / 'delegation.cedar'
        policy.write_text(POLICY)
        proc = cleanup.enter_context(subprocess.Popen(
            [str(BINARY), '--listen', '127.0.0.1:0', '--state', ':memory:', '--token-file', str(token),
             '--aws-sdk-dir', str(sdk), '--aws-emulator-dir', str(emulator_dir),
             '--aws-delegation-policy', str(policy), '--build-engine', str(engine),
             '--build-image', IMAGE + '=' + image], cwd=root, stdout=subprocess.PIPE, text=True,
            env={'HOME': temp, 'PATH': '/nonexistent'}))
        cleanup.callback(proc.terminate)
        for line in proc.stdout:
            match = re.fullmatch(r'AWS simulation endpoint (https://127\.0\.0\.1:\d+)', line.strip())
            if match:
                break
        else:
            raise RuntimeError('no local HTTPS endpoint')
        endpoint = match.group(1)
        session = local_sdk_session()

        def local(request, **kwargs):
            assert urlsplit(request.url).netloc == urlsplit(endpoint).netloc

        def client(service):
            c = session.client(service, region_name='us-east-1', endpoint_url=endpoint, verify=str(sdk / 'ca.pem'),
                               aws_access_key_id='TCSIMOPERATOR', aws_secret_access_key=token.read_text().strip(),
                               config=Config(retries={'max_attempts': 0}, proxies={}, s3={'addressing_style': 'path'}))
            c.meta.events.register('before-send.*.*', local)
            return cleanup.enter_context(closing(c))

        exercise(client, cleanup)
    assert proc.returncode == 0, "simulator shutdown failed"


def via_flow(client, cleanup, project, role, expect):
    name = 'transfer-' + project
    cfn, states = client('cloudformation'), client('stepfunctions')
    task = {'Type': 'Task', 'Resource': 'arn:aws:states:::codebuild:startBuild.sync',
            'Parameters': {'ProjectName': project}, 'End': True}
    definition = {'StartAt': 'Build', 'States': {'Build': task}}
    template = {'Resources': {'Flow': {'Type': 'AWS::StepFunctions::StateMachine', 'Properties': {
        'RoleArn': role, 'DefinitionString': json.dumps(definition)}}}}
    cfn.create_stack(StackName=name, TemplateBody=json.dumps(template))
    cleanup.callback(wait_stack, cfn, name, 'DELETE')
    cleanup.callback(cfn.delete_stack, StackName=name)
    wait_stack(cfn, name, 'CREATE')

    flow, = cfn.list_stack_resources(StackName=name)['StackResourceSummaries']
    arn = states.start_execution(stateMachineArn=flow['PhysicalResourceId'], input='{}')['executionArn']
    deadline = time.monotonic() + 120
    while True:
        result = states.describe_execution(executionArn=arn)
        if result['status'] != 'RUNNING':
            break
        if time.monotonic() >= deadline:
            states.stop_execution(executionArn=arn)
            raise AssertionError('Timed out waiting for the build execution')
        time.sleep(0.5)
    assert result['status'] == expect, (result['status'], result.get('error'))
    if expect == 'FAILED':
        assert result['error'] == 'States.TaskFailed', result['error']
    build = json.loads(result['output' if expect == 'SUCCEEDED' else 'cause'])['Build']
    assert build['ProjectName'] == project and build['BuildComplete'] is True
    assert build['BuildStatus'] == expect, build['BuildStatus']
    return build


def buildspec(bucket, key, *, option='', bad_path=False):
    # Keep the failing CLI call in BUILD. Even on failure POST_BUILD reports
    # what actually reached the destination, without printing object bytes.
    copy = f'aws s3 cp s3://{bucket}/{key} copy/data.bin{option} 2>copy.err'
    commands = ['CALLER=$(aws sts get-caller-identity --query Arn --output text)']
    if bad_path:
        commands.append('touch copy')
    commands.append(copy)
    post = [
        'if test -e copy/data.bin; then COPIED=$(sha256sum <copy/data.bin); else COPIED=absent; fi',
        """case "$(cat copy.err)" in
            *"(403)"*) RESULT=denied ;;
            *"(404)"*) RESULT=missing ;;
            *"Unknown options"*) RESULT=option ;;
            *"Not a directory"*|*"File exists"*) RESULT=path ;;
            "") RESULT=ok ;;
            *) RESULT=unexpected ;;
        esac"""]
    return json.dumps({'version': '0.2', 'env': {'exported-variables': ['CALLER', 'COPIED', 'RESULT']},
                       'phases': {'build': {'commands': commands}, 'post_build': {'commands': post}}})


def exercise(client, cleanup):
    iam, s3, builds = client('iam'), client('s3'), client('codebuild')
    caller = client('sts').get_caller_identity()['Arn']
    account = caller.split(':')[4]
    suffix = secrets.token_hex(6)
    bucket = 'local-transfer-' + suffix
    key = 'binary.bin'
    data = bytes(range(256)) * 407
    s3.create_bucket(Bucket=bucket)
    cleanup.callback(s3.delete_bucket, Bucket=bucket)
    s3.put_object(Bucket=bucket, Key=key, Body=data)
    cleanup.callback(s3.delete_object, Bucket=bucket, Key=key)

    def role(name, service, grants):
        trust = {'Version': '2012-10-17', 'Statement': [
            {'Effect': 'Allow', 'Principal': {kind: who}, 'Action': 'sts:AssumeRole'}
            for kind, who in [('Service', service), ('AWS', caller)]]}
        arn = iam.create_role(RoleName=name, AssumeRolePolicyDocument=json.dumps(trust))['Role']['Arn']
        cleanup.callback(iam.delete_role, RoleName=name)
        policy = {'Version': '2012-10-17', 'Statement': [
            {'Effect': 'Allow', 'Action': action, 'Resource': resource} for action, resource in grants]}
        iam.put_role_policy(RoleName=name, PolicyName='transfer', PolicyDocument=json.dumps(policy))
        cleanup.callback(iam.delete_role_policy, RoleName=name, PolicyName='transfer')
        return arn

    bucket_arn = 'arn:aws:s3:::' + bucket

    def project(label, read):
        name = label + '-' + suffix
        # ListBucket lets HeadObject distinguish a missing key from a denied read.
        grants = [('s3:ListBucket', bucket_arn)]
        if read:
            grants.append(('s3:GetObject', bucket_arn + '/*'))
        arn = role(name, 'codebuild.amazonaws.com', grants)
        builds.create_project(name=name, serviceRole=arn, artifacts={'type': 'NO_ARTIFACTS'},
                              source={'type': 'NO_SOURCE', 'buildspec': buildspec(bucket, key)},
                              environment={'type': 'LINUX_CONTAINER', 'image': IMAGE,
                                           'computeType': 'BUILD_GENERAL1_SMALL'},
                              logsConfig={'cloudWatchLogs': {'status': 'DISABLED'}})
        cleanup.callback(builds.delete_project, name=name)
        return name, arn

    control, _ = project('report', True)
    restricted, principal = project('sample', True)
    other, _ = project('other', False)
    workflow = role('workflow-' + suffix, 'states.amazonaws.com', [
        (['codebuild:StartBuild', 'codebuild:BatchGetBuilds', 'codebuild:StopBuild'],
         [f'arn:aws:codebuild:us-east-1:{account}:project/{name}' for name in (control, restricted)])])

    def check(name, result, *, sync=False, **overrides):
        expect = 'SUCCEEDED' if result == 'ok' else 'FAILED'
        if sync:
            task = via_flow(client, cleanup, name, workflow, expect)
            build_id = task['Id']
        else:
            build_id = builds.start_build(projectName=name, **overrides)['build']['id']
        deadline = time.monotonic() + 120
        while True:
            build, = builds.batch_get_builds(ids=[build_id])['builds']
            if build['buildComplete']:
                break
            if time.monotonic() >= deadline:
                builds.stop_build(id=build_id)
                raise AssertionError('Timed out waiting for the build')
            time.sleep(0.5)
        assert build['id'] == build_id and build['projectName'] == name
        assert build['buildStatus'] == expect, (name, result, build['buildStatus'])
        phases = {p['phaseType']: p.get('phaseStatus') for p in build['phases']}
        assert phases.get('BUILD') == expect and phases.get('POST_BUILD') == 'SUCCEEDED', phases
        values = {item['name']: item['value'] for item in build['exportedEnvironmentVariables']}
        session = 'AWSCodeBuild-' + build_id.split(':', 1)[1]
        assert values['CALLER'] == f'arn:aws:sts::{account}:assumed-role/{name}/{session}', name
        assert values['RESULT'] == result, (result, values['RESULT'])
        assert values['COPIED'] == (hashlib.sha256(data).hexdigest() + '  -' if result == 'ok' else 'absent')
        if sync:
            assert {e['Name']: e['Value'] for e in task['ExportedEnvironmentVariables']} == values
        print(name, result, expect, 'startBuild.sync' if sync else 'StartBuild')

    check(restricted, 'ok')
    deny = {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Deny', 'Principal': {'AWS': principal}, 'Action': 's3:GetObject',
         'Resource': bucket_arn + '/' + key}]}
    with ExitStack() as policy:
        s3.put_bucket_policy(Bucket=bucket, Policy=json.dumps(deny))
        policy.callback(s3.delete_bucket_policy, Bucket=bucket)
        check(restricted, 'denied', sync=True)
        check(control, 'ok', sync=True)
    check(restricted, 'ok')
    check(other, 'denied')
    check(control, 'missing', buildspecOverride=buildspec(bucket, 'missing.bin'))
    check(control, 'option', buildspecOverride=buildspec(bucket, key, option=' --no-such-option'))
    check(control, 'path', buildspecOverride=buildspec(bucket, key, bad_path=True))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('emulator_dir', type=Path)
    parser.add_argument('engine', type=Path)
    parser.add_argument('image', help='Local image with Node.js, AWS CLI v2, sh and sha256sum')
    args = parser.parse_args()
    run(args.emulator_dir.resolve(strict=True), args.engine.resolve(strict=True), args.image)
