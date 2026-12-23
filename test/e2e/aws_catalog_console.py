"""Catalog console and served reference against the real binary and boto3.

The browser signs in with a real local token, uses only same-origin native
requests, and the SDK observes the same SQLite state. Desktop and 390 px
layouts are checked with axe; no AWS console screen is claimed.
"""
from contextlib import ExitStack, contextmanager
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import sys
import tempfile
import time
from urllib.parse import parse_qs, urlsplit

from playwright.sync_api import sync_playwright, expect
from reflow import assert_reflow
from aws_catalog import Team, refused
from service_quotas_catalog_sweep import check_service_quotas_catalog_view
from msk_configuration_scalar import check_msk_reference
from cloud9_memberships_console import check_cloud9_memberships

REPORTS = Path(os.environ.get('SIMULATOR_REPORTS', 'reports')).resolve()
# Optional directory for the two review screenshots (RDS list, reference Send).
SHOTS = os.environ.get('CATALOG_SHOTS')


def select_fms_policy_tab(page, team, tab, descriptor):
    """FMS needs the organization's default administrator for ListPolicies."""
    expect(page.get_by_text('No default administrator account', exact=True)).to_be_visible()
    fms = team.client('fms')
    orgs = team.client('organizations')
    refused('InvalidOperationException', fms.list_policies)
    account = orgs.create_organization()['Organization']['MasterAccountId']
    try:
        assert account == descriptor['account']
        fms.associate_admin_account(AdminAccount=account)
        try:
            admin = fms.get_admin_account()
            assert admin['RoleStatus'] == 'READY' and admin['AdminAccount'] == account
            target = descriptor['targetPrefix'] + '.ListPolicies'
            with page.expect_response(lambda r: r.request.headers.get('x-amz-target') == target) as policies:
                tab.click()
            assert policies.value.status == 200 and policies.value.json()['PolicyList'] == []
        finally:
            fms.disassociate_admin_account()
        refused('ResourceNotFoundException', fms.get_admin_account)
        refused('InvalidOperationException', fms.list_policies)
    finally:
        orgs.delete_organization()


def check_account_view(page, team, descriptor):
    """The account profile has a primary contact tab inside the account resource."""
    assert [r['kind'] for r in descriptor['resources']] == ['account', 'alternateContact']
    account = team.client('account')
    info = account.get_account_information()
    expect(page.get_by_role('heading', name='Account settings', exact=True)).to_be_visible()
    expect(page.get_by_role('tab')).to_have_text(['Account', 'Primary contact', 'Alternate contacts'])

    def read(tab, operation, body):
        page.get_by_role('tab', name=tab, exact=True).click()
        with page.expect_response(lambda response: response.url == team.endpoint + '/' + operation) as event:
            page.get_by_role('button', name='Load saved settings', exact=True).click()
        response = event.value
        assert response.status == 200 and response.request.method == 'POST'
        assert response.request.post_data_json == body
        expect(page.get_by_text('Loaded', exact=True)).to_be_visible()

    read('Account', 'getAccountInformation', {})
    expect(page.get_by_label('Account name', exact=True)).to_have_value(info['AccountName'])
    expect(page.get_by_text('Account ID ' + info['AccountId'], exact=False).first).to_be_visible()
    # This team has a fresh database. It is discarded after the test.
    contact = dict(AddressLine1='1 Example Street', City='Seattle', CountryCode='US',
                   FullName='Fixture Primary', PhoneNumber='+1 206 555 0100', PostalCode='98101')
    account.put_contact_information(ContactInformation=contact)
    read('Primary contact', 'getContactInformation', {})
    expect(page.get_by_label('Full name', exact=True)).to_have_value(contact['FullName'])
    page.get_by_role('tab', name='Alternate contacts', exact=True).click()
    alternate = {'Name': 'Fixture Ops', 'Title': 'Operations', 'Email address': 'ops@example.com',
                 'Phone number': '+1 555 0100'}
    save = page.get_by_role('button', name='Save changes', exact=True)
    expect(save).to_be_disabled()
    for label, value in alternate.items():
        page.get_by_label(label, exact=True).fill(value)
    save.click()
    expect(page.get_by_text('Saved', exact=True)).to_be_visible()
    entry = account.get_alternate_contact(AlternateContactType='OPERATIONS')['AlternateContact']
    assert entry['EmailAddress'] == alternate['Email address']
    read('Alternate contacts', 'getAlternateContact', {'AlternateContactType': 'OPERATIONS'})
    expect(page.get_by_label('Email address', exact=True)).to_have_value(entry['EmailAddress'])
    page.get_by_role('button', name='Delete contact', exact=True).click()
    page.get_by_role('dialog').get_by_role('button', name='Delete', exact=True).click()
    expect(page.get_by_text('Deleted', exact=True)).to_be_visible()
    refused('ResourceNotFoundException', lambda: account.get_alternate_contact(AlternateContactType='OPERATIONS'))


def check_scaling_view(page, team, descriptor):
    """A target is loaded by table name. There are no generic resource tabs."""
    assert descriptor['resources'] in (None, [])
    assert 'DescribeScalableTargets' in descriptor['operations']
    table = 'sweep-scaling-table'
    db = team.client('dynamodb')
    db.create_table(TableName=table, AttributeDefinitions=[{'AttributeName': 'id', 'AttributeType': 'S'}],
                    KeySchema=[{'AttributeName': 'id', 'KeyType': 'HASH'}],
                    ProvisionedThroughput={'ReadCapacityUnits': 2, 'WriteCapacityUnits': 7})
    scaling = team.client('application-autoscaling')
    scope = dict(ServiceNamespace='dynamodb', ResourceId='table/' + table, ScalableDimension='dynamodb:table:ReadCapacityUnits')

    def load():
        target = 'AnyScaleFrontendService.DescribeScalableTargets'
        with page.expect_response(lambda r: r.request.headers.get('x-amz-target') == target) as event:
            page.get_by_role('button', name='Load target', exact=True).click()
        response = event.value
        assert response.status == 200 and response.url == team.endpoint + '/'
        assert response.request.post_data_json['ResourceIds'] == ['table/' + table]
        return [(row['MinCapacity'], row['MaxCapacity']) for row in response.json()['ScalableTargets']]

    def shows(label, value):
        term = page.locator('dt').filter(has_text=re.compile('^' + label + '$'))
        expect(term.locator('xpath=following-sibling::dd')).to_have_text(str(value))

    def shows_table():
        expect(page.get_by_role('heading', name='table/' + table, exact=True)).to_be_visible()
        saved = db.describe_table(TableName=table)['Table']['ProvisionedThroughput']
        shows('Read capacity units', saved['ReadCapacityUnits'])
        shows('Write capacity units', saved['WriteCapacityUnits'])
        return saved['ReadCapacityUnits'], saved['WriteCapacityUnits']

    try:
        page.get_by_label('DynamoDB table name', exact=True).fill(table)
        assert load() == []
        shows('Registration', 'Unregistered')
        assert shows_table() == (2, 7)
        expect(page.get_by_label('Minimum capacity', exact=True)).to_be_visible()
        # A target below its minimum is raised to it.
        scaling.register_scalable_target(MinCapacity=3, MaxCapacity=9, **scope)
        assert load() == [(3, 9)]
        shows('Registration', 'Registered')
        shows('Current bounds', '3 – 9')
        assert shows_table() == (3, 7)
        scaling.deregister_scalable_target(**scope)
    finally:
        db.delete_table(TableName=table)


# A descriptor losing its resources must not silently turn into a scope-only test.
OPERATION_ONLY = frozenset("""
    application-autoscaling chime-sdk-meetings chime-sdk-messaging cloudcontrol
    comprehendmedical compute-optimizer controlcatalog controltower datasync devops-guru
    evs health iot-jobs-data kinesisanalyticsv2 lexv2-runtime marketplace-catalog
    neptune-graph payment-cryptography payment-cryptography-data personalize-runtime
    polly rds-data redshift-data route53-recovery-cluster sagemaker-a2i-runtime
    socialmessaging swf timestream-query trustedadvisor workspaces-instances
""".split())


def check_operation_view(page, team, descriptor):
    model = descriptor['model']
    assert descriptor['operations'] and descriptor['resources'] in (None, [])
    selector = page.get_by_role('button', name=re.compile('^Catalog service'))
    expect(selector).to_contain_text(descriptor['title'])
    if model == 'application-autoscaling':
        check_scaling_view(page, team, descriptor)
    elif model == 'cloudcontrol':
        expect(page.get_by_role('tab')).to_have_text(['Resources', 'Resource requests'])
        expect(page.get_by_role('heading', name='SSM parameters', exact=True)).to_be_visible()
        expect(page.get_by_role('button', name='Create parameter', exact=True)).to_be_visible()
    elif model == 'timestream-query':
        expect(page.get_by_role('link', name='Choose a table to query', exact=True)).to_be_visible()
    else:
        # The service selector exposes the supported operation count. Verify
        # the console renders the advertised support limits of this service.
        bounds = descriptor['bounds']
        assert bounds, model
        scope = page.get_by_role('button', name=re.compile('Simulator scope'))
        scope.click()
        expect(page.locator('.catalog-bounds li')).to_have_text(bounds)
        scope.click()
    expect(page.get_by_text('Request failed', exact=True)).to_have_count(0)
    expect(page.get_by_role('button', name='Retry', exact=True)).to_have_count(0)


