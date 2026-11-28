"""PCS unavailable admission and historical cleanup through stock boto3/Console.

No scheduler, provisioned nodes, jobs or cloud calls are exercised. Inherited
SDK identity/profile bindings are retained; a non-fixture profile is not reset.
"""
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import signal
import sqlite3
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit
import urllib.request

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright

BINARY = Path(os.environ.get('SIMULATOR_BINARY', 'dist/tenkacloud-simulator')).resolve(strict=True)


@contextlib.contextmanager
def instance(directory):
    directory = Path(directory)
    directory.mkdir(exist_ok=True)
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        port = listener.getsockname()[1]
    endpoint = f'http://127.0.0.1:{port}'
    token_file = directory / 'fixture-token'
    process = subprocess.Popen([str(BINARY), '--listen', f'127.0.0.1:{port}',
                                '--state', str(directory / 'state.db'), '--token-file', str(token_file)],
                               cwd=directory, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        for _ in range(300):
            assert process.poll() is None, 'fixture CLI exited before readiness'
            if token_file.exists():
                token = token_file.read_text().strip()
                try:
                    with urllib.request.urlopen(urllib.request.Request(endpoint + '/_simulator/health', headers={'X-Simulator-Token': token}), timeout=1):
                        break
                except OSError:
                    pass
            time.sleep(0.05)
        else:
            raise AssertionError('fixture CLI readiness deadline')
        yield endpoint, token
    finally:
        original = sys.exception()
        try:
            if process.poll() is None:
                process.send_signal(signal.SIGTERM)
            try:
                process.wait(timeout=15)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
                raise AssertionError('fixture CLI required forced cleanup')
            assert process.returncode == 0, 'fixture CLI shutdown failed'
        except BaseException as cleanup_error:
            if original is not None:
                original.add_note('Owned fixture CLI cleanup failed: ' + type(cleanup_error).__name__)
            else:
                raise


def client(endpoint, token, region='us-east-1'):
    c = boto3.client('pcs', endpoint_url=endpoint, region_name=region,
                     aws_access_key_id='TCSIMPCSLOCAL', aws_secret_access_key='fixture-local-only',
                     config=Config(retries={'max_attempts': 0}, connect_timeout=2, read_timeout=10))
    c.meta.events.register('before-sign.pcs', lambda request, **kwargs: request.headers.add_header('X-Simulator-Token', token))

    def local_only(request, **kwargs):
        assert (urlsplit(request.url).scheme, urlsplit(request.url).netloc) == (urlsplit(endpoint).scheme, urlsplit(endpoint).netloc)
        assert request.method == 'POST' and urlsplit(request.url).path == '/'
    c.meta.events.register('before-send.pcs', local_only)
    return c


def refused(code, call, status=None):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code
        if status is not None:
            assert error.response['ResponseMetadata']['HTTPStatusCode'] == status
        return error.response
    else:
        raise AssertionError('required native refusal missing')


def historical_configuration(directory):
    """Restore an immutable real older CLI producer, never an ACTIVE fixture."""
    directory.mkdir()
    data = (Path(__file__).resolve().parents[1] / 'fixtures' / 'pcs-flat-88c85d9.json').read_bytes()
    assert hashlib.sha256(data).hexdigest() == '91e5d62fe7c40441b41ea4169c8acc126e3cc599349967ba61980446c52a92fd'
    fixture = json.loads(data)
    assert fixture['version'] == 1
    assert fixture['producer']['sourceSha'] == '88c85d9dcf36417a78081c59310911707207d670'
    assert fixture['producer']['binarySha256'] == 'dab3f5016d96de9550fdfd3ce8097090d2485e14ed166292640fe682143f41c9'
    # This archive contains catalog rows, not a complete versioned core DB.
    # Let the actual CLI initialize and close its own empty store first. Never
    # synthesize core tables or set user_version to bypass store admission.
    with instance(directory):
        pass
    with sqlite3.connect(':memory:') as archived, sqlite3.connect(directory / 'state.db') as db:
        for statement in fixture['schema']:
            archived.execute(statement)
        assert db.execute('PRAGMA user_version').fetchone() == (1,)
        for table in ('aws_catalog_resources', 'aws_catalog_idempotency', 'aws_catalog_sequence'):
            expected = list(archived.execute('PRAGMA table_info(' + table + ')'))
            assert expected and list(db.execute('PRAGMA table_info(' + table + ')')) == expected
        assert db.execute('SELECT count(*) FROM aws_catalog_resources').fetchone() == (0,)
        assert db.execute('SELECT count(*) FROM aws_catalog_idempotency').fetchone() == (0,)
        assert list(db.execute('SELECT id,next FROM aws_catalog_sequence')) == [(1, 1)]
        columns = ('service', 'region', 'kind', 'parent', 'id', 'name', 'arn', 'document', 'tags', 'seq', 'generation')
        for row in fixture['resources']:
            document = json.loads(row['document'])
            assert document['status'] == 'CREATING'
            db.execute('INSERT INTO aws_catalog_resources (' + ','.join(columns) + ') VALUES (' + ','.join('?' for _ in columns) + ')', tuple(row[key] for key in columns))
        changed = db.execute('UPDATE aws_catalog_sequence SET next=? WHERE id=1', (fixture['nextSequence'],))
        assert changed.rowcount == 1
    rows = {row['kind']: row for row in fixture['resources']}
    return rows['cluster']['id'], rows['computeNodeGroup']['id'], rows['queue']['id']


def stored_frame(directory):
    """Compare the complete PCS resource/token/sequence frame, without logs."""
    with sqlite3.connect('file:' + str(directory / 'state.db') + '?mode=ro', uri=True) as db:
        db.execute('BEGIN')
        return tuple(tuple(db.execute(query)) for query in (
            "SELECT * FROM aws_catalog_resources ORDER BY service,region,kind,parent,id",
            "SELECT * FROM aws_catalog_idempotency ORDER BY service,region,operation,token",
            "SELECT * FROM aws_catalog_sequence ORDER BY id"))


def unavailable_admissions(c, cluster, group, queue):
    group_input = dict(clusterIdentifier=cluster, computeNodeGroupName='new-compute',
                       subnetIds=['subnet-0a1b2c3d'], instanceConfigs=[{'instanceType': 'c6i.large'}],
                       scalingConfiguration={'minInstanceCount': 0, 'maxInstanceCount': 2},
                       customLaunchTemplate={'id': 'lt-0123456789abcdef0', 'version': '1'},
                       iamInstanceProfileArn='arn:aws:iam::000000000000:instance-profile/pcs')
    calls = (
        lambda: c.create_compute_node_group(**group_input),
        lambda: c.update_compute_node_group(clusterIdentifier=cluster, computeNodeGroupIdentifier=group, amiId='ami-0123'),
        lambda: c.create_queue(clusterIdentifier=cluster, queueName='new-queue', computeNodeGroupConfigurations=[{'computeNodeGroupId': group}]),
        lambda: c.update_queue(clusterIdentifier=cluster, queueIdentifier=queue, computeNodeGroupConfigurations=[{'computeNodeGroupId': group}]),
    )
    for call in calls:
        try:
            call()
        except ClientError as error:
            assert error.response['Error']['Code'] == 'ConflictException'
            assert error.response['ResponseMetadata']['HTTPStatusCode'] == 400
            assert error.response['resourceId'] == cluster and error.response['resourceType'] == 'cluster'
            assert error.response['Error']['Message']
        else:
            raise AssertionError('Unavailable scheduler admitted a native child operation')


def tagged_cluster_permissions(limited, owner, policy, allow, owner_directory, peer_directory):
    """Stock SDK: tagged pending metadata needs both actual IAM actions."""
    names = ('scoped-tagged-pending', 'scoped-untagged-pending')
    request = dict(clusterName=names[0], scheduler={'type': 'SLURM', 'version': '24.11'},
                   size='SMALL', networking={'subnetIds': ['subnet-0a1b2c3d']},
                   tags={'authorization': 'checked'}, clientToken='scoped-tagged-cluster')
    create = allow('pcs:CreateCluster', '*')
    tag = allow('pcs:TagResource', '*')
    peer_before = stored_frame(peer_directory)

    def unchanged_failure(code, call, status):
        before = stored_frame(owner_directory)
        response = refused(code, call, status)
        assert stored_frame(owner_directory) == before
        assert stored_frame(peer_directory) == peer_before
        return response

    try:
        # The omitted-tags control genuinely has no TagResource grant.
        policy([create])
        untagged = dict(request, clusterName=names[1], clientToken='scoped-untagged-cluster')
        del untagged['tags']
        plain = limited.create_cluster(**untagged)['cluster']
        assert plain['status'] == 'CREATING' and not plain.get('endpoints') and not plain.get('authKey')
        owner.delete_cluster(clusterIdentifier=plain['id'])
        for statements in ([create], [tag],
                           [create, tag, {'Effect': 'Deny', 'Action': 'pcs:CreateCluster', 'Resource': '*'}],
                           [create, tag, {'Effect': 'Deny', 'Action': 'pcs:TagResource', 'Resource': '*'}]):
            policy(statements)
            unchanged_failure('AccessDeniedException', lambda: limited.create_cluster(**request), 403)
        policy([create, tag])
        saved = limited.create_cluster(**request)['cluster']
        assert saved['status'] == 'CREATING' and not saved.get('endpoints') and not saved.get('authKey')
        assert owner.get_cluster(clusterIdentifier=saved['id'])['cluster'] == saved
        assert owner.list_tags_for_resource(resourceArn=saved['arn'])['tags'] == request['tags']
        assert stored_frame(peer_directory) == peer_before
        # Replays authorize the saved physical ARN, not a newly minted candidate.
        policy([create, allow('pcs:TagResource', saved['arn'])])
        before = stored_frame(owner_directory)
        assert limited.create_cluster(**request)['cluster'] == saved
        assert stored_frame(owner_directory) == before
        changed = dict(request, size='MEDIUM')
        policy([create])
        for payload in (request, changed):
            unchanged_failure('AccessDeniedException', lambda: limited.create_cluster(**payload), 403)
        policy([create, allow('pcs:TagResource', saved['arn'])])
        assert limited.create_cluster(**request)['cluster'] == saved
        mismatch = unchanged_failure('ConflictException', lambda: limited.create_cluster(**changed), 400)
        assert mismatch['resourceId'] == saved['id'] and mismatch['resourceType'] == 'cluster'
        assert mismatch['Error']['Message']
        owner.delete_cluster(clusterIdentifier=saved['id'])
        retired = unchanged_failure('ConflictException', lambda: limited.create_cluster(**request), 400)
        assert retired['resourceId'] == saved['id'] and retired['resourceType'] == 'cluster'
        assert retired['Error']['Message']
        policy([create, tag])
        replacement = limited.create_cluster(**dict(request, clientToken='scoped-tagged-new-lifetime'))['cluster']
        assert replacement['id'] != saved['id'] and replacement['arn'] != saved['arn']
        assert owner.get_cluster(clusterIdentifier=replacement['id'])['cluster'] == replacement
        assert owner.list_tags_for_resource(resourceArn=replacement['arn'])['tags'] == request['tags']
        assert stored_frame(peer_directory) == peer_before
    finally:
        original = sys.exception()
        try:
            # Only this fixture's two exact owned disposable names are eligible.
            for name in names:
                try:
                    existing = owner.get_cluster(clusterIdentifier=name)['cluster']
                except ClientError as error:
                    assert error.response['Error']['Code'] == 'ResourceNotFoundException'
                else:
                    owner.delete_cluster(clusterIdentifier=existing['id'])
                    refused('ResourceNotFoundException', lambda: owner.get_cluster(clusterIdentifier=existing['id']), 400)
            assert stored_frame(peer_directory) == peer_before
        except Exception as error:
            if original is not None:
                original.add_note('Owned tagged cluster cleanup failed: ' + type(error).__name__)
            else:
                raise


@contextlib.contextmanager
def delete_lifecycle_guard(owner, retain_on_success=False):
    """Only this owned disposable name; retain B for the planned CLI reopen."""
    try:
        yield
    finally:
        original = sys.exception()
        if not (retain_on_success and original is None):
            try:
                try:
                    cluster = owner.get_cluster(clusterIdentifier='sdk-delete-retained')['cluster']
                except ClientError as error:
                    assert error.response['Error']['Code'] == 'ResourceNotFoundException'
                else:
                    owner.delete_cluster(clusterIdentifier=cluster['id'])
                    refused('ResourceNotFoundException', lambda: owner.get_cluster(clusterIdentifier=cluster['id']), 400)
            except Exception as error:
                if original is not None:
                    original.add_note('Owned cluster retirement cleanup failed: ' + type(error).__name__)
                else:
                    raise


def delete_cluster_once(c, **payload):
    """Observe the original stock request/response; no replay or replacement."""
    evidence = {'sent': 0, 'empty': 0}

    def sent(request, **kwargs):
        evidence['sent'] += 1

    def received(http_response, **kwargs):
        if http_response.status_code == 200:
            assert http_response.content == b''
            evidence['empty'] += 1

    identity = 'pcs-owned-delete-octets'
    c.meta.events.register('before-send.pcs.DeleteCluster', sent, unique_id=identity + '-sent')
    c.meta.events.register('after-call.pcs.DeleteCluster', received, unique_id=identity + '-received')
    try:
        try:
            result = c.delete_cluster(**payload)
        except ClientError:
            assert evidence == {'sent': 1, 'empty': 0}
            raise
        assert result['ResponseMetadata']['HTTPStatusCode'] == 200
        assert evidence == {'sent': 1, 'empty': 1}
        return result
    finally:
        c.meta.events.unregister('before-send.pcs.DeleteCluster', unique_id=identity + '-sent')
        c.meta.events.unregister('after-call.pcs.DeleteCluster', unique_id=identity + '-received')


def prepare_delete_lifecycle(c, peer_directory):
    peer_before = stored_frame(peer_directory)
    request = dict(clusterName='sdk-delete-retained', scheduler={'type': 'SLURM', 'version': '24.11'},
                   size='SMALL', networking={'subnetIds': ['subnet-0a1b2c3d']},
                   clientToken='sdk-delete-original-create')
    original = c.create_cluster(**request)['cluster']
    assert original['status'] == 'CREATING' and not original.get('endpoints') and not original.get('authKey')
    deletion = dict(clusterIdentifier=request['clusterName'], clientToken='sdk-delete-retained-token')
    delete_cluster_once(c, **deletion)
    missing = refused('ResourceNotFoundException', lambda: c.get_cluster(clusterIdentifier=original['id']), 400)
    assert missing['resourceId'] == original['id'] and missing['resourceType'] == 'cluster'
    replacement = c.create_cluster(**dict(request, clientToken='sdk-delete-replacement-create'))['cluster']
    assert replacement['id'] != original['id'] and replacement['arn'] != original['arn']
    assert c.get_cluster(clusterIdentifier=replacement['id'])['cluster'] == replacement
    assert stored_frame(peer_directory) == peer_before
    return {'original': original, 'replacement': replacement, 'request': deletion}


def resumed_delete_lifecycle(c, witness, owner_directory, peer_directory):
    before, peer_before = stored_frame(owner_directory), stored_frame(peer_directory)
    assert c.get_cluster(clusterIdentifier=witness['replacement']['id'])['cluster'] == witness['replacement']
    delete_cluster_once(c, **witness['request'])
    assert c.get_cluster(clusterIdentifier=witness['replacement']['id'])['cluster'] == witness['replacement']
    assert stored_frame(owner_directory) == before and stored_frame(peer_directory) == peer_before


def scoped_delete_lifecycle(limited, owner, policy, allow, witness, owner_directory, peer_directory):
    original, replacement, request = witness['original'], witness['replacement'], witness['request']
    peer_before = stored_frame(peer_directory)
    changed = dict(request, clusterIdentifier=replacement['id'])
    for statements in (
            [allow('pcs:DeleteCluster', replacement['arn'])],
            [allow('pcs:DeleteCluster', '*'), {'Effect': 'Deny', 'Action': 'pcs:DeleteCluster', 'Resource': original['arn']}]):
        policy(statements)
        for payload in (request, changed):
            before = stored_frame(owner_directory)
            refused('AccessDeniedException', lambda: delete_cluster_once(limited, **payload), 403)
            assert stored_frame(owner_directory) == before and stored_frame(peer_directory) == peer_before
    # This grants Delete only on A, not Get on unavailable A or Delete on B.
    policy([allow('pcs:DeleteCluster', original['arn'])])
    before = stored_frame(owner_directory)
    delete_cluster_once(limited, **request)
    assert stored_frame(owner_directory) == before and stored_frame(peer_directory) == peer_before
    mismatch = refused('ConflictException', lambda: delete_cluster_once(limited, **changed), 400)
    assert mismatch['resourceId'] == original['id'] and mismatch['resourceType'] == 'cluster'
    assert mismatch['Error']['Message']
    assert stored_frame(owner_directory) == before and stored_frame(peer_directory) == peer_before
    assert owner.get_cluster(clusterIdentifier=replacement['id'])['cluster'] == replacement
    delete_cluster_once(owner, clusterIdentifier=replacement['id'], clientToken='sdk-delete-new-physical-intent')
    refused('ResourceNotFoundException', lambda: owner.get_cluster(clusterIdentifier=replacement['id']), 400)
    assert stored_frame(peer_directory) == peer_before


def scoped_sdk_permissions(endpoint, token, cluster, group, queue, owner, owner_directory, peer_directory, delete_witness):
    """Ordinary operator-issued participant; no principal/role override headers."""
    policy_path = '/_simulator/v1/iam/principals/pcs-scoped/policy'
    parent = 'arn:aws:pcs:us-east-1:000000000000:cluster/' + cluster
    canonical = parent + '/queue/' + queue

    def control(method, path, data):
        request = urllib.request.Request(endpoint + path, data=json.dumps(data).encode(), method=method,
                                         headers={'X-Simulator-Token': token, 'Content-Type': 'application/json'})
        with urllib.request.urlopen(request, timeout=5) as response:
            assert response.status == 200
            body = response.read(16385)
            assert len(body) <= 16384
            return json.loads(body) if body else {}

    def policy(statements):
        control('PUT', policy_path, {'Version': '2012-10-17', 'Statement': statements})

    def allow(action, resources):
        return {'Effect': 'Allow', 'Action': action, 'Resource': resources}

    try:
        policy([allow('pcs:CreateQueue', parent)])
        participant = control('POST', '/_simulator/v1/access', {'Principal': 'pcs-scoped'})['AccessToken']
        limited = client(endpoint, participant)
        tagged_cluster_permissions(limited, owner, policy, allow, owner_directory, peer_directory)
        scoped_delete_lifecycle(limited, owner, policy, allow, delete_witness, owner_directory, peer_directory)
        policy([allow('pcs:CreateQueue', parent)])
        refused('ConflictException', lambda: limited.create_queue(clusterIdentifier=cluster, queueName='scoped-queue', computeNodeGroupConfigurations=[{'computeNodeGroupId': group}]), 400)
        before = owner.get_queue(clusterIdentifier=cluster, queueIdentifier=queue)['queue']
        for incomplete in (parent, canonical):
            policy([allow('pcs:DeleteQueue', incomplete)])
            refused('AccessDeniedException', lambda: limited.delete_queue(clusterIdentifier=cluster, queueIdentifier=queue), 403)
            assert owner.get_queue(clusterIdentifier=cluster, queueIdentifier=queue)['queue'] == before
        read = allow('pcs:GetQueue', [parent, canonical])
        policy([read])
        assert limited.get_queue(clusterIdentifier=cluster, queueIdentifier=queue)['queue'] == before
        for denied in (parent, canonical):
            policy([read, {'Effect': 'Deny', 'Action': 'pcs:GetQueue', 'Resource': denied}])
            refused('AccessDeniedException', lambda: limited.get_queue(clusterIdentifier=cluster, queueIdentifier=queue), 403)
        initial_tags = owner.list_tags_for_resource(resourceArn=canonical)['tags']
        policy([read, allow('pcs:TagResource', canonical), allow('pcs:ListTagsForResource', canonical)])
        limited.tag_resource(resourceArn=canonical, tags={'authorization': 'checked'})
        refused('AccessDeniedException', lambda: limited.list_tags_for_resource(resourceArn=canonical), 403)
        assert owner.list_tags_for_resource(resourceArn=canonical)['tags'] == dict(initial_tags, authorization='checked')
        policy([read, allow('pcs:ListTagsForResource', '*'), allow('pcs:UntagResource', canonical)])
        assert limited.list_tags_for_resource(resourceArn=canonical)['tags'] == dict(initial_tags, authorization='checked')
        limited.untag_resource(resourceArn=canonical, tagKeys=['authorization'])
        assert owner.list_tags_for_resource(resourceArn=canonical)['tags'] == initial_tags
        # The real Console has detached this historical queue. Actual current
        # two-resource authorization can now delete it without provisioning.
        policy([allow('pcs:DeleteQueue', [parent, canonical])])
        limited.delete_queue(clusterIdentifier=cluster, queueIdentifier=queue)
        refused('ResourceNotFoundException', lambda: owner.get_queue(clusterIdentifier=cluster, queueIdentifier=queue), 400)
    finally:
        original = sys.exception()
        try:
            policy([{'Effect': 'Deny', 'Action': '*', 'Resource': '*'}])
        except Exception as error:
            if original is not None:
                original.add_note('Owned PCS permission fixture cleanup failed: ' + type(error).__name__)
            else:
                raise
    refused('AccessDeniedException', lambda: limited.get_queue(clusterIdentifier=cluster, queueIdentifier=queue), 403)


def console_detach(endpoint, token, cluster, queue_id, c):
    with sync_playwright() as p:
        executable = os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium')
        with p.chromium.launch(executable_path=executable, chromium_sandbox=True) as browser:
            context = browser.new_context(service_workers='block')
            outside, errors, writes = [], [], []

            def guard(route):
                if (urlsplit(route.request.url).scheme, urlsplit(route.request.url).netloc) == (urlsplit(endpoint).scheme, urlsplit(endpoint).netloc):
                    route.continue_()
                else:
                    outside.append(True)
                    route.abort()
            context.route('**/*', guard)
            page = context.new_page()
            page.on('pageerror', lambda _: errors.append(True))
            page.on('request', lambda request: writes.append(request) if request.headers.get('x-amz-target', '').endswith('.UpdateQueue') else None)
            page.goto(endpoint + '/_simulator/console/')
            page.get_by_label('Access token', exact=True).fill(token)
            page.get_by_role('button', name='Open sandbox', exact=True).click()
            page.get_by_role('button', name='Services', exact=True).click()
            page.get_by_role('menuitem', name='Service catalog', exact=True).click()
            page.get_by_role('button', name=re.compile('^Catalog service')).click()
            page.get_by_role('option', name=re.compile('^AWS Parallel Computing Service')).click()
            page.get_by_role('tab', name='Queues', exact=True).click()
            parent = page.get_by_role('button', name=re.compile('^Cluster'))
            parent.click()
            owner_option = page.get_by_role('option').filter(has=page.get_by_text('legacy-cluster', exact=True))
            expect(owner_option).to_have_count(1)
            owner_option.click()
            expect(parent).to_contain_text(cluster)
            page.get_by_role('link', name='legacy-queue', exact=True).click()
            page.get_by_role('button', name='Edit', exact=True).click()
            form = page.locator('form').filter(has=page.get_by_role('button', name='Save changes', exact=True))
            form.locator('[id="catalog-field-computeNodeGroupConfigurations"]').fill('[]')
            form.get_by_role('button', name='Save changes', exact=True).click()
            expect(page.get_by_text('Resource updated.', exact=True)).to_be_visible()
            assert len(writes) == 1
            request = writes[0]
            assert request.url == endpoint + '/' and request.method == 'POST'
            assert request.post_data_json == {'clusterIdentifier': cluster, 'queueIdentifier': queue_id, 'computeNodeGroupConfigurations': []}
            headers = request.all_headers()
            assert headers['x-amz-target'] == c.meta.service_model.metadata['targetPrefix'] + '.UpdateQueue'
            assert headers['content-type'].split(';', 1)[0] == 'application/x-amz-json-1.0'
            assert request.redirected_from is None and request.redirected_to is None
            assert headers['x-simulator-principal'] == 'simulator-admin'
            assert headers.get('cookie') and not {'authorization', 'x-simulator-token', 'x-simulator-access-role', 'x-simulator-role'}.intersection(headers)
            assert c.get_queue(clusterIdentifier=cluster, queueIdentifier=queue_id)['queue']['computeNodeGroupConfigurations'] == []
            assert not outside and not errors
            context.close()


def main():
    # Fail closed on an inherited SDK identity/configuration. Never replace it
    # with fixture defaults or consult real credential files.
    assert not any(key.startswith(('AWS_', 'BOTO_')) for key in os.environ)
    assert not any(path.exists() or path.is_symlink() for path in
                   [Path.home() / '.aws/config', Path.home() / '.aws/credentials',
                    Path.home() / '.boto', Path('/etc/boto.cfg')])
    with tempfile.TemporaryDirectory(prefix='pcs-associations-') as root:
        owner, peer = Path(root) / 'owner', Path(root) / 'peer'
        cluster, group, queue = historical_configuration(owner)
        peer_cluster, peer_group, peer_queue = historical_configuration(peer)
        with instance(peer) as (peer_endpoint, peer_token):
            peer_client = client(peer_endpoint, peer_token)
            peer_snapshot = peer_client.get_queue(clusterIdentifier=peer_cluster, queueIdentifier=peer_queue)['queue']
            peer_frame = stored_frame(peer)
            with instance(owner) as (endpoint, token):
                c = client(endpoint, token)
                snapshot = c.get_queue(clusterIdentifier=cluster, queueIdentifier=queue)['queue']
                assert snapshot['status'] == 'CREATING'
                assert snapshot['arn'] == 'arn:aws:pcs:us-east-1:000000000000:queue/' + queue
                before = stored_frame(owner)
                unavailable_admissions(c, cluster, group, queue)
                assert stored_frame(owner) == before and stored_frame(peer) == peer_frame
                assert c.get_queue(clusterIdentifier=cluster, queueIdentifier=queue)['queue'] == snapshot
                fresh = c.create_cluster(clusterName='current-pending', scheduler={'type': 'SLURM', 'version': '24.11'}, size='SMALL', networking={'subnetIds': ['subnet-0a1b2c3d']})['cluster']
                assert fresh['status'] == 'CREATING' and not fresh.get('endpoints') and not fresh.get('authKey')
                fresh_frame = stored_frame(owner)
                fresh_refusal = refused('ConflictException', lambda: c.create_compute_node_group(
                    clusterIdentifier=fresh['id'], computeNodeGroupName='fresh-compute',
                    subnetIds=['subnet-0a1b2c3d'], instanceConfigs=[{'instanceType': 'c6i.large'}],
                    scalingConfiguration={'minInstanceCount': 0, 'maxInstanceCount': 2},
                    customLaunchTemplate={'id': 'lt-0123456789abcdef0', 'version': '1'},
                    iamInstanceProfileArn='arn:aws:iam::000000000000:instance-profile/pcs'), 400)
                assert fresh_refusal['resourceId'] == fresh['id'] and fresh_refusal['resourceType'] == 'cluster'
                assert stored_frame(owner) == fresh_frame and stored_frame(peer) == peer_frame
                refused('ResourceNotFoundException', lambda: peer_client.get_cluster(clusterIdentifier=fresh['id']))
                refused('ResourceNotFoundException', lambda: client(endpoint, token, 'ap-northeast-1').get_cluster(clusterIdentifier=cluster))
                try:
                    client(peer_endpoint, token).get_cluster(clusterIdentifier=peer_cluster)
                except ClientError as error:
                    assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401
                else:
                    raise AssertionError('A token from the owner process was accepted by its peer')
                refused('ConflictException', lambda: c.delete_compute_node_group(clusterIdentifier=cluster, computeNodeGroupIdentifier=group))
                c.delete_cluster(clusterIdentifier=fresh['id'])
                with delete_lifecycle_guard(c, retain_on_success=True):
                    delete_witness = prepare_delete_lifecycle(c, peer)
                    persisted = stored_frame(owner)
            with instance(owner) as (endpoint, token):
                c = client(endpoint, token)
                with delete_lifecycle_guard(c):
                    assert stored_frame(owner) == persisted
                    resumed_delete_lifecycle(c, delete_witness, owner, peer)
                    unavailable_admissions(c, cluster, group, queue)
                    assert stored_frame(owner) == persisted and stored_frame(peer) == peer_frame
                    assert c.get_queue(clusterIdentifier=cluster, queueIdentifier=queue)['queue'] == snapshot
                    console_detach(endpoint, token, cluster, queue, c)
                    scoped_sdk_permissions(endpoint, token, cluster, group, queue, c, owner, peer, delete_witness)
                    c.delete_compute_node_group(clusterIdentifier=cluster, computeNodeGroupIdentifier=group)
                    c.delete_cluster(clusterIdentifier=cluster)
                    assert c.list_clusters()['clusters'] == []
            assert peer_client.get_queue(clusterIdentifier=peer_cluster, queueIdentifier=peer_queue)['queue'] == peer_snapshot
            assert stored_frame(peer) == peer_frame
            peer_client.delete_queue(clusterIdentifier=peer_cluster, queueIdentifier=peer_queue)
            peer_client.delete_compute_node_group(clusterIdentifier=peer_cluster, computeNodeGroupIdentifier=peer_group)
            peer_client.delete_cluster(clusterIdentifier=peer_cluster)
            assert peer_client.list_clusters()['clusters'] == []
    print('PCS SDK/Console: current unavailable admission, real historical configuration, restart, scoped cleanup and peer isolation passed; no scheduler execution')


if __name__ == '__main__':
    main()
