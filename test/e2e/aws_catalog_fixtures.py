"""Fixture-driven boto3 lifecycles for catalog services added after the first four.

Each test/e2e/catalog_fixtures/<model>.json lists native steps. The driver runs
them against two real binaries (separate databases and token authorities),
requires every bound operation of that service to succeed at least once, checks
that a participant without permissions is refused before any change, restarts
the owning process, re-reads state and cleans up. No AWS account or network.

A fixture may name the catalog model it runs against with "model" when another
SDK client speaks the same wire API (the neptune and docdb clients send RDS
Actions signed as rds). Such a fixture must call only operations that model
binds, but is not required to call all of them: only a model's own fixture
(no "model" key) carries the every-operation rule. Borrowing fixtures run in a
separate pair of binaries so they cannot disturb the model's own fixture.

A fixture may also list in "not_exercised" single bound operations that can
never succeed in a real-time run, each with a non-empty reason (the Shield
fixture exempts DeleteSubscription, whose one-year commitment cannot complete).
An exempt operation must not succeed in the run; every other bound operation
still must.

A fixture whose service reads records that only the operator supplies carries
them in "operator_file": the start-up flag and the synthetic content. Team A
starts with that file and team B without it.

A fixture with "own_team" runs in its own pair of binaries, because another
fixture counts resources of the kind it keeps.

A fixture whose service follows a resource that the operator names at the start
creates it in its steps and names it in "restart_flags" for the restart.

A step with "control" instead of "op" posts its "args" to that operator-only
simulator control, which supplies what AWS takes from people or hardware. With
"method" GET and no "args" it reads what AWS would send to people.
A step with "put_zip" sends a ZIP archive of its "entries" by HTTP PUT to a
local upload URL that an earlier step saved.
A step with "send" posts its "body" to the local path of a workload, for which
"service" names the service, with "request_headers", and checks the "status",
"headers" and "answer".
A step with "pack" saves bytes that a JSON string cannot hold: the gzip of a
text or a ZIP archive of named texts.
A step with "allow" is sent by a participant whose policy allows only the
actions that it lists, on every resource.
A step with "sign_csr" signs a certificate signing request that an earlier step
saved with a fresh synthetic authority, as the owner of a CloudHSM cluster does.

A fixture runs with the botocore version that its model comes from. The fixtures
of the other version need another environment: requirements-newer-models.txt has
the SDK of the models that scripts/requirements-test.txt is too old for.
"""
from datetime import datetime, timedelta, timezone
from email import policy
from email.parser import Parser
import base64
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import secrets
import struct
import sys
import tempfile
import time
import urllib.error
import urllib.request
import zipfile
import zlib

import botocore
from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

FIXTURES = Path(__file__).with_name('catalog_fixtures')
MODELS = Path(__file__).parents[2] / 'internal/aws/catalog/models'
TOKEN = re.compile(r'\$\{([A-Za-z0-9_]+)\}')


def substitute(value, saved):
    if isinstance(value, str):
        whole = TOKEN.fullmatch(value)
        if whole:
            return saved[whole.group(1)]
        return TOKEN.sub(lambda m: str(saved[m.group(1)]), value)
    if isinstance(value, list):
        return [substitute(v, saved) for v in value]
    if isinstance(value, dict):
        return {k: substitute(v, saved) for k, v in value.items()}
    return value


def lookup(value, path):
    # Official configuration maps may contain literal dots in their keys.
    for part in re.findall(r'\["[^"\n]+"\]|\[\d+\]|[^.\[\]]+', path):
        if part.startswith('["'):
            value = value[json.loads(part[1:-1])]
        elif part.startswith('['):
            value = value[int(part[1:-1])]
        else:
            value = value[part]
    return value


def measure(response, path):
    return len(lookup(response, path[:-6])) if path.endswith('#count') else lookup(response, path)


def check_rendered_email(rendered, expected):
    message = Parser(policy=policy.default).parsestr(rendered)
    assert message.get_all('Subject') == [expected['subject']]
    assert message['MIME-Version'] == '1.0'
    assert all(not part.defects for part in message.walk())
    parts = list(message.iter_parts()) if message.is_multipart() else [message]
    if len(expected['parts']) > 1:
        assert message.get_content_type() == 'multipart/alternative'
    received = [(part.get_content_type(), part.get_content()) for part in parts]
    assert received == [tuple(part) for part in expected['parts']]