# Dedicated panels expose native list operations even when there is no generic
# List/Create binding. Assert their precise resource and wire contracts.
DEDICATED = {
    'datapipeline': ('pipeline', 'Data Pipelines', 'DataPipeline.ListPipelines'),
    'discovery': ('importTask', 'Inventory imports', 'AWSPoseidonService_V2015_11_01.DescribeImportTasks'),
    'efs': ('fileSystem accessPoint accountPreferences', 'Elastic File System', 'GET /2015-02-01/file-systems'),
    'eks': ('cluster nodegroup accessEntry', 'Clusters', 'GET /clusters'),
    'launch-wizard': ('deployment', 'Deployments', 'POST /listDeployments'),
    'lightsail': ('disk staticIp', 'Lightsail disks and static IPs', 'Lightsail_20161128.GetDisks', 'Lightsail_20161128.GetStaticIps'),
    'mq': ('configuration broker', 'Amazon MQ brokers', 'GET /v1/brokers'),
    'notifications': ('notificationConfiguration', 'Notification configurations (0)', 'GET /notification-configurations'),
    'organizations': ('organization', 'No organization', 'AWSOrganizationsV20161128.DescribeOrganization'),
    'savingsplans': ('savingsPlan', 'Savings Plans', 'POST /DescribeSavingsPlans'),
}


RECORDS = {}


def sweep_record(create):
    """Creates one synthetic record through the API, yields the texts of its table row, then deletes it."""
    RECORDS[create.__name__.removeprefix('record_').replace('_', '-')] = contextmanager(create)
    return create


@sweep_record
def record_datapipeline(team):
    client = team.client('datapipeline')
    made = client.create_pipeline(name='sweep-pipeline', uniqueId='sweep')['pipelineId']
    yield ['sweep-pipeline', made, 'PENDING']
    client.delete_pipeline(pipelineId=made)


@sweep_record
def record_discovery(team):
    client, s3 = team.client('discovery'), team.client('s3')
    s3.create_bucket(Bucket='sweep-inventory')
    s3.put_object(Bucket='sweep-inventory', Key='servers.csv', Body='ExternalId,HostName,Applications\nsweep-asset,sweep.example,sweep application\n')
    task = client.start_import_task(name='sweep-import', importUrl='s3://sweep-inventory/servers.csv')['task']
    yield ['sweep-import', task['status'], '1 / 1']
    assert client.batch_delete_import_data(importTaskIds=[task['importTaskId']], deleteHistory=True)['errors'] == []
    s3.delete_object(Bucket='sweep-inventory', Key='servers.csv')
    s3.delete_bucket(Bucket='sweep-inventory')


@sweep_record
def record_efs(team):
    client = team.client('efs')
    made = client.create_file_system(CreationToken='sweep', Tags=[{'Key': 'Name', 'Value': 'sweep-files'}])
    yield [made['FileSystemId'], 'sweep-files', made['LifeCycleState'], made['ThroughputMode']]
    client.delete_file_system(FileSystemId=made['FileSystemId'])


@sweep_record
def record_eks(team):
    client = team.client('eks')
    client.create_cluster(name='sweep-cluster', version='1.36', roleArn='arn:aws:iam::000000000000:role/sweep',
                          resourcesVpcConfig={'subnetIds': ['subnet-0123456789abcdef0', 'subnet-0123456789abcdef1']})
    yield ['sweep-cluster']
    client.get_waiter('cluster_active').wait(name='sweep-cluster', WaiterConfig={'Delay': 1, 'MaxAttempts': 60})
    client.delete_cluster(name='sweep-cluster')
    client.get_waiter('cluster_deleted').wait(name='sweep-cluster', WaiterConfig={'Delay': 1, 'MaxAttempts': 60})


@sweep_record
def record_lightsail(team):
    client = team.client('lightsail')
    client.create_disk(diskName='sweep-disk', availabilityZone='us-east-1a', sizeInGb=8)
    client.allocate_static_ip(staticIpName='sweep-ip')
    yield ['sweep-disk', '8', 'us-east-1a', 'available']
    client.release_static_ip(staticIpName='sweep-ip')
    client.delete_disk(diskName='sweep-disk')


@sweep_record
def record_mq(team):
    client = team.client('mq')
    made = client.create_broker(BrokerName='sweep-broker', EngineType='ACTIVEMQ', EngineVersion='5.18', HostInstanceType='mq.t3.micro',
                                DeploymentMode='SINGLE_INSTANCE', PubliclyAccessible=False, SubnetIds=['subnet-0123456789abcdef0'],
                                Users=[{'Username': 'sweepuser', 'Password': secrets.token_hex(12)}])['BrokerId']
    while client.describe_broker(BrokerId=made)['BrokerState'] == 'CREATION_IN_PROGRESS':
        time.sleep(0.5)
    yield ['sweep-broker', 'RUNNING', 'ACTIVEMQ', 'SINGLE_INSTANCE', 'mq.t3.micro']
    client.delete_broker(BrokerId=made)
    # A deleted broker stays in the list until its deletion ends.
    while client.list_brokers()['BrokerSummaries']:
        time.sleep(0.5)


@sweep_record
def record_notifications(team):
    client = team.client('notifications')
    made = client.create_notification_configuration(name='sweep-alerts', description='Sweep', aggregationDuration='NONE')
    yield ['sweep-alerts', made['status'], made['arn']]
    client.delete_notification_configuration(arn=made['arn'])


@sweep_record
def record_organizations(team):
    client = team.client('organizations')
    made = client.create_organization()['Organization']
    yield [made['MasterAccountId'], 'ACTIVE']
    client.delete_organization()


@sweep_record
def record_apprunner(team):
    client = team.client('apprunner')
    made = client.create_service(ServiceName='sweep-service', SourceConfiguration={'ImageRepository': {
        'ImageIdentifier': 'public.ecr.aws/sweep/web:1', 'ImageRepositoryType': 'ECR_PUBLIC'}})['Service']
    yield ['sweep-service', made['ServiceUrl']]
    while client.describe_service(ServiceArn=made['ServiceArn'])['Service']['Status'] == 'OPERATION_IN_PROGRESS':
        time.sleep(0.5)
    client.delete_service(ServiceArn=made['ServiceArn'])


@sweep_record
def record_autoscaling(team):
    client = team.client('autoscaling')
    client.create_launch_configuration(LaunchConfigurationName='sweep-launch', ImageId='ami-0123456789abcdef0', InstanceType='t3.micro')
    client.create_auto_scaling_group(AutoScalingGroupName='sweep-group', LaunchConfigurationName='sweep-launch', MinSize=1, MaxSize=6,
                                     DesiredCapacity=4, AvailabilityZones=['us-east-1a'])
    yield ['sweep-group', 'sweep-launch', '4', '1', '6', '0']
    client.delete_auto_scaling_group(AutoScalingGroupName='sweep-group')
    client.delete_launch_configuration(LaunchConfigurationName='sweep-launch')


@sweep_record
def record_backup(team):
    client = team.client('backup')
    made = client.create_backup_vault(BackupVaultName='sweep-vault')
    yield ['sweep-vault', 'AVAILABLE', made['BackupVaultArn']]
    client.delete_backup_vault(BackupVaultName='sweep-vault')


@sweep_record
def record_wellarchitected(team):
    client = team.client('wellarchitected')
    made = client.create_workload(WorkloadName='sweep-shop', Description='Sweep', Environment='PREPRODUCTION',
                                  Lenses=['wellarchitected'], AwsRegions=['us-east-1'], ReviewOwner='sweep')
    yield ['sweep-shop', made['WorkloadArn']]
    client.delete_workload(WorkloadId=made['WorkloadId'], ClientRequestToken='sweep-delete')


@sweep_record
def record_dms(team):
    client = team.client('dms')
    made = client.create_replication_instance(ReplicationInstanceIdentifier='sweep-replication', ReplicationInstanceClass='dms.t3.micro')['ReplicationInstance']
    yield ['sweep-replication', made['ReplicationInstanceStatus'], 'dms.t3.micro', made['EngineVersion']]
    client.delete_replication_instance(ReplicationInstanceArn=made['ReplicationInstanceArn'])


@sweep_record
def record_grafana(team):
    client = team.client('grafana')
    made = client.create_workspace(accountAccessType='CURRENT_ACCOUNT', authenticationProviders=['SAML'], permissionType='CUSTOMER_MANAGED',
                                   workspaceRoleArn='arn:aws:iam::000000000000:role/sweep', workspaceName='sweep-grafana')['workspace']
    yield [made['id'], made['status'], made['grafanaVersion']]
    client.delete_workspace(workspaceId=made['id'])


@sweep_record
def record_sso_admin(team):
    client = team.client('sso-admin')
    made = client.create_instance(Name='sweep-center')['InstanceArn']
    yield ['sweep-center', 'ACTIVE', made]
    client.delete_instance(InstanceArn=made)


