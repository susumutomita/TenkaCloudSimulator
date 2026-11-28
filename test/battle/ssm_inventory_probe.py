"""Opt-in ordinary inventory SDK acceptance on two genuinely held local nodes.

No guest command, game action, credential/configuration rewrite, or synthetic
managed-node registration occurs here. Credentials remain in process memory.
"""
import json
import os
from pathlib import Path
import secrets
import sqlite3
import time
import traceback
from urllib.parse import unquote, urlsplit

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

TYPE = 'Custom:AcceptanceRack'
PRESERVED = 'Custom:AcceptancePreserved'
RETIRED = 'Custom:AcceptanceRetired'


def _environment():
    expected = {'AWS_CONFIG_FILE': '/dev/null', 'AWS_SHARED_CREDENTIALS_FILE': '/dev/null',
                'AWS_EC2_METADATA_DISABLED': 'true'}
    # These are the existing unchanged rehearsal's three isolation bindings.
    assert {k: v for k, v in os.environ.items() if k.startswith(('AWS_', 'BOTO_'))} == expected


def _write(path, value):
    temporary = path.with_suffix('.next')
    with temporary.open('x', encoding='utf8') as stream:
        json.dump(value, stream, sort_keys=True)
        stream.write('\n')
    temporary.replace(path)


class Pair:
    def __init__(self, directory, team):
        self.directory = Path(directory).resolve(strict=True)
        assert team in ('a', 'b') and self.directory.is_dir() and not Path(directory).is_symlink()
        self.team, self.peer = team, ('b' if team == 'a' else 'a')

    def publish(self, stage, **data):
        _write(self.directory / (self.team + '-' + stage + '.json'), data)

    def wait(self, stage, timeout=900):
        deadline = time.monotonic() + timeout
        path = self.directory / (self.peer + '-' + stage + '.json')
        while time.monotonic() < deadline:
            assert not (self.directory / (self.peer + '-failed.json')).exists(), 'peer inventory probe failed'
            if path.exists():
                return json.loads(path.read_text())
            time.sleep(.2)
        raise AssertionError('inventory peer coordination deadline')


def _creds(value):
    return {'aws_access_key_id': value['AccessKeyId'], 'aws_secret_access_key': value['SecretAccessKey'],
            'aws_session_token': value['SessionToken']}


def _policy_document(value):
    return json.loads(unquote(value)) if isinstance(value, str) else json.loads(json.dumps(value))