def zip_archive(entries):
    archive = io.BytesIO()
    with zipfile.ZipFile(archive, 'w') as target:
        for entry, text in entries.items():
            target.writestr(entry, text)
    return archive.getvalue()


def sign_request(text):
    """A certificate for a PEM request and the new self-signed root that issued it."""
    from cryptography import x509
    from cryptography.hazmat.primitives import hashes, serialization
    from cryptography.hazmat.primitives.asymmetric import ec
    from cryptography.x509.oid import NameOID
    key, request = ec.generate_private_key(ec.SECP256R1()), x509.load_pem_x509_csr(text.encode())
    name, now = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, 'fixture root')]), datetime.now(timezone.utc)

    def issue(subject, public, authority):
        certificate = x509.CertificateBuilder().subject_name(subject).issuer_name(name).public_key(public) \
            .serial_number(x509.random_serial_number()).not_valid_before(now - timedelta(days=1)).not_valid_after(now + timedelta(days=30)) \
            .add_extension(x509.BasicConstraints(ca=authority, path_length=None), critical=True).sign(key, hashes.SHA256())
        return certificate.public_bytes(serialization.Encoding.PEM).decode()
    return {'certificate': issue(request.subject, request.public_key(), False), 'trustAnchor': issue(name, key.public_key(), True)}


def zip_archive(entries):
    archive = io.BytesIO()
    with zipfile.ZipFile(archive, 'w') as files:
        for entry, text in entries.items():
            files.writestr(entry, text)
    return archive.getvalue()


def png(color, side=80):
    """A square PNG image of one color."""
    def chunk(kind, data):
        return struct.pack('>I', len(data)) + kind + data + struct.pack('>I', zlib.crc32(kind + data))
    rows = (b'\0' + bytes(color) * side) * side
    return b'\x89PNG\r\n\x1a\n' + chunk(b'IHDR', struct.pack('>IIBBBBB', side, side, 8, 2, 0, 0, 0)) + chunk(b'IDAT', zlib.compress(rows)) + chunk(b'IEND', b'')


def participant(team, actions):
    """The access token of an identity that may only call these actions."""
    team.control('PUT', '/_simulator/v1/iam/principals/catalog-participant/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': actions, 'Resource': '*'}]})
    return team.control('POST', '/_simulator/v1/access', {'Principal': 'catalog-participant'})['AccessToken']