def expect_record(page, cells):
    row = page.get_by_role('row')
    for text in cells:
        row = row.filter(has=page.get_by_role('cell', name=text, exact=True).or_(page.get_by_role('rowheader', name=text, exact=True)))
    expect(row).to_have_count(1)
    expect(row).to_be_visible()


# Without operator data these services refuse every write, and their panels say why.
OPERATOR_DATA = {
    'launch-wizard': ('No workloads', lambda client: client.create_deployment(
        workloadName='LocalApp', deploymentPatternName='Single', name='sweep', specifications={'KeyPairName': 'sweep'})),
    'savingsplans': ('The operator supplied no offerings, so no plan can be purchased.', lambda client: client.create_savings_plan(
        savingsPlanOfferingId='33333333-3333-4333-8333-333333333333', commitment='1')),
}


def check_dedicated_record(page, team, model):
    """The panel and the API agree about one record, before and after its deletion."""
    if model in OPERATOR_DATA:
        reason, write = OPERATOR_DATA[model]
        expect(page.get_by_text(reason, exact=True).first).to_be_visible()
        refused('ResourceNotFoundException', lambda: write(team.client(model)))
        return
    refresh = page.get_by_role('button', name=re.compile('^Refresh( Clusters| migration inventory)?$')).first
    with RECORDS[model](team) as cells:
        refresh.click()
        expect_record(page, cells)
    refresh.click()
    expect(page.get_by_role('cell', name=cells[0], exact=True)).to_have_count(0)


def check_dedicated_panel(page, team, descriptor, option):
    model = descriptor['model']
    kinds, title, *reads = DEDICATED[model]
    assert [r['kind'] for r in descriptor['resources']] == kinds.split()
    assert all(not r['operations'].get(key) for r in descriptor['resources'] for key in ('list', 'create'))

    def matches(response, expected):
        request = response.request
        if ' ' in expected:
            method, path = expected.split()
            return request.method == method and response.url.partition('?')[0] == team.endpoint + path
        return request.headers.get('x-amz-target') == expected and response.url == team.endpoint + '/'

    with ExitStack() as wait:
        events = [wait.enter_context(page.expect_response(lambda r, read=read: matches(r, read))) for read in reads]
        option.click()
    for event in events:
        response = event.value
        if model == 'organizations':
            assert response.status == 400 and response.json()['__type'].split('#')[-1] == 'AWSOrganizationsNotInUseException'
        else:
            assert response.status == 200, (model, response.status)
    expect(page.get_by_role('heading', name=title, exact=True)).to_be_visible()
    check_dedicated_record(page, team, model)
    expect(page.get_by_text('Request failed', exact=True)).to_have_count(0)
    expect(page.get_by_role('button', name='Retry', exact=True)).to_have_count(0)


def check_versioned_edits(page, team, field, back):
    """A real native read sets the version used by exactly one edited record."""
    aws = team.client('network-firewall')
    name = 'catalog-edit-policy'
    policy = {'StatelessDefaultActions': ['aws:pass'], 'StatelessFragmentDefaultActions': ['aws:pass']}
    aws.create_firewall_policy(FirewallPolicyName=name, FirewallPolicy=policy, Description='initial description')

    def select_service(title):
        page.get_by_role('button', name=re.compile('^Catalog service')).click()
        page.get_by_role('option', name=re.compile('^' + re.escape(title))).click()

    def target(operation):
        return lambda response: response.request.headers.get('x-amz-target', '').endswith('.' + operation)

    def save_when(predicate):
        with page.expect_response(predicate) as pending:
            page.get_by_role('button', name='Save changes', exact=True).click()
        return pending.value

    try:
        select_service('AWS Network Firewall')
        page.get_by_role('link', name=name, exact=True).click()
        expect(page.get_by_text('initial description', exact=True)).to_be_visible()
        with page.expect_response(target('DescribeFirewallPolicy')) as first_read:
            page.get_by_role('button', name='Edit', exact=True).click()
        saved_description = field('Description')
        expect(saved_description).to_have_value('initial description')
        assert json.loads(field('FirewallPolicy').input_value()) == policy
        first_version = first_read.value.json()['UpdateToken']

        # Another authorized writer changes the record after Edit opened.
        # The browser must not silently re-read and overwrite that change.
        external = aws.update_firewall_policy(FirewallPolicyName=name, FirewallPolicy=policy,
                                              UpdateToken=first_version, Description='changed by SDK')
        next_version = external['UpdateToken']
        assert first_version != next_version
        saved_description.fill('stale browser edit')
        stale = save_when(target('UpdateFirewallPolicy'))
        assert stale.status == 400, stale.text()
        assert stale.request.post_data_json['UpdateToken'] == first_version
        expect(saved_description).to_have_value('stale browser edit')
        expect(page.get_by_text(re.compile('read it again before retrying')).first).to_be_visible()
        assert aws.describe_firewall_policy(FirewallPolicyName=name)['FirewallPolicyResponse']['Description'] == 'changed by SDK'

        page.get_by_role('button', name='Cancel', exact=True).click()
        page.get_by_role('button', name='Edit', exact=True).click()
        expect(saved_description).to_have_value('changed by SDK')
        saved_description.fill('current browser edit')
        current = save_when(target('UpdateFirewallPolicy'))
        assert current.ok, current.text()
        assert current.request.post_data_json['UpdateToken'] == next_version
        assert current.request.post_data_json['FirewallPolicy'] == policy
        expect(page.get_by_text('Resource updated.', exact=True)).to_be_visible()
        expect(page.get_by_text('current browser edit', exact=True)).to_be_visible()
        described = aws.describe_firewall_policy(FirewallPolicyName=name)
        assert described['FirewallPolicyResponse']['Description'] == 'current browser edit'
        assert described['FirewallPolicy'] == policy and described['UpdateToken'] != next_version
        back()
    finally:
        aws.delete_firewall_policy(FirewallPolicyName=name)

    video = team.client('kinesisvideo')
    name = 'catalog-edit-stream'
    arn = video.create_stream(StreamName=name, MediaType='video/h264', DataRetentionInHours=24)['StreamARN']
    try:
        select_service('Amazon Kinesis Video Streams')
        page.get_by_role('link', name=name, exact=True).click()
        expect(page.get_by_text('video/h264', exact=True)).to_be_visible()
        original = video.describe_stream(StreamARN=arn)['StreamInfo']
        video.update_stream(StreamARN=arn, CurrentVersion=original['Version'], MediaType='video/h265')
        media = video.describe_stream(StreamARN=arn)['StreamInfo']
        assert media['MediaType'] == 'video/h265' and media['Version'] != original['Version']
        refused('VersionMismatchException', lambda: video.update_stream(
            StreamARN=arn, CurrentVersion=original['Version'], MediaType='video/h266'))
        assert video.describe_stream(StreamARN=arn)['StreamInfo'] == media
        back()
        page.get_by_role('link', name=name, exact=True).click()
        expect(page.get_by_text('video/h265', exact=True)).to_be_visible()

        with page.expect_response(lambda response: urlsplit(response.url).path == '/describeStream') as read:
            page.get_by_role('button', name='Edit', exact=True).click()
        token = read.value.json()['StreamInfo']['Version']
        assert token == media['Version']
        hours = page.get_by_role('spinbutton', name='Retention (hours)', exact=True)
        expect(hours).to_have_value('24')
        video.update_data_retention(StreamARN=arn, CurrentVersion=token,
                                    Operation='INCREASE_DATA_RETENTION', DataRetentionChangeInHours=1)
        external = video.describe_stream(StreamARN=arn)['StreamInfo']
        assert external['DataRetentionInHours'] == 25 and external['Version'] != token
        hours.fill('30')
        stale = save_when(lambda response: urlsplit(response.url).path == '/updateDataRetention')
        assert stale.status == 400, stale.text()
        assert stale.request.post_data_json == {
            'StreamName': name, 'CurrentVersion': token,
            'Operation': 'INCREASE_DATA_RETENTION', 'DataRetentionChangeInHours': 6}
        assert stale.headers.get('x-amzn-errortype') == 'VersionMismatchException'
        expect(page.get_by_text(re.compile('read it again before retrying')).first).to_be_visible()
        expect(hours).to_have_value('30')
        assert video.describe_stream(StreamARN=arn)['StreamInfo'] == external

        page.get_by_role('button', name='Cancel', exact=True).click()
        with page.expect_response(lambda response: urlsplit(response.url).path == '/describeStream') as fresh:
            page.get_by_role('button', name='Edit', exact=True).click()
        assert fresh.value.json()['StreamInfo']['Version'] == external['Version']
        expect(hours).to_have_value('25')
        hours.fill('30')
        written = save_when(lambda response: urlsplit(response.url).path == '/updateDataRetention')
        assert written.status == 200, written.text()
        assert written.request.post_data_json == {
            'StreamName': name, 'CurrentVersion': external['Version'],
            'Operation': 'INCREASE_DATA_RETENTION', 'DataRetentionChangeInHours': 5}
        expect(page.get_by_text('Data retention period updated.', exact=True)).to_be_visible()
        expect(page.get_by_text('video/h265', exact=True)).to_be_visible()
        current = video.describe_stream(StreamARN=arn)['StreamInfo']
        assert current['MediaType'] == 'video/h265' and current['DataRetentionInHours'] == 30
        assert current['Version'] != external['Version']
        with page.expect_response(lambda response: urlsplit(response.url).path == '/describeStream') as saved:
            page.get_by_role('button', name='Edit', exact=True).click()
        assert saved.value.json()['StreamInfo']['Version'] == current['Version']
        expect(hours).to_have_value('30')
        page.get_by_role('button', name='Cancel', exact=True).click()
        back()
    finally:
        original_failure = sys.exception()
        try:
            video.delete_stream(StreamARN=arn)
            refused('ResourceNotFoundException', lambda: video.describe_stream(StreamARN=arn))
        except Exception:
            if original_failure is None:
                raise
            original_failure.add_note('Native Kinesis Video stream cleanup also failed.')