def _refused(code, call, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, 'unexpected native inventory refusal'
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status
        return
    raise AssertionError('required native inventory refusal missing')


def run(*, client, endpoint, region, instance_id, stack_id, external_id, viewer_role_arn,
        coordination_dir, team, work_dir, instance_inventory, baseline_instances, stack_name_prefix,
        owned_guest_processes, browser_hook=None, command_session_hook=None, timeout_hook=None, command_role=None, peer_after_exit_hook=None):
    _environment()
    origin = urlsplit(endpoint)
    assert origin.scheme == 'http' and origin.hostname == '127.0.0.1' and origin.port
    assert origin.path == '' and not origin.query and not origin.fragment
    pair = Pair(coordination_dir, team)
    work = Path(work_dir).resolve(strict=True)
    role_name = 'InventoryAcceptance-' + team + '-' + secrets.token_hex(8)
    policy_name = 'InventoryOnly'
    iam, sts = client('iam'), client('sts')
    created_role = policy_installed = False
    calls = {'PutInventory': 0, 'ListInventoryEntries': 0}
    report = {'schemaVersion': 1, 'scope': 'local real-node inventory; no game or automatic collection',
              'team': team, 'result': 'FAIL', 'stage': 'inventory-role-trust'}

    def sdk(credentials, selected_region=region):
        c = boto3.client('ssm', endpoint_url=endpoint, region_name=selected_region,
                         config=Config(retries={'max_attempts': 0}, connect_timeout=5, read_timeout=30, proxies={}),
                         **credentials)

        def bound(request, **_):
            parsed = urlsplit(request.url)
            assert (parsed.scheme, parsed.netloc, parsed.path, parsed.query) == (origin.scheme, origin.netloc, '/', '')
            assert request.method == 'POST'
            headers = {k.lower(): (v.decode() if isinstance(v, bytes) else v) for k, v in request.headers.items()}
            operation = headers.get('x-amz-target', '').removeprefix('AmazonSSM.')
            assert operation in calls and headers['content-type'].split(';', 1)[0] == 'application/x-amz-json-1.1'
            assert headers['authorization'].startswith('AWS4-HMAC-SHA256 ')
            assert '/' + selected_region + '/ssm/aws4_request' in headers['authorization']
            assert headers.get('x-amz-security-token')
            assert not {'x-simulator-token', 'x-simulator-principal', 'x-simulator-role', 'x-simulator-access-role'}.intersection(headers)
            calls[operation] += 1
        c.meta.events.register('before-send.ssm', bound)
        return c

    write_attempted = False
    capture = time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime())

    def put(c, kind, entries, target=instance_id):
        nonlocal write_attempted
        write_attempted = True
        c.put_inventory(InstanceId=target, Items=[{'TypeName': kind, 'SchemaVersion': '1.0',
                                                 'CaptureTime': capture, 'Content': entries}])

    def read(c, kind, expected, target=instance_id, page_size=1):
        rows, token, seen = [], None, set()
        while True:
            args = {'InstanceId': target, 'TypeName': kind, 'MaxResults': page_size}
            if token:
                args['NextToken'] = token
            response = c.list_inventory_entries(**args)
            assert response['ResponseMetadata']['HTTPStatusCode'] == 200
            assert response['InstanceId'] == target and response['TypeName'] == kind
            entries = response['Entries']
            assert len(entries) <= page_size
            rows.extend(entries)
            if entries:
                assert response['SchemaVersion'] == '1.0' and response['CaptureTime'] == capture
            token = response.get('NextToken')
            if not token:
                break
            assert token not in seen and entries, 'fake or repeated inventory cursor'
            seen.add(token)
        assert rows == expected, 'native inventory content or ordering differs'
        return rows

    initial = [{'Name': 'team-' + team + '-initial-' + str(i), 'Version': '1'} for i in range(3)]
    preserved = [{'Name': 'team-' + team + '-preserved', 'Version': '1'}]
    replacement = [{'Name': 'team-' + team + '-replacement-' + str(i), 'Version': '2'} for i in range(2)]
    try:
        # Match the original rehearsal's temporary-role trust. CFN viewer roles
        # resolve through STS stack material, not the native IAM GetRole store.
        inventory_external_id = secrets.token_urlsafe(32)
        trust = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow',
                 'Principal': {'AWS': 'arn:aws:iam::999999999999:root'}, 'Action': 'sts:AssumeRole',
                 'Condition': {'StringEquals': {'sts:ExternalId': inventory_external_id}}}]}
        report['stage'] = 'inventory-role-create'
        role = iam.create_role(RoleName=role_name, AssumeRolePolicyDocument=json.dumps(trust))['Role']
        created_role = True
        stored_role = iam.get_role(RoleName=role_name)['Role']
        assert stored_role['RoleId'] == role['RoleId'] and stored_role['Arn'] == role['Arn']
        assert _policy_document(stored_role['AssumeRolePolicyDocument']) == trust
        allow = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow',
                 'Action': ['ssm:PutInventory', 'ssm:ListInventoryEntries'], 'Resource': '*'}]}
        report['stage'] = 'inventory-policy-put'
        iam.put_role_policy(RoleName=role_name, PolicyName=policy_name, PolicyDocument=json.dumps(allow))
        policy_installed = True
        report['stage'] = 'inventory-role-assume'
        credentials = _creds(sts.assume_role(RoleArn=role['Arn'], RoleSessionName='inventory-' + team,
                            ExternalId=inventory_external_id, DurationSeconds=3600)['Credentials'])
        report['stage'] = 'inventory-sdk-initial-read'
        c = sdk(credentials)
        # A modeled unavailable node can be retried while ordinary VM startup is
        # completing. A lost/unknown response is never automatically resent.
        deadline = time.monotonic() + 180
        while True:
            try:
                read(c, TYPE, [])
                break
            except ClientError as error:
                if error.response['Error']['Code'] != 'InvalidInstanceId' or time.monotonic() >= deadline:
                    raise
                time.sleep(1)
        report['stage'] = 'inventory-initial-write-read'
        put(c, TYPE, initial)
        put(c, PRESERVED, preserved)
        read(c, TYPE, initial)
        read(c, PRESERVED, preserved)
        first = c.list_inventory_entries(InstanceId=instance_id, TypeName=TYPE, MaxResults=1)
        retained_token = first['NextToken']
        report['stage'] = 'inventory-role-refusals'
        viewer = _creds(sts.assume_role(RoleArn=viewer_role_arn, RoleSessionName='inventory-wrong-role-' + team,
                                      ExternalId=external_id, DurationSeconds=3600)['Credentials'])
        _refused('AccessDeniedException', lambda: put(sdk(viewer), TYPE, replacement), 403)
        for document in (
            {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': allow['Statement'][0]['Action'],
              'Resource': 'arn:aws:ec2:' + region + ':000000000000:instance/' + instance_id}]},
            {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'ssm:GetParameter', 'Resource': '*'}]},
        ):
            iam.put_role_policy(RoleName=role_name, PolicyName=policy_name, PolicyDocument=json.dumps(document))
            _refused('AccessDeniedException', lambda: put(c, TYPE, replacement), 403)
            _refused('AccessDeniedException', lambda: c.list_inventory_entries(InstanceId=instance_id, TypeName=TYPE), 403)
        iam.put_role_policy(RoleName=role_name, PolicyName=policy_name, PolicyDocument=json.dumps(allow))
        read(c, TYPE, initial)
        wrong_region = 'us-west-2' if region != 'us-west-2' else 'us-east-1'
        _refused('InvalidInstanceId', lambda: sdk(credentials, wrong_region).list_inventory_entries(InstanceId=instance_id, TypeName=TYPE))
        retirement = [{'Name': 'team-' + team + '-retirement', 'Version': '1'}]
        put(c, RETIRED, retirement)
        read(c, RETIRED, retirement)
        report['retirementInventoryWritten'] = True
        report['stage'] = 'inventory-paired-flow'
        pair.publish('ready', instanceId=instance_id, region=region, endpoint=endpoint)
        peer = pair.wait('ready')
        assert peer['instanceId'] != instance_id and peer['region'] == region
        peer_origin = urlsplit(peer['endpoint'])
        assert peer_origin.scheme == 'http' and peer_origin.hostname == '127.0.0.1' and peer_origin.port != origin.port
        _refused('InvalidInstanceId', lambda: put(c, TYPE, replacement, peer['instanceId']))
        _refused('InvalidInstanceId', lambda: c.list_inventory_entries(InstanceId=peer['instanceId'], TypeName=TYPE))
        read(c, TYPE, initial)
        read(c, PRESERVED, preserved)
        if team == 'a':
            put(c, TYPE, replacement)
            read(c, TYPE, replacement)
            _refused('InvalidNextToken', lambda: c.list_inventory_entries(InstanceId=instance_id, TypeName=TYPE, MaxResults=1, NextToken=retained_token))
            read(c, PRESERVED, preserved)
            if browser_hook is not None:
                result = browser_hook(endpoint=endpoint, credentials=credentials, region=region, instance_id=instance_id,
                                      expected_entries={'TypeName': TYPE, 'Entries': replacement}, work_dir=work)
                assert isinstance(result, dict) and result.get('passed') is True
                report['browserCompleted'] = True
                read(c, TYPE, replacement)
                read(c, PRESERVED, preserved)
            put(c, TYPE, [])
            read(c, TYPE, [])
            read(c, PRESERVED, preserved)
            pair.publish('cleared')
            pair.wait('cleared')
            read(c, TYPE, [])
            read(c, PRESERVED, preserved)
        else:
            pair.wait('cleared')
            read(c, TYPE, initial)
            read(c, PRESERVED, preserved)
            retained = c.list_inventory_entries(InstanceId=instance_id, TypeName=TYPE, MaxResults=1, NextToken=retained_token)
            assert retained['Entries'] == initial[1:2], 'other team changed this saved cursor'
            put(c, TYPE, replacement)
            read(c, TYPE, replacement)
            put(c, TYPE, [])
            read(c, TYPE, [])
            pair.publish('cleared')
        report['stage'] = 'command-session-checks'
        if command_session_hook is not None:
            result = command_session_hook(client=client, endpoint=endpoint, region=region,
                instance_id=instance_id, viewer_role_arn=viewer_role_arn, external_id=external_id,
                peer_instance_id=peer['instanceId'], peer_endpoint=peer['endpoint'],
                coordination_dir=pair.directory, team=team, work_dir=work, command_role=command_role)
            assert isinstance(result, dict) and result.get('passed') is True
            report['commandsAndSessionsCompleted'] = True
        if team == 'a':
            put(c, PRESERVED, [])
            read(c, PRESERVED, [])
        pair.publish('finished')
        pair.wait('finished')
        if team == 'b':
            # The parent publishes this only after team A's real simulator
            # shutdown and physical cleanup have been verified.
            pair.wait('exited')
            read(c, PRESERVED, preserved)
            assert owned_guest_processes(), 'peer teardown removed this managed guest'
            if peer_after_exit_hook is not None:
                result = peer_after_exit_hook(work_dir=work, coordination_dir=pair.directory)
                assert isinstance(result, dict) and result.get('passed') is True
                report['commandPreservedAfterPeerExit'] = True
            put(c, PRESERVED, [])
            read(c, PRESERVED, [])
            report['preservedAfterPeerProcessExit'] = True
        report.update(result='PASS', actualSDK=True, twoHeldNodes=True, realPagination=True,
                      wrongRoleDenied=True, wrongActionDenied=True, wrongResourceDenied=True,
                      wrongRegionDenied=True, otherNodeDenied=True, replaced=True, cleared=True,
                      populatedPeerPreserved=True, calls=calls, browserInvoked=browser_hook is not None)
        report['stage'] = 'command-timeout-check'
        if team == 'a' and timeout_hook is not None:
            result = timeout_hook(client=client, endpoint=endpoint, region=region,
                instance_id=instance_id, viewer_role_arn=viewer_role_arn, external_id=external_id,
                peer_instance_id=peer['instanceId'], peer_endpoint=peer['endpoint'],
                coordination_dir=pair.directory, team=team, work_dir=work, command_role=command_role)
            assert isinstance(result, dict) and result.get('passed') is True
            report['timeoutUnknownQualified'] = True
    except BaseException as error:
        report['result'] = 'FAIL'
        report['failure'] = {'exceptionType': type(error).__name__, 'frames': [
            {'file': Path(frame.filename).name, 'line': frame.lineno}
            for frame in traceback.extract_tb(error.__traceback__)[-12:]]}
        pair.publish('failed', errorType=type(error).__name__)
        raise
    finally:
        original = __import__('sys').exception()
        cleanup_errors = []
        if policy_installed:
            try:
                iam.delete_role_policy(RoleName=role_name, PolicyName=policy_name)
            except BaseException as error:
                cleanup_errors.append(('delete-inventory-policy', type(error).__name__))
        if created_role:
            stage = 'delete-inventory-role'
            try:
                iam.delete_role(RoleName=role_name)
                stage = 'verify-inventory-role-absent'
                _refused('NoSuchEntity', lambda: iam.get_role(RoleName=role_name), 404)
            except BaseException as error:
                cleanup_errors.append((stage, type(error).__name__))
        stage = 'delete-stack'
        try:
            client('cloudformation').delete_stack(StackName=stack_id)
            stage = 'wait-for-stack-deletion'
            deadline = time.monotonic() + 120
            while True:
                try:
                    status = client('cloudformation').describe_stacks(StackName=stack_id)['Stacks'][0]['StackStatus']
                    if status == 'DELETE_COMPLETE':
                        break
                    assert status != 'DELETE_FAILED', 'owned inventory stack cleanup failed'
                except ClientError as error:
                    assert error.response['Error']['Code'] == 'ValidationError' and error.response['Error']['Message'] == 'Stack does not exist.'
                    break
                assert time.monotonic() < deadline, 'owned inventory stack cleanup deadline'
                time.sleep(1)
            stage = 'verify-guest-stopped'
            deadline = time.monotonic() + 30
            while owned_guest_processes() and time.monotonic() < deadline:
                time.sleep(.2)
            assert not owned_guest_processes(), 'owned inventory guest remains'
            stage = 'verify-instance-baseline'
            assert instance_inventory() == baseline_instances, 'native instance cleanup differs'
            stage = 'verify-stack-roles-absent'
            assert not any(role['RoleName'].startswith(stack_name_prefix) for role in iam.list_roles()['Roles'])
            # Read only this fixture's inventory count, after native retirement.
            # No records, core tables, version pragmas or credentials are written.
            stage = 'verify-inventory-retirement'
            with sqlite3.connect('file:' + str(work / 'state.db') + '?mode=ro', uri=True) as db:
                exists = db.execute("SELECT name FROM sqlite_master WHERE type='table' AND name='aws_ssm_inventory'").fetchone()
                if exists is None:
                    # Schema creation is lazy. A failure before the first write
                    # creates no inventory table and proves no retirement claim.
                    assert original is not None and not write_attempted
                    report['inventoryRowsRemoved'] = False
                    report['noInventoryTableBeforeFirstWrite'] = True
                else:
                    assert db.execute('SELECT count(*) FROM aws_ssm_inventory WHERE region=? AND instance=?',
                                      (region, instance_id)).fetchone() == (0,)
                    report['inventoryRowsRemoved'] = True
            report['ownedStackAndGuestCleanup'] = True
        except BaseException as error:
            cleanup_errors.append((stage, type(error).__name__))
        report['cleanupErrorTypes'] = [kind for _, kind in cleanup_errors]
        report['cleanupFailedSteps'] = [step for step, _ in cleanup_errors]
        report['inventoryRoleCleanup'] = not cleanup_errors
        if cleanup_errors:
            report['result'] = 'FAIL'
            pair.publish('failed', errorType='CleanupFailure')
        _write(work / 'inventory-report.json', report)
        if cleanup_errors:
            if original is not None:
                original.add_note('Owned inventory cleanup failed: ' + ', '.join(
                    f'{step} ({kind})' for step, kind in cleanup_errors))
            else:
                raise AssertionError('owned inventory cleanup failed')