def run_steps(team, fixture, steps, saved, called, token=None):
    # A first invocation of an agent waits for the start of the shared interpreter.
    primary = team.client(fixture['client'], token, config=Config(read_timeout=120) if fixture['client'] == 'bedrock-agentcore' else None)
    clients = {fixture['client']: primary}
    if fixture.get('inject_host_prefix') is False:
        # Official host prefixes (for example MWAA "api.") cannot address loopback.
        primary.meta.config.inject_host_prefix = False
    for step in steps:
        if 'control' in step:
            response = team.control(step.get('method', 'POST'), step['control'], substitute(step.get('args'), saved))
            saved.update({name: lookup(response, path) for name, path in step.get('save', {}).items()})
            for path, expected in step.get('expect', {}).items():
                assert measure(response, path) == substitute(expected, saved), (step['control'], response)
            continue
        if 'sign_csr' in step:
            signed = sign_request(substitute(step['sign_csr'], saved))
            saved.update({name: signed[path] for name, path in step['save'].items()})
            continue
        if 'pack' in step:
            for name, content in step['pack'].items():
                saved[name] = gzip.compress(content.encode()) if isinstance(content, str) else zip_archive(content)
            continue
        if 'put_zip' in step:
            url = substitute(step['put_zip'], saved)
            assert url.startswith(team.endpoint + '/'), url
            put = urllib.request.Request(url, data=zip_archive(step['entries']), method='PUT', headers={'X-Simulator-Token': token or team.token})
            with urllib.request.urlopen(put, timeout=5) as response:
                assert response.status == 200, response.status
            continue
        if 'send' in step:
            # A first run waits for the start of the shared interpreter.
            request = urllib.request.Request(team.endpoint + substitute(step['send'], saved), data=step['body'].encode(), method='POST',
                                             headers={'X-Simulator-Token': token or team.token, 'X-Simulator-Service': step['service'],
                                                      **step.get('request_headers', {})})
            try:
                response = urllib.request.urlopen(request, timeout=120)
            except urllib.error.HTTPError as error:
                response = error
            with response:
                answer = response.read().decode()
            assert response.status == step['status'] and step.get('answer', answer) == answer, (step['send'], response.status, answer)
            for header, value in step.get('headers', {}).items():
                assert response.headers[header] == value, (step['send'], header, response.headers[header])
            continue
        name = step.get('client', fixture['client'])
        if name not in clients:
            config = None
            if name == 's3':
                config = Config(request_checksum_calculation='when_required',
                                response_checksum_validation='when_required')
            clients[name] = team.client(name, token, config=config)
        client = team.client(name, participant(team, step['allow'])) if 'allow' in step else clients[name]
        args = substitute(step.get('args', {}), saved)
        operation = client.meta.method_to_api_mapping[step['op']]
        try:
            response = getattr(client, step['op'])(**args)
        except ClientError as error:
            if 'error' not in step:
                raise AssertionError(f"{name}.{step['op']} failed: {error.response['Error']}") from error
            assert error.response['Error']['Code'] == step['error'], (step, error.response['Error'])
            if 'status' in step:
                assert error.response['ResponseMetadata']['HTTPStatusCode'] == step['status'], (step, error.response['ResponseMetadata'])
            continue
        assert 'error' not in step, f"{fixture['client']}.{step['op']} unexpectedly succeeded"
        if step.get('await_account'):
            assert name == 'organizations' and step['op'] == 'describe_create_account_status'
            expires = time.monotonic() + 15
            while response['CreateAccountStatus']['State'] == 'IN_PROGRESS':
                assert time.monotonic() < expires, 'Organizations account creation timed out'
                time.sleep(0.1)
                response = client.describe_create_account_status(**args)
        if 'until' in step:
            # Bounded asynchronous state: repeat the same read until it settles.
            expires = time.monotonic() + 30
            while any(measure(response, path) != substitute(value, saved) for path, value in step['until'].items()):
                assert time.monotonic() < expires, f"{name}.{step['op']} did not reach {step['until']}"
                time.sleep(0.25)
                response = getattr(client, step['op'])(**args)
        # A step that names the fixture's own client calls an operation that EC2
        # serves outside the catalog.
        if client is primary and 'client' not in step:
            called.add(operation)
        if 'cur_delivery' in step:
            from cost_explorer import check_cur_delivery
            check_cur_delivery(client, args['Bucket'], response['Body'], substitute(step['cur_delivery'], saved))
        if "expect_mime" in step:
            check_rendered_email(response["RenderedTemplate"], step["expect_mime"])
        for name, path in step.get('save', {}).items():
            saved[name] = lookup(response, path)
        for path, expected in step.get('expect', {}).items():
            actual = measure(response, path)
            expected = team.endpoint if expected == '${team_endpoint}' else substitute(expected, saved)
            assert actual == expected, (step['op'], path, actual, expected)
        for path, expected in step.get('expect_contains', {}).items():
            assert substitute(expected, saved) in lookup(response, path), (step['op'], path, expected)
        for path, expected in step.get('expect_json', {}).items():
            actual = json.loads(lookup(response, path))
            values = substitute(expected, saved)
            assert actual == values, (step['op'], path, actual, values)
        if 'waiter' in step:
            wait = step['waiter']
            client.get_waiter(wait['name']).wait(
                **substitute(wait['args'], saved), WaiterConfig={'Delay': 1, 'MaxAttempts': 12})
        for path, text in step.get('expect_utf8_bytes', {}).items():
            streamed = lookup(response, path)
            assert (streamed.read() if hasattr(streamed, 'read') else streamed) == text.encode('utf-8'), (step['op'], path)
        for path, text in step.get('expect_download', {}).items():
            # A document URL carries its own credential and stays on this team's listener.
            target = lookup(response, path)
            assert target.startswith(team.endpoint + '/'), (step['op'], path, target)
            with urllib.request.urlopen(target, timeout=5) as document:
                assert document.read() == text.encode('utf-8'), (step['op'], path)
        # Binary payloads built at run time are compared with the saved bytes.
        for path, name in step.get('expect_saved_bytes', {}).items():
            streamed = lookup(response, path)
            assert (streamed.read() if hasattr(streamed, 'read') else streamed) == saved[name], (step['op'], path)