def check_appstream_app_block_create(page, team, create_action):
    """The dedicated app-block wizard reviews metadata without publishing it."""
    client = team.client('appstream')
    name, source = 'catalog-sweep-appblock', 's3://catalog-sweep-appblock'
    before = client.describe_app_blocks()['AppBlocks']
    assert all(row['Name'] != name for row in before)
    creates = []

    def observe(request):
        if request.headers.get('x-amz-target') == 'PhotonAdminProxyService.CreateAppBlock':
            creates.append(request)

    page.on('request', observe)
    try:
        expect(create_action).to_have_text('Create app block')
        create_action.click()
        expect(page.get_by_role('radio', name='WorkSpaces Applications', exact=True)).to_be_checked()
        expect(page.get_by_role('button', name='Next', exact=True)).to_be_visible()
        expect(page.get_by_role('button', name='Create', exact=True)).to_have_count(0)
        page.get_by_role('textbox', name='Name', exact=True).fill(name)
        page.get_by_role('textbox', name='S3 location', exact=True).fill(source)
        page.get_by_role('button', name='Next', exact=True).click()
        expect(page.get_by_role('heading', name='Review app block details', exact=True)).to_be_visible()
        expect(page.get_by_role('button', name='Create app block', exact=True)).to_be_visible()
        expect(page.get_by_role('button', name='Previous', exact=True)).to_be_visible()
        expect(page.get_by_text(name, exact=True)).to_be_visible()
        expect(page.get_by_text(source, exact=True)).to_be_visible()
        page.get_by_role('button', name='Cancel', exact=True).click()
        expect(page.get_by_role('heading', level=1, name='AWS service catalog')).to_be_visible()
        assert not creates, 'Review or cancellation issued CreateAppBlock'
        assert client.describe_app_blocks()['AppBlocks'] == before
    finally:
        page.remove_listener('request', observe)


def check_mq_configurations(context, team):
    # The console manages brokers. Exercise configuration JSON through
    # the shipped Scalar client in the same browser, then read it with boto3.
    for method, operation in (('get', 'ListConfigurations'), ('post', 'CreateConfiguration')):
        reference = context.new_page()
        errors = []
        reference.on('pageerror', lambda error: errors.append(type(error).__name__))
        try:
            assert reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=mq').status == 200
            reference.get_by_text(operation, exact=True).first.click()
            path = '/v1/configurations'
            reference.get_by_role('button', name=f'Test Request ({method} {path})', exact=True).click()
            dialog = reference.get_by_role('dialog').filter(
                has=reference.get_by_role('button', name='Close Client', exact=True))
            checkbox = dialog.get_by_role('checkbox', name='Include X-Simulator-Service in request', exact=True)
            checkbox.check()
            fields = {'name': 'console-config', 'engineType': 'ACTIVEMQ', 'engineVersion': '5.18'}
            if method == 'post':
                dialog.get_by_role('textbox').fill(json.dumps(fields))
            with reference.expect_response(lambda r: r.url == team.endpoint + path and r.request.method == method.upper()) as pending:
                dialog.get_by_role('button', name=re.compile(f'^Send {method} request to ')).click()
            response = pending.value
            req = response.request
            assert response.status == 200 and req.redirected_from is None and req.redirected_to is None
            assert req.header_value('x-simulator-service') == 'mq'
            assert req.header_value('cookie') and not req.header_value('authorization') and not req.header_value('x-simulator-token')
            if method == 'post':
                assert req.post_data_json == fields
                assert response.json()['name'] == 'console-config'
            else:
                assert [row['name'] for row in response.json()['configurations']] == ['sdk-config']
            rendered = dialog.locator('.response-section-content-body').filter(
                has=reference.get_by_role('link', name='Download Response Body', exact=True))
            expect(rendered).to_contain_text('console-config' if method == 'post' else 'sdk-config')
            assert not errors
        finally:
            reference.close()


def run():
    REPORTS.mkdir(parents=True, exist_ok=True)
    axe_path = Path(os.environ['AXE_SCRIPT'])
    provenance = json.loads((axe_path.parent / 'provenance.json').read_text())
    assert hashlib.sha256(axe_path.read_bytes()).hexdigest() == provenance['bundleSha256']
    outside, errors, operations, sequence = [], [], set(), []
    with tempfile.TemporaryDirectory(prefix='tcsim-catalog-ui-') as directory:
        team = Team(directory)
        team.start()
        try:
            registry, hosting = team.client('ecr'), team.client('amplify')
            with sync_playwright() as p:
                browser = p.chromium.launch(executable_path=os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium'), chromium_sandbox=True)
                context = browser.new_context(viewport={'width': 1440, 'height': 1000})

                def local_only(route):
                    target = urlsplit(route.request.url)
                    if target.netloc != urlsplit(team.endpoint).netloc:
                        outside.append(target.netloc)
                        route.abort()
                    else:
                        route.continue_()

                context.route('**/*', local_only)
                page = context.new_page()
                page.on('pageerror', lambda error: errors.append(str(error)))

                def observe(request):
                    target = request.headers.get('x-amz-target', '')
                    if target:
                        operations.add(target.rsplit('.', 1)[1])
                    elif request.headers.get('content-type', '').startswith('application/x-www-form-urlencoded') and request.post_data:
                        # Query protocol: the Action field names the operation.
                        operations.update(parse_qs(request.post_data).get('Action', []))
                        sequence.extend(parse_qs(request.post_data).get('Action', []))
                    elif request.headers.get('x-simulator-service'):
                        operations.add(request.method + ' ' + urlsplit(request.url).path.split('/')[1])

                page.on('request', observe)

                def audit(label):
                    for width in (1440, 390):
                        page.set_viewport_size({'width': width, 'height': 1000})
                        assert_reflow(page)
                        page.evaluate(axe_path.read_text())
                        result = page.evaluate("async()=>await axe.run(document,{runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})")
                        assert not result['violations'], [item['id'] for item in result['violations']]
                        page.screenshot(path=str(REPORTS / f'catalog-{label}-{width}.png'), animations='disabled')
                    page.set_viewport_size({'width': 1440, 'height': 1000})

                # The catalog view is a list page, a separate Create page and
                # a resource page. Fields are addressed by official member
                # name (each form control's id), labels by derived names.
                def field(member):
                    return page.locator(f'[id="catalog-field-{member}"]')

                def open_create(label=None):
                    # The RDS page also has a DocumentDB snapshot action. The header
                    # and empty state can both offer the same catalog action.
                    name = 'Create ' + label if label else re.compile('^Create ')
                    page.get_by_role('button', name=name, exact=bool(label)).first.click()
                    expect(page.get_by_role('button', name='Create', exact=True)).to_be_visible()

                def back():
                    page.get_by_role('navigation', name='Catalog location').get_by_role('link').nth(1).click()
                    expect(page.get_by_role('heading', level=1, name='AWS service catalog')).to_be_visible()

                def delete_row(name, cancel=False):
                    page.get_by_role('radio', name=name, exact=True).click()
                    page.get_by_role('button', name='Delete', exact=True).click()
                    page.get_by_role('dialog').get_by_role('button', name='Cancel' if cancel else 'Delete').click()

                page.goto(team.endpoint + '/_simulator/console/')
                page.get_by_label('Access token', exact=True).fill(team.token)
                page.get_by_role('button', name='Open sandbox', exact=True).click()
                page.get_by_role('button', name='Services', exact=True).click()
                page.get_by_role('menuitem', name='Service catalog', exact=True).click()
                expect(page.get_by_role('heading', level=1, name='AWS service catalog')).to_be_visible()
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Elastic Container Registry')).click()
                open_create()
                field('repositoryName').fill('console/web')
                page.get_by_role('button', name='Create', exact=True).click()
                expect(page.get_by_text('Resource created.')).to_be_visible()
                expect(page.get_by_role('link', name='console/web')).to_be_visible()
                assert [r['repositoryName'] for r in registry.describe_repositories()['repositories']] == ['console/web']
                audit('ecr-list')
                page.get_by_role('link', name='console/web').click()
                expect(page.get_by_text('000000000000.dkr.ecr.us-east-1.amazonaws.com/console/web')).to_be_visible()
                back()
                registry.create_repository(repositoryName='sdk/made')
                page.get_by_role('button', name='Refresh').click()
                expect(page.get_by_role('link', name='sdk/made')).to_be_visible()
                delete_row('console/web', cancel=True)
                assert len(registry.describe_repositories()['repositories']) == 2, 'cancel deleted state'
                delete_row('console/web')
                expect(page.get_by_text('Resource deleted.')).to_be_visible()
                assert [r['repositoryName'] for r in registry.describe_repositories()['repositories']] == ['sdk/made']
                open_create()
                field('repositoryName').fill('sdk/made')
                page.get_by_role('button', name='Create', exact=True).click()
                expect(page.get_by_text('The repository sdk/made already exists.', exact=False).first).to_be_visible()
                # A refused create keeps its form and values; Cancel returns to the list.
                page.get_by_role('button', name='Cancel', exact=True).click()
                # Wire names: Amazon MQ serializes lowerCamel keys. The console
                # must send and read them as SDKs do.
                broker = team.client('mq')
                broker.create_configuration(Name='sdk-config', EngineType='ACTIVEMQ', EngineVersion='5.18')
                from mq_broker import wait_for
                created = broker.create_broker(BrokerName='sdk-broker', EngineType='ACTIVEMQ', EngineVersion='5.17.6',
                    HostInstanceType='mq.t3.micro', DeploymentMode='SINGLE_INSTANCE', PubliclyAccessible=False,
                    SubnetIds=['subnet-0123456789abcdef0'],
                    Users=[{'Username': 'admin1', 'Password': secrets.token_urlsafe(16)}])
                broker_id = created['BrokerId']
                wait_for(broker, broker_id, 'RUNNING')
                broker.update_broker(BrokerId=broker_id, EngineVersion='5.17.7')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon MQ')).click()
                row = page.get_by_role('row').filter(has=page.get_by_text('sdk-broker', exact=True))
                expect(row).to_contain_text('RUNNING')
                row.get_by_role('radio').click()
                expect(page.get_by_text(created['BrokerArn'], exact=False).first).to_be_visible()
                expect(page.get_by_text('Pending until reboot: engine 5.17.7', exact=True)).to_be_visible()
                page.get_by_role('button', name='Reboot broker', exact=True).click()
                expect(page.get_by_text('Reboot accepted', exact=True)).to_be_visible()
                assert wait_for(broker, broker_id, 'RUNNING')['EngineVersion'] == '5.17.7'
                broker.delete_broker(BrokerId=broker_id)
                check_mq_configurations(context, team)
                configurations = broker.list_configurations()['Configurations']
                assert sorted(c['Name'] for c in configurations) == ['console-config', 'sdk-config'], configurations
                for configuration in configurations:
                    broker.delete_configuration(ConfigurationId=configuration['Id'])
                check_versioned_edits(page, team, field, back)
                # Identifier-only lists: ECS ListClusters and ListTaskDefinitions
                # return ARNs; each opens through its describe operation.
                containers = team.client('ecs')
                containers.create_cluster(clusterName='sdk-cluster')
                task = containers.register_task_definition(
                    family='sdk-web', requiresCompatibilities=['FARGATE'], networkMode='awsvpc', cpu='256', memory='512',
                    containerDefinitions=[{'name': 'web', 'image': 'public.ecr.aws/nginx/nginx:latest', 'essential': True}])['taskDefinition']['taskDefinitionArn']
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Elastic Container Service')).click()
                cluster = containers.describe_clusters(clusters=['sdk-cluster'])['clusters'][0]['clusterArn']
                expect(page.get_by_role('link', name=cluster)).to_be_visible()
                page.get_by_role('link', name=cluster).click()
                expect(page.get_by_text('sdk-cluster', exact=True).first).to_be_visible()
                back()
                page.get_by_role('tab', name='Task definitions', exact=True).click()
                expect(page.get_by_role('link', name=task)).to_be_visible()
                page.get_by_role('link', name=task).click()
                expect(page.get_by_text('sdk-web', exact=True).first).to_be_visible()
                back()
                containers.deregister_task_definition(taskDefinition=task)
                containers.delete_cluster(cluster='sdk-cluster')
                # Summary identity keys: Athena lists DataCatalogSummary.CatalogName.
                queries = team.client('athena')
                queries.create_data_catalog(Name='sdk_catalog', Type='GLUE', Parameters={'catalog-id': '000000000000'})
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Athena')).click()
                page.get_by_role('tab', name='Data catalogs', exact=True).click()
                expect(page.get_by_role('link', name='sdk_catalog')).to_be_visible()
                page.get_by_role('link', name='sdk_catalog').click()
                expect(page.get_by_text('GLUE', exact=True).first).to_be_visible()
                back()
                queries.delete_data_catalog(Name='sdk_catalog')
                # Fixed list inputs: Bedrock lists application profiles only.
                models = team.client('bedrock')
                profile = models.create_inference_profile(inferenceProfileName='sdk-profile', modelSource={'copyFrom': 'arn:aws:bedrock:us-east-1::foundation-model/anthropic.claude-v2'})['inferenceProfileArn']
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Bedrock(?! AgentCore)')).click()
                page.get_by_role('tab', name='Inference profiles', exact=True).click()
                expect(page.get_by_role('link', name='sdk-profile')).to_be_visible()
                page.get_by_role('link', name='sdk-profile').click()
                expect(page.get_by_text(profile, exact=True).first).to_be_visible()
                back()
                models.delete_inference_profile(inferenceProfileIdentifier=profile)
                # Account inputs: Glacier sends the caller account "-", and
                # Budgets sends the simulator account as AccountId.
                vaults = team.client('glacier')
                vaults.create_vault(accountId='-', vaultName='sdk-vault')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon S3 Glacier')).click()
                page.get_by_role('tab', name='Vaults', exact=True).click()
                expect(page.get_by_role('link', name='sdk-vault')).to_be_visible()
                page.get_by_role('link', name='sdk-vault').click()
                expect(page.get_by_text('arn:aws:glacier:us-east-1:000000000000:vaults/sdk-vault', exact=True).first).to_be_visible()
                back()
                delete_row('sdk-vault')
                expect(page.get_by_text('Resource deleted.')).to_be_visible()
                assert vaults.list_vaults(accountId='-')['VaultList'] == []
                spending = team.client('budgets')
                spending.create_budget(AccountId='000000000000', Budget={'BudgetName': 'sdk-budget', 'BudgetType': 'COST', 'TimeUnit': 'MONTHLY', 'BudgetLimit': {'Amount': '10', 'Unit': 'USD'}})
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^AWS Budgets')).click()
                page.get_by_role('tab', name='Budgets', exact=True).click()
                expect(page.get_by_role('link', name='sdk-budget')).to_be_visible()
                page.get_by_role('link', name='sdk-budget').click()
                expect(page.get_by_text('MONTHLY', exact=True).first).to_be_visible()
                back()
                spending.delete_budget(AccountId='000000000000', BudgetName='sdk-budget')
                # ARN-only parents: Cloud Directory facets live under schema ARNs.
                directory = team.client('clouddirectory')
                schema = directory.create_schema(Name='sdk_org')['SchemaArn']
                directory.create_facet(SchemaArn=schema, Name='person', ObjectType='LEAF_NODE', FacetStyle='DYNAMIC')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Cloud Directory')).click()
                page.get_by_role('tab', name='Facets', exact=True).click()
                expect(page.get_by_role('link', name='person')).to_be_visible()
                directory.delete_facet(SchemaArn=schema, Name='person')
                directory.delete_schema(SchemaArn=schema)
                # Lookups send the identity the member accepts (AppConfig IDs), and
                # REST payload outputs open unwrapped (App Mesh meshes).
                configs = team.client('appconfig')
                application = configs.create_application(Name='sdk-app')['Id']
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^AWS AppConfig')).click()
                page.get_by_role('tab', name='Applications', exact=True).click()
                page.get_by_role('link', name='sdk-app').click()
                expect(page.get_by_text(application, exact=True).first).to_be_visible()
                back()
                delete_row('sdk-app')
                expect(page.get_by_text('Resource deleted.')).to_be_visible()
                assert configs.list_applications()['Items'] == []
                meshes = team.client('appmesh')
                meshes.create_mesh(meshName='sdk-mesh')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^AWS App Mesh')).click()
                page.get_by_role('tab', name='Meshes', exact=True).click()
                page.get_by_role('link', name='sdk-mesh').click()
                expect(page.get_by_text('sdk-mesh', exact=True).first).to_be_visible()
                expect(page.get_by_text('No details', exact=False)).to_have_count(0)
                back()
                meshes.delete_mesh(meshName='sdk-mesh')
                # A REST-JSON parent and child through the same generic view.
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^AWS Amplify')).click()
                open_create()
                field('name').fill('console-site')
                page.get_by_role('button', name='Create', exact=True).click()
                expect(page.get_by_role('link', name='console-site')).to_be_visible()
                page.get_by_role('tab', name='Branches', exact=True).click()
                open_create()
                field('branchName').fill('main')
                page.get_by_role('button', name='Create', exact=True).click()
                expect(page.get_by_role('link', name='main')).to_be_visible()
                app = hosting.list_apps()['apps'][0]
                assert [b['branchName'] for b in hosting.list_branches(appId=app['appId'])['branches']] == ['main']
                audit('amplify-branch')
                # Choosing another parent loads its children and keeps the choice.
                second = hosting.create_app(name='sdk-site')['app']
                page.get_by_role('button', name='Refresh').click()
                page.get_by_role('button', name=re.compile('^App ')).click()
                page.get_by_role('option', name='sdk-site').click()
                expect(page.get_by_role('link', name='main')).to_have_count(0)
                open_create()
                field('branchName').fill('dev')
                page.get_by_role('button', name='Create', exact=True).click()
                expect(page.get_by_role('link', name='dev')).to_be_visible()
                assert [b['branchName'] for b in hosting.list_branches(appId=second['appId'])['branches']] == ['dev']
                assert [b['branchName'] for b in hosting.list_branches(appId=app['appId'])['branches']] == ['main']
                hosting.delete_branch(appId=second['appId'], branchName='dev')
                hosting.delete_app(appId=second['appId'])
                page.get_by_role('tab', name='Apps', exact=True).click()
                delete_row('console-site')
                expect(page.get_by_text('dependent resources', exact=False)).to_be_visible()
                assert len(hosting.list_apps()['apps']) == 1
                # Query protocol: RDS sends botocore's form bodies and reads XML.
                databases = team.client('rds')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Relational Database Service')).click()
                expect(page.get_by_role('tab', name='DB subnet groups', exact=True)).to_be_visible()
                open_create('DB subnet group')
                field('DBSubnetGroupName').fill('Console-Subnets')
                field('DBSubnetGroupDescription').fill('console subnets')
                field('SubnetIds').fill('subnet-0a1b2c3d, subnet-4e5f6a7b')
                page.get_by_role('button', name='Create', exact=True).click()
                expect(page.get_by_text('Resource created.')).to_be_visible()
                expect(page.get_by_role('link', name='console-subnets')).to_be_visible()
                groups = databases.describe_db_subnet_groups()['DBSubnetGroups']
                assert [(g['DBSubnetGroupName'], [s['SubnetIdentifier'] for s in g['Subnets']]) for g in groups] == [('console-subnets', ['subnet-0a1b2c3d', 'subnet-4e5f6a7b'])], groups
                audit('rds-list')
                if SHOTS:
                    Path(SHOTS).mkdir(parents=True, exist_ok=True)
                    page.screenshot(path=str(Path(SHOTS) / 'list.png'), animations='disabled')
                    page.set_viewport_size({'width': 390, 'height': 1000})
                    assert_reflow(page)
                    page.screenshot(path=str(Path(SHOTS) / 'list-mobile.png'), animations='disabled', full_page=True)
                    page.set_viewport_size({'width': 1440, 'height': 1000})
                databases.add_tags_to_resource(ResourceName=groups[0]['DBSubnetGroupArn'], Tags=[{'Key': 'stage', 'Value': 'console-dev'}])
                page.get_by_role('link', name='console-subnets').click()
                expect(page.get_by_text(groups[0]['DBSubnetGroupArn'], exact=True).first).to_be_visible()
                expect(page.get_by_text('subnet-4e5f6a7b', exact=False).first).to_be_visible()
                expect(page.get_by_text('console-dev', exact=False).first).to_be_visible()
                back()
                # Service faults keep their official code and message.
                open_create('DB subnet group')
                field('DBSubnetGroupName').fill('console-subnets')
                field('DBSubnetGroupDescription').fill('again')
                field('SubnetIds').fill('subnet-0a1b2c3d, subnet-4e5f6a7b')
                page.get_by_role('button', name='Create', exact=True).click()
                expect(page.get_by_text('DBSubnetGroupAlreadyExists: ', exact=False).first).to_be_visible()
                # A refused create keeps its form and values; Cancel returns to the list.
                page.get_by_role('button', name='Cancel', exact=True).click()
                delete_row('console-subnets')
                expect(page.get_by_text('Resource deleted.')).to_be_visible()
                assert databases.describe_db_subnet_groups()['DBSubnetGroups'] == []
                # Every other RDS kind: create, list, open with tags, delete.
                for kind, values, name, arn_key, describe in [
                        ('dbParameterGroup', {'DBParameterGroupName': 'Console-Params', 'DBParameterGroupFamily': 'mysql8.0', 'Description': 'console'}, 'console-params', 'DBParameterGroupArn',
                         lambda: databases.describe_db_parameter_groups()['DBParameterGroups']),
                        ('dbClusterParameterGroup', {'DBClusterParameterGroupName': 'console-cluster', 'DBParameterGroupFamily': 'aurora-postgresql16', 'Description': 'console'}, 'console-cluster', 'DBClusterParameterGroupArn',
                         lambda: databases.describe_db_cluster_parameter_groups()['DBClusterParameterGroups']),
                        ('optionGroup', {'OptionGroupName': 'console-options', 'EngineName': 'mysql', 'MajorEngineVersion': '8.0', 'OptionGroupDescription': 'console'}, 'console-options', 'OptionGroupArn',
                         lambda: databases.describe_option_groups()['OptionGroupsList'])]:
                    tab = {'dbParameterGroup': 'DB parameter groups', 'dbClusterParameterGroup': 'DB cluster parameter groups', 'optionGroup': 'Option groups'}[kind]
                    page.get_by_role('tab', name=tab, exact=True).click()
                    open_create({'dbParameterGroup': 'DB parameter group', 'dbClusterParameterGroup': 'DB cluster parameter group',
                                 'optionGroup': 'option group'}[kind])
                    for member, value in values.items():
                        field(member).fill(value)
                    page.get_by_role('button', name='Create', exact=True).click()
                    expect(page.get_by_role('link', name=name)).to_be_visible()
                    created = describe()
                    assert len(created) == 1 and created[0][arn_key].endswith(':' + name), created
                    databases.add_tags_to_resource(ResourceName=created[0][arn_key], Tags=[{'Key': 'kind', 'Value': kind}])
                    page.get_by_role('link', name=name).click()
                    expect(page.get_by_text(created[0][arn_key], exact=True).first).to_be_visible()
                    expect(page.get_by_role('cell', name=kind, exact=True)).to_be_visible()
                    back()
                    delete_row(name)
                    expect(page.get_by_text('Resource deleted.')).to_be_visible()
                    assert describe() == [], kind
                # Generic edit, tag and complex-create controls. Each write is
                # the service's native request; boto3 reads the result back.
                create_form = page.locator('form').filter(has=page.get_by_role('button', name='Create', exact=True))
                edit_form = page.locator('form').filter(has=page.get_by_role('button', name='Save changes', exact=True))

                def create(values, open_page=True):
                    if open_page:
                        open_create()
                    for member, value in values.items():
                        create_form.locator(f'[id="catalog-field-{member}"]').fill(value)
                    create_form.get_by_role('button', name='Create', exact=True).click()

                def edit(values):
                    page.get_by_role('button', name='Edit', exact=True).click()
                    expect(page.get_by_role('heading', level=1, name=re.compile('^Edit '))).to_be_visible()
                    for member, value in values.items():
                        edit_form.locator(f'[id="catalog-field-{member}"]').fill(value)

                def save():
                    edit_form.get_by_role('button', name='Save changes', exact=True).click()
                    expect(page.get_by_text('Resource updated.')).to_be_visible()

                def add_tag(key, value):
                    page.locator('[id="catalog-tag-key"]').fill(key)
                    page.locator('[id="catalog-tag-value"]').fill(value)
                    page.get_by_role('button', name='Add tag', exact=True).click()
                    expect(page.get_by_text('Tag added.')).to_be_visible()

                def remove_tag(key):
                    page.get_by_role('button', name='Remove tag ' + key, exact=True).click()
                    expect(page.get_by_text('Tag removed.')).to_be_visible()

                def delete(name):
                    # From the resource page, as an AWS console's Delete action.
                    expect(page.get_by_role('heading', level=1, name=name, exact=True)).to_be_visible()
                    page.get_by_role('button', name='Delete', exact=True).click()
                    page.get_by_role('dialog').get_by_role('button', name='Delete').click()
                    expect(page.get_by_text('Resource deleted.')).to_be_visible()

                shots = Path(SHOTS) if SHOTS else None
                # RDS (Query): Tags at creation, ModifyDBSubnetGroup, AddTagsToResource and RemoveTagsFromResource.
                page.get_by_role('tab', name='DB subnet groups', exact=True).click()
                open_create('DB subnet group')
                sent = sequence.count('CreateDBSubnetGroup')
                create_form.get_by_role('button', name='Create', exact=True).click()
                # Required members are refused at their fields before any request.
                expect(page.get_by_text('Required.', exact=True)).to_have_count(3)
                assert sequence.count('CreateDBSubnetGroup') == sent, 'an incomplete create was sent'
                for member, value in {'DBSubnetGroupName': 'edit-subnets', 'DBSubnetGroupDescription': 'before', 'SubnetIds': 'subnet-0a1b2c3d, subnet-4e5f6a7b',
                                      'Tags': 'team=console\nstage=dev'}.items():
                    field(member).fill(value)
                audit('rds-create')
                if shots:
                    page.screenshot(path=str(shots / 'create.png'), animations='disabled', full_page=True)
                create({}, open_page=False)
                expect(page.get_by_role('link', name='edit-subnets')).to_be_visible()
                arn = databases.describe_db_subnet_groups(DBSubnetGroupName='edit-subnets')['DBSubnetGroups'][0]['DBSubnetGroupArn']
                assert databases.list_tags_for_resource(ResourceName=arn)['TagList'] == [{'Key': 'stage', 'Value': 'dev'}, {'Key': 'team', 'Value': 'console'}]
                page.get_by_role('link', name='edit-subnets').click()
                expect(page.get_by_role('button', name='Remove tag team')).to_be_visible()
                edit({})
                expect(field('DBSubnetGroupDescription')).to_have_value('before')
                # A required member left empty is refused before any request.
                edit_form.get_by_role('button', name='Save changes', exact=True).click()
                expect(page.get_by_text('Required.', exact=True)).to_be_visible()
                assert 'ModifyDBSubnetGroup' not in operations, 'an incomplete edit was sent'
                field('DBSubnetGroupDescription').fill('after')
                field('SubnetIds').fill('subnet-0a1b2c3d, subnet-4e5f6a7b, subnet-0123456789abcdef0')
                audit('rds-edit')
                if shots:
                    page.screenshot(path=str(shots / 'edit.png'), animations='disabled')
                save()
                group = databases.describe_db_subnet_groups(DBSubnetGroupName='edit-subnets')['DBSubnetGroups'][0]
                assert group['DBSubnetGroupDescription'] == 'after' and len(group['Subnets']) == 3, group
                add_tag('owner', 'ui')
                remove_tag('stage')
                assert databases.list_tags_for_resource(ResourceName=arn)['TagList'] == [{'Key': 'owner', 'Value': 'ui'}, {'Key': 'team', 'Value': 'console'}]
                expect(page.get_by_role('button', name='Remove tag owner')).to_be_visible()
                expect(page.get_by_role('button', name='Remove tag stage')).to_have_count(0)
                audit('rds-detail')
                if shots:
                    page.screenshot(path=str(shots / 'detail.png'), animations='disabled', full_page=True)
                delete('edit-subnets')
                assert databases.describe_db_subnet_groups()['DBSubnetGroups'] == []
                # ElastiCache (Query): a user needs the AuthenticationMode structure.
                caches = team.client('elasticache')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon ElastiCache')).click()
                page.get_by_role('tab', name='Users', exact=True).click()
                user = {'UserId': 'console-user', 'UserName': 'console-user', 'Engine': 'valkey', 'AccessString': 'on ~app:* +@read',
                        'AuthenticationMode': '{"Type": "cert"}', 'Tags': 'team=cache'}
                create(user)
                expect(page.get_by_text('AuthenticationMode.Type: must be one of password, no-password-required, iam.').first).to_be_visible()
                assert caches.describe_users()['Users'] == [], 'an invalid value was sent'
                create({'AuthenticationMode': '{"Type": "iam"}'}, open_page=False)
                expect(page.get_by_role('link', name='console-user')).to_be_visible()
                made = caches.describe_users(UserId='console-user')['Users'][0]
                assert made['Authentication']['Type'] == 'iam' and made['AccessString'] == 'on ~app:* +@read', made
                assert caches.list_tags_for_resource(ResourceName=made['ARN'])['TagList'] == [{'Key': 'team', 'Value': 'cache'}]
                if shots:
                    page.screenshot(path=str(shots / 'console-elasticache-user.png'), animations='disabled')
                page.get_by_role('link', name='console-user').click()
                expect(page.get_by_role('button', name='Remove tag team')).to_be_visible()
                edit({'AccessString': 'on ~* +@all'})
                save()
                assert caches.describe_users(UserId='console-user')['Users'][0]['AccessString'] == 'on ~* +@all'
                delete('console-user')
                assert caches.describe_users()['Users'] == []
                page.get_by_role('tab', name='Cache subnet groups', exact=True).click()
                create({'CacheSubnetGroupName': 'console-cache', 'CacheSubnetGroupDescription': 'before', 'SubnetIds': 'subnet-0a1b2c3d'})
                page.get_by_role('link', name='console-cache').click()
                edit({'CacheSubnetGroupDescription': 'after', 'SubnetIds': 'subnet-0a1b2c3d, subnet-4e5f6a7b'})
                save()
                cache_group = caches.describe_cache_subnet_groups(CacheSubnetGroupName='console-cache')['CacheSubnetGroups'][0]
                assert cache_group['CacheSubnetGroupDescription'] == 'after' and len(cache_group['Subnets']) == 2, cache_group
                add_tag('owner', 'ui')
                assert caches.list_tags_for_resource(ResourceName=cache_group['ARN'])['TagList'] == [{'Key': 'owner', 'Value': 'ui'}]
                delete('console-cache')
                assert caches.describe_cache_subnet_groups()['CacheSubnetGroups'] == []
                # Redshift (Query): no ARN member and no list-tags operation; tags
                # come from the description and are written through the ARN.
                warehouse = team.client('redshift')
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile(r'^Amazon Redshift(?:$|\s+\d+\b)')).click()
                page.get_by_role('tab', name='Cluster subnet groups', exact=True).click()
                create({'ClusterSubnetGroupName': 'console-dw', 'Description': 'before', 'SubnetIds': 'subnet-0a1b2c3d', 'Tags': 'team=dw'})
                page.get_by_role('link', name='console-dw').click()
                expect(page.get_by_role('button', name='Remove tag team')).to_be_visible()
                expect(page.get_by_text('Request failed')).to_have_count(0)
                add_tag('owner', 'ui')
                remove_tag('team')
                assert warehouse.describe_cluster_subnet_groups(ClusterSubnetGroupName='console-dw')['ClusterSubnetGroups'][0]['Tags'] == [{'Key': 'owner', 'Value': 'ui'}]
                edit({'Description': 'after', 'SubnetIds': 'subnet-0a1b2c3d, subnet-4e5f6a7b'})
                save()
                dw = warehouse.describe_cluster_subnet_groups(ClusterSubnetGroupName='console-dw')['ClusterSubnetGroups'][0]
                assert dw['Description'] == 'after' and len(dw['Subnets']) == 2, dw
                delete('console-dw')
                page.get_by_role('tab', name='Cluster parameter groups', exact=True).click()
                create({'ParameterGroupName': 'console-params', 'ParameterGroupFamily': 'redshift-1.0', 'Description': 'dw', 'Tags': 'team=dw'})
                page.get_by_role('link', name='console-params').click()
                expect(page.get_by_text('redshift-1.0', exact=True).first).to_be_visible()
                remove_tag('team')
                assert warehouse.describe_cluster_parameter_groups()['ParameterGroups'][0]['Tags'] == []
                delete('console-params')
                assert warehouse.describe_cluster_parameter_groups()['ParameterGroups'] == []
                assert warehouse.describe_cluster_subnet_groups()['ClusterSubnetGroups'] == []
                # JSON 1.1 (ECR): a structure update and a tag through the UI.
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^Amazon Elastic Container Registry')).click()
                create({'repositoryName': 'console/edit', 'tags': 'team=ecr'})
                page.get_by_role('link', name='console/edit').click()
                edit({'imageScanningConfiguration': '{"scanOnPush": true}'})
                save()
                repository = registry.describe_repositories(repositoryNames=['console/edit'])['repositories'][0]
                assert repository['imageScanningConfiguration'] == {'scanOnPush': True}, repository
                add_tag('owner', 'ui')
                assert sorted(t['Key'] for t in registry.list_tags_for_resource(resourceArn=repository['repositoryArn'])['tags']) == ['owner', 'team']
                delete('console/edit')
                # REST-JSON (Amplify): an update and map tags through the UI.
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^AWS Amplify')).click()
                page.get_by_role('link', name='console-site').click()
                edit({'description': 'edited in the console'})
                save()
                assert hosting.get_app(appId=app['appId'])['app']['description'] == 'edited in the console'
                add_tag('owner', 'ui')
                assert hosting.list_tags_for_resource(resourceArn=app['appArn'])['tags'] == {'owner': 'ui'}
                remove_tag('owner')
                assert hosting.list_tags_for_resource(resourceArn=app['appArn'])['tags'] == {}
                back()
                # Sweep: every service and resource kind opens its list without an
                # error state, and its Create page (where bound) renders fields.
                # This guards the services no lifecycle above covers.
                descriptors = team.control('GET', team.control('GET', '/_simulator/v1/capabilities')['services']['catalog']['descriptors'])['services']
                assert {d['model'] for d in descriptors if not d['resources']} == OPERATION_ONLY
                swept, failures = 0, []
                for described in descriptors:
                    if described['model'] == 'service-quotas':
                        check_service_quotas_catalog_view(page, team, described, team.database)
                        swept += len(described['resources'])
                        continue
                    # A previous form can leave the selector outside the viewport.
                    # Let the trigger settle in view before opening the list.
                    selector = page.get_by_role('button', name=re.compile('^Catalog service'))
                    selector.scroll_into_view_if_needed()
                    expect(selector).to_be_enabled()
                    selector.press('ArrowDown')
                    expect(selector).to_have_attribute('aria-expanded', 'true')
                    label = f"{described['title']} {len(described['operations'])} / {described['officialOperations']} official operations"
                    option = page.get_by_role('option', name=label, exact=True)
                    if described['model'] in DEDICATED:
                        check_dedicated_panel(page, team, described, option)
                        expect(selector).to_have_text(described['title'])
                        swept += len(described['resources'])
                        continue
                    if described['model'] in RECORDS:
                        # A native panel or the generic table shows the record.
                        with RECORDS[described['model']](team) as cells:
                            option.click()
                            expect_record(page, cells)
                    else:
                        option.click()
                    expect(selector).to_have_text(described['title'])
                    if described['model'] == 'account':
                        check_account_view(page, team, described)
                        swept += len(described['resources'])
                        continue
                    if described['model'] in OPERATION_ONLY:
                        check_operation_view(page, team, described)
                        continue
                    # Find the resource tabs independently of an adjacent service panel.
                    tabs = page.get_by_role('tablist').last.get_by_role('tab')
                    expect(tabs).to_have_count(len(described['resources']))
                    for index, kind in enumerate(described['resources']):
                        tab = tabs.nth(index)
                        if (described['model'], kind['kind']) == ('wellarchitected', 'customLens'):
                            with page.expect_response(lambda r: urlsplit(r.url).path == '/lenses' and r.request.method == 'GET') as lenses:
                                tab.click()
                            assert lenses.value.status == 200
                            expect(tab).to_have_attribute('aria-selected', 'true')
                            expect(page.get_by_role('heading', name='Custom lens library', exact=True)).to_be_visible()
                            expect(page.get_by_role('textbox', name='Custom lens JSON')).to_be_editable()
                            expect(page.get_by_role('button', name='Import custom lens', exact=True)).to_be_disabled()
                            swept += 1
                            continue
                        if (described['model'], kind['kind']) == ('fms', 'policy'):
                            select_fms_policy_tab(page, team, tab, described)
                        else:
                            tab.click()
                        expect(tab).to_have_attribute('aria-selected', 'true')
                        heading = page.get_by_role('heading', level=2).filter(has_text=re.compile(
                            '^' + re.escape(tab.inner_text().strip()) + r'\s*\(\d+\+?\)$'))
                        # A dedicated panel can expose a second list with the same name above the tabs.
                        heading = heading.last
                        expect(heading).to_be_visible()
                        expect(page.get_by_text(re.compile('^Loading '))).to_have_count(0, timeout=10000)
                        if page.get_by_role('button', name='Retry', exact=True).count():
                            failures.append((described['model'], kind['kind'], page.get_by_role('button', name='Retry', exact=True).locator('xpath=..').inner_text()[:300]))
                            continue
                        assert page.get_by_text('Request failed', exact=True).count() == 0, (described['model'], kind['kind'])
                        if kind['operations'].get('create'):
                            header = heading.locator('xpath=ancestor::*[.//button[starts-with(normalize-space(.),"Create ")]][1]')
                            create_action = header.get_by_role('button', name=re.compile('^Create '))
                            expect(create_action).to_be_visible()
                            if not create_action.is_enabled():
                                swept += 1
                                continue
                            if described['model'] == 'appstream' and kind['kind'] == 'appBlock':
                                check_appstream_app_block_create(page, team, create_action)
                            else:
                                create_action.click()
                                expect(page.get_by_role('button', name='Create', exact=True)).to_be_visible()
                                assert page.locator('[id^="catalog-field-"]').count() > 0 or page.get_by_text('This operation takes no editable members.').count() == 1, (described['model'], kind['kind'])
                                page.get_by_role('button', name='Cancel', exact=True).click()
                        swept += 1
                assert not failures, failures
                assert swept == sum(len(d['resources'] or []) for d in descriptors), swept
                print('Swept', len(descriptors), 'catalog services and', swept, 'resource kinds', flush=True)
                # Japanese presentation keeps identifiers and native state.
                page.get_by_role('combobox', name='Language', exact=True).select_option('ja')
                expect(page.get_by_role('heading', level=1, name='AWS サービスカタログ')).to_be_visible()
                page.get_by_role('combobox', name='言語', exact=True).select_option('en')
                # The served reference lists every catalog service document.
                docs = context.new_page()
                docs.goto(team.endpoint + '/_simulator/docs/catalog.html')
                index = docs.evaluate("fetch('/_simulator/docs/catalog/index.json').then(r=>r.json())")
                # The first indexed service is the default source of the multi-source page.
                expect(docs.get_by_text(index[0]['title'] + ' (simulator catalog)').first).to_be_visible(timeout=20000)
                assert {'amplify', 'codeconnections', 'ecr', 'stepfunctions'} <= {s['model'] for s in index}
                document = docs.evaluate("fetch('/_simulator/docs/catalog/ecr.json').then(r=>r.json())")
                targets = document['paths']['/']['post']['parameters'][0]['schema']['enum']
                assert 'AmazonEC2ContainerRegistry_V20150921.CreateRepository' in targets
                # The RDS reference: each Action is runnable, and Send performs
                # the real form POST that SDK clients see the result of.
                rds_doc = docs.evaluate("fetch('/_simulator/docs/catalog/rds.json').then(r=>r.json())")
                assert '/#Action=DescribeDBSubnetGroups' in rds_doc['paths'], sorted(rds_doc['paths'])
                docs.goto(team.endpoint + '/_simulator/docs/catalog.html?api=rds')
                expect(docs.get_by_text('Amazon Relational Database Service (simulator catalog)').first).to_be_visible(timeout=20000)

                def send(action):
                    docs.get_by_text(action, exact=True).first.click()
                    docs.get_by_role('button', name=f'Test Request (post /#Action={action})', exact=True).click()
                    with docs.expect_response(lambda r: r.request.method == 'POST' and urlsplit(r.url).path == '/') as received:
                        docs.get_by_role('button', name=re.compile('^Send post request to ')).click()
                    response = received.value
                    form = parse_qs(response.request.post_data)
                    assert form['Action'] == [action] and form['Version'] == ['2014-10-31'], form
                    assert response.request.headers.get('x-simulator-service') == 'rds'
                    assert response.status == 200 and response.headers['content-type'] == 'text/xml', (response.status, response.text())
                    assert f'<{action}Response xmlns="http://rds.amazonaws.com/doc/2014-10-31/">' in response.text()
                    return response

                send('CreateDBParameterGroup')
                created = databases.describe_db_parameter_groups()['DBParameterGroups']
                assert [g['DBParameterGroupName'] for g in created] == ['example'], created
                expect(docs.get_by_text('CreateDBParameterGroupResponse', exact=False).first).to_be_visible()
                if SHOTS:
                    docs.screenshot(path=str(Path(SHOTS) / 'reference-rds-send.png'), animations='disabled')
                docs.get_by_role('button', name='Close Client', exact=True).click()
                assert '<DBParameterGroupName>example</DBParameterGroupName>' in send('DescribeDBParameterGroups').text()
                docs.get_by_role('button', name='Close Client', exact=True).click()
                databases.delete_db_parameter_group(DBParameterGroupName='example')
                check_cloud9_memberships(browser, team)
                check_msk_reference(browser)
                browser.close()
            refused('BadRequestException', lambda: hosting.delete_app(appId=app['appId']))
            hosting.delete_branch(appId=app['appId'], branchName='main')
            hosting.delete_app(appId=app['appId'])
            registry.delete_repository(repositoryName='sdk/made')
        finally:
            team.stop()
    assert not outside and not errors, (outside, errors)
    assert {'CreateRepository', 'DescribeRepositories', 'DeleteRepository'} <= operations, operations
    assert {'ModifyDBSubnetGroup', 'AddTagsToResource', 'RemoveTagsFromResource', 'CreateUser', 'ModifyUser', 'ModifyCacheSubnetGroup',
            'ModifyClusterSubnetGroup', 'CreateTags', 'DeleteTags', 'PutImageScanningConfiguration', 'TagResource'} <= operations, operations
    assert {'CreateDBSubnetGroup', 'DescribeDBSubnetGroups', 'DeleteDBSubnetGroup', 'ListTagsForResource', 'CreateDBParameterGroup', 'DeleteDBParameterGroup',
            'CreateDBClusterParameterGroup', 'DescribeDBClusterParameterGroups', 'DeleteDBClusterParameterGroup', 'CreateOptionGroup', 'DescribeOptionGroups', 'DeleteOptionGroup'} <= operations, operations
    print(json.dumps({'catalogConsole': True, 'operations': sorted(operations), 'externalRequests': 0, 'axeWidths': [1440, 390]}))


if __name__ == '__main__':
    from catalog_panel_transitions import run as check_panel_transitions
    check_panel_transitions()
    run()