def sdk_version(path):
    """The botocore version of the model that a fixture runs against."""
    model = json.loads(path.read_text()).get('model', path.stem)
    return json.loads((MODELS / f'{model}.json').read_text())['source']['version']


def main(selected=None):
    fixtures = sorted(FIXTURES.glob('*.json'))
    if selected:
        fixtures = [f for f in fixtures if f.stem in selected]
    others = [f for f in fixtures if sdk_version(f) != botocore.__version__]
    if others:
        note = 'Not for botocore %s: ' % botocore.__version__ + ', '.join('%s (%s)' % (f.stem, sdk_version(f)) for f in others)
        if selected:
            raise SystemExit(note)
        print(note)
        fixtures = [f for f in fixtures if f not in others]
    assert fixtures, 'no catalog fixtures'
    borrowed = [f for f in fixtures if 'model' in json.loads(f.read_text())]
    metered = [f for f in fixtures if f.stem in ('ce', 'billingconductor')]
    savings = [f for f in fixtures if f.stem == 'savingsplans']
    guru = [f for f in fixtures if f.stem == 'devops-guru']
    wizard = [f for f in fixtures if f.stem == 'launch-wizard']
    controls = [f for f in fixtures if f.stem in ('controltower', 'controlcatalog')]
    health = [f for f in fixtures if f.stem == 'health']
    advisor = [f for f in fixtures if f.stem == 'trustedadvisor']
    optimizer = [f for f in fixtures if f.stem == 'compute-optimizer']
    artifact = [f for f in fixtures if f.stem == 'artifact']
    fabric = [f for f in fixtures if f.stem == 'appfabric']
    # A Bytes usage budget measures every visible S3 object of the team, so the
    # objects other fixtures keep until their cleanup would change its spend.
    budgets = [f for f in fixtures if f.stem == 'budgets']
    # ACM creates its own Private CA in the shared team before the Private CA
    # fixture verifies its cleanup. Isolate ACM when both fixtures are selected.
    acm = [f for f in fixtures if f.stem == 'acm' and any(p.stem == 'acm-pca' for p in fixtures)]
    supplied = [f for f in fixtures if 'operator_file' in json.loads(f.read_text())]
    own = [f for f in fixtures if f not in supplied and f not in borrowed and f not in metered and f not in savings and f not in wizard and f not in controls and f not in health and f not in advisor and f not in optimizer and f not in artifact and f not in fabric and f not in budgets and f not in guru and f not in acm]
    # A team can own only one organization. Keep each fixture that creates
    # one as a prerequisite (FMS, Serverless Application Repository) apart
    # from Organizations and from each other through restart and cleanup.
    shared = []
    for fixture in own:
        data = json.loads(fixture.read_text())
        creates_org = any(step.get('client') == 'organizations' and step.get('op') == 'create_organization'
                          for step in data['steps'])
        # SWF holds a decision across restart. Other fixtures can exhaust
        # its 60-second deadline before the team comes back up.
        holds_task = any('taskToken' in step.get('args', {}) for step in data.get('after_restart', []))
        if 'operator_file' in data:
            # Synthetic data only the operator supplies; team B starts without it.
            with tempfile.TemporaryDirectory(prefix='tcsim-operator-') as directory:
                path = Path(directory) / 'data.json'
                path.write_text(json.dumps(data['operator_file']['content']))
                run_group([fixture], (data['operator_file']['flag'], str(path)))
        elif creates_org or holds_task or data.get('own_team'):
            run_group([fixture])
        else:
            shared.append(fixture)
    if budgets:
        run_group(budgets)
    if metered:
        from cost_explorer import FLAGS
        for fixture in metered:
            run_group([fixture], FLAGS)
    if savings:
        from savings_plans import offerings_flags
        with offerings_flags() as flags:
            run_group(savings, flags)
    if guru:
        from devops_guru import insights_flags
        with insights_flags() as flags:
            run_group(guru, flags)
    if wizard:
        from launch_wizard import workloads_flags
        with workloads_flags() as flags:
            run_group(wizard, flags)
    if controls:
        # Operator-supplied synthetic controls; Control Tower creates its own
        # organization, so it runs apart from the Organizations fixture.
        from control_tower import controls_flags
        with controls_flags() as flags:
            run_group(controls, flags)
    if health:
        from health_events import events_flags
        with events_flags() as flags:
            run_group(health, flags)
    if advisor:
        # The operator-supplied synthetic data file; team B starts without it.
        from trusted_advisor import data_flags
        with data_flags() as flags:
            run_group(advisor, flags)
    if optimizer:
        from compute_optimizer import recommendations_flags
        with recommendations_flags() as flags:
            run_group(optimizer, flags)
    if artifact:
        from artifact_documents import documents_flags
        with documents_flags() as flags:
            run_group(artifact, flags)
    for fixture in supplied:
        operator_file = json.loads(fixture.read_text())['operator_file']
        with tempfile.TemporaryDirectory(prefix='tcsim-operator-') as directory:
            path = Path(directory) / 'records.json'
            path.write_text(json.dumps(operator_file['content']))
            run_group([fixture], (operator_file['flag'], str(path)))
    if fabric:
        from appfabric_destinations import tenants_flags
        with tenants_flags() as flags:
            run_group(fabric, flags)
    bedrock = [p for p in shared if p.stem == 'bedrock']
    # Config snapshots the whole team, including resources that other
    # fixtures deliberately keep until the shared restart.
    config = [p for p in shared if p.stem == 'config']
    for group in ([p for p in shared if p not in bedrock and p not in config], config, borrowed, acm):
        if group:
            run_group(group)
    if bedrock:
        run_group(bedrock, ('--bedrock-runtime-backend', 'ollama', '--bedrock-ollama-url',
                            'http://127.0.0.1:1', '--bedrock-model', 'local.fixture=offline:latest'))
    print('Catalog fixture lifecycles passed for', ', '.join(f.stem for f in fixtures))


def run_group(fixtures, owner_flags=()):
    with tempfile.TemporaryDirectory(prefix='tcsim-fixture-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-fixture-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start(owner_flags)
        b.start()
        try:
            descriptors = a.control('GET', '/_simulator/v1/capabilities')['services']['catalog']['descriptors']
            services = {s['model']: s for s in a.control('GET', descriptors)['services']}
            a.control('PUT', '/_simulator/v1/iam/principals/catalog-nobody/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = a.control('POST', '/_simulator/v1/access', {'Principal': 'catalog-nobody'})['AccessToken']
            states = {}
            for path in fixtures:
                fixture = json.loads(path.read_text())
                model = fixture.get('model', path.stem)
                assert model in services, f'{path.stem} fixture has no catalog service {model}'
                saved, called = {}, set()
                if model in ("timestream-write", "timestream-query", "backup"):
                    saved["sample_millis"] = str(time.time_ns() // 1_000_000)
                if model == "iotsitewise":
                    # Timestamps inside the documented ingestion window, and one outside it.
                    now = int(time.time())
                    saved.update(now_seconds=now - 120, next_seconds=now - 60, stale_seconds=now - 8 * 24 * 3600)
                if model == "groundstation":
                    # A contact is reserved at most 7 days ahead of the clock.
                    start = int(time.time()) + 24 * 3600
                    saved.update(contact_start=start, contact_end=start + 600, contact_limit=start - 1)
                if model == "detective":
                    # The scope of an investigation is at least 3 hours.
                    saved["scope_start"] = int(time.time()) - 4 * 3600
                if model == 'continuum':
                    # A policy exception must expire in the future, within 365 days.
                    saved['expires'] = (datetime.now(timezone.utc) + timedelta(days=30)).isoformat()
                if model == "elementalinference":
                    # A schedule action runs at least 1 hour ahead of the clock.
                    now = int(time.time())
                    saved.update(too_soon=now + 1800, tomorrow=now + 24 * 3600)
                if model == "iot":
                    now = int(time.time())
                    saved.update(audit_start=now - 3600, audit_end=now + 24 * 3600)
                first = fixture['steps'][0]
                # Query services answer AccessDenied; JSON and REST services
                # AccessDeniedException. A fixture names its code in "denied".
                denied = {**first, 'error': fixture.get('denied', 'AccessDeniedException'), 'status': fixture.get('denied_status', 403)}
                denied.pop('save', None)
                denied.pop('expect', None)
                run_steps(a, fixture, [denied], {}, set(), token=nobody)
                if model == 'cloud9':
                    from cloud9_session_fixture import issue_cloud9_identities
                    saved.update(issue_cloud9_identities(a))
                if model == 'billingconductor':
                    first_day = datetime.now(timezone.utc).date().replace(day=1)
                    next_month = (first_day + timedelta(days=32)).replace(day=1)
                    saved.update(periodStart=first_day.strftime('%Y-%m'), periodEnd=next_month.strftime('%Y-%m'))
                if model == 'ce':
                    from cost_explorer import capture_twice
                    saved.update(capture_twice(a))
                if model == 'application-autoscaling':
                    from application_autoscaling_metric_fixture import future_schedule, observe_target_tracking
                    saved['future_schedule'] = future_schedule()
                if model == 'discovery':
                    # No SDK operation registers an agent: the operator reports a synthetic one.
                    saved['agent'] = a.control('POST', '/_simulator/v1/discovery/agents', {
                        'hostName': 'discovery.example', 'ipAddress': '10.0.0.5', 'macAddress': '02:00:00:00:00:05',
                        'version': '2.0.0', 'health': 'HEALTHY'})['agentId']
                if model == 'mq':
                    # Credentials are generated for each run, never kept in the repository.
                    saved.update(password=secrets.token_urlsafe(16), password2=secrets.token_urlsafe(16))
                if model == 'xray':
                    from xray_traces import fixture_values
                    saved.update(fixture_values())
                if model == 'savingsplans':
                    from savings_plans import fixture_values
                    saved.update(fixture_values())
                if model in ('acm', 'ec2'):
                    from acm_certificates import fixture_values
                    saved.update(fixture_values())
                if model == 'gamelift':
                    from gamelift_hosting import fixture_values
                    saved.update(fixture_values(a))
                if model == 'evs':
                    # Licence keys of the documented form, generated per run.
                    from evs_environment import licence_key
                    saved.update(solution_key=licence_key(), vsan_key=licence_key())
                if model == 'socialmessaging':
                    # Meta's embedded signup is replaced by the local fixture token.
                    from social_messaging import fixture_values as social_values
                    saved.update(social_values(a))
                if model == 'efs':
                    from efs_mount_targets import native_network
                    saved.update(native_network(a))
                if model == 'comprehend':
                    from comprehend_classification import fixture_values
                    saved.update(fixture_values(a))
                if model in ('personalize', 'personalize-runtime'):
                    from personalize_popularity import fixture_values
                    saved.update(fixture_values())
                if model == 'storagegateway':
                    from storagegateway_appliance import fixture_values
                    saved.update(fixture_values(a))
                if model == 'braket':
                    from braket_quantum_tasks import fixture_values
                    saved.update(fixture_values(a))
                if model == 'lexv2-runtime':
                    # The runtime client cannot build a bot: the hook builds one with the models client.
                    from lex_conversation import fixture_values
                    saved.update(fixture_values(a))
                if model == 'bedrock-agentcore':
                    saved['package'] = zip_archive(fixture['package'])
                if model == 'rds-data':
                    # The Data API secret is generated per run; no password sits in the fixture.
                    saved['secret_string'] = json.dumps({'username': 'admin', 'password': secrets.token_urlsafe(16)})
                if model == 'sagemaker':
                    # Rows for a training that is still running when the next step stops it.
                    saved['long_training'] = '5,1\n' * 100000
                if model == 'ebs':
                    # Two blocks of the only size the direct APIs take, with their checksums.
                    for name, block in (('a', b'a' * 524288), ('b', b'b' * 524288)):
                        digest = hashlib.sha256(block).digest()
                        saved.update({f'block_{name}': block, f'sum_{name}': base64.b64encode(digest).decode(),
                                      f'linear_{name}': base64.b64encode(hashlib.sha256(digest).digest()).decode()})
                if model == 'rekognition':
                    # Plain generated colors and bytes stand for the images and the video; no picture is kept here.
                    for name, content in (('team', png((255, 0, 0))), ('visitor', png((0, 0, 255))), ('clip', b'synthetic video')):
                        saved.update({name: content, f'sum_{name}': hashlib.sha256(content).hexdigest()})
                if model == 'tnb':
                    # CSAR archives built per run; see tnb_packages.py.
                    from tnb_packages import fixture_values
                    saved.update(fixture_values())
                if model in ('ds', 'ds-data'):
                    # Directory and trust passwords are generated for each run, never kept in the repository.
                    saved.update(directory_password='Aa1' + secrets.token_hex(8), trust_password=secrets.token_hex(12))
                if model == 'managedblockchain':
                    # Generated per run so no literal password sits in the fixture.
                    saved['admin_password'] = 'Aa1' + secrets.token_hex(6)
                if model == 'servicecatalog':
                    from servicecatalog_provision import stage_template
                    saved.update(stage_template(a))
                if model == 'medical-imaging':
                    # Buckets, role and synthetic DICOM objects built per run.
                    from healthimaging_import import fixture_values as imaging_values
                    saved.update(imaging_values(a))
                if model in ('m2', 'ec2'):
                    # Runtime environments and EC2 endpoints need a VPC, subnets and a security group in native EC2.
                    from m2_environments import network
                    net = network(a)
                    saved.update(m2_vpc=net['vpc'], m2_subnet_a=net['subnets'][0], m2_subnet_b=net['subnets'][1], m2_group=net['group'])
                if model == 'vpc-lattice':
                    # A target group registers a native Lambda function.
                    from vpc_lattice_request import make_function
                    saved['function'] = make_function(a)
                if model == 'inspector2':
                    # Lambda standard scanning reads the package metadata in a native function's ZIP.
                    from vpc_lattice_request import make_function
                    saved['function'] = make_function(a, 'inspected', 'inspected-role', {
                        'requirements.txt': 'flask==2.2.0\n', 'demo-1.4.dist-info/METADATA': 'Metadata-Version: 2.1\nName: demo\nVersion: 1.4\n'})
                run_steps(a, fixture, fixture['steps'], saved, called)
                if model == 'application-autoscaling':
                    observe_target_tracking(a, saved['table'], saved['table_id'], saved['metric_namespace'], saved['metric_name'])
                if model == 'datazone':
                    from datazone_subscriptions import fixture_decisions
                    called.update(fixture_decisions(a, saved))
                if model == 'billingconductor':
                    from cost_explorer import capture_twice
                    capture_twice(a)
                run_steps(b, fixture, fixture.get('isolation', []), {}, set())
                states[path.stem] = (fixture, saved, called)
            a.stop()
            a.start([*owner_flags, *(flag for fixture, saved, _ in states.values() for flag in substitute(fixture.get('restart_flags', []), saved))])
            for name, (fixture, saved, called) in states.items():
                run_steps(a, fixture, fixture.get('after_restart', []), saved, called)
                run_steps(a, fixture, fixture.get('cleanup', []), saved, called)
                if name == 'firehose':
                    from firehose_records import native_case
                    called.update(native_case())
                if name == 'cloud9':
                    from cloud9_session_fixture import cleanup_cloud9_role
                    cleanup_cloud9_role(a)
                if name == 'lexv2-runtime':
                    from lex_conversation import cleanup_bot
                    cleanup_bot(a, saved['bot'])
                if name in ('ce', 'billingconductor'):
                    from cost_explorer import cleanup
                    cleanup(a)
                if name == 'sesv2':
                    from ses_local_mail import SINK, direct
                    ident = saved['sink_message']
                    receipt = json.loads(direct(a, 'GET', SINK+'/'+ident))
                    assert receipt['messageId'] == ident and receipt['outcome'] == 'delivered'
                    direct(a, 'DELETE', SINK+'/'+ident, expected=204)
                    direct(a, 'GET', SINK+'/'+ident, expected=404)
                bound = set(services[fixture.get('model', name)]['operations'])
                assert called <= bound, f'{name} called operations the model does not bind: {sorted(called - bound)}'
                # A fixture may exempt single operations that can never succeed in a
                # real-time run, each with the reason. Every other operation still must.
                exempt = fixture.get('not_exercised', {})
                assert set(exempt) <= bound and all(isinstance(reason, str) and reason for reason in exempt.values()), \
                    f'{name} exempts operations the model does not bind or gives no reason: {sorted(exempt)}'
                assert not set(exempt) & called, f'{name} exempts operations that succeeded: {sorted(set(exempt) & called)}'
                missing = bound - called - set(exempt)
                assert 'model' in fixture or not missing, f'{name} bound operations were not exercised: {sorted(missing)}'
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()


if __name__ == '__main__':
    main(set(sys.argv[1:]) or None)
