"""What the service catalog page allows while a request of a service panel is held.

A resource tab can be chosen while the panel of App Runner reads, and the late
answers do not reach the new tab. A write of the list holds the tabs. While a
panel writes, the service picker is off, and it is back after both outcomes,
whether or not the panel reports its writes and whatever else the page reads.
After an edit, a kind that no operation reads alone shows its new values. A
panel that reads by POST reads once.
A held request waits in the browser. A refused one stops there, and every other
one reaches the simulator on release.

The service-scripts job of a manual CI run starts it.
"""
from contextlib import contextmanager
import hashlib
import json
from pathlib import Path
import re
import tempfile

from playwright.sync_api import expect
from aws_catalog import Team
from codebuild_builds import ENVIRONMENT, LOGS, ROLE, buildspec
from scalar_reference import Reference


def operation(request):
    return request.headers.get('x-amz-target', '').split('.')[-1]


@contextmanager
def held(page, matches):
    """Keep the answers of the matching requests until the block calls release()."""
    waiting, released = [], []

    def handler(route):
        if released or not matches(route.request):
            route.fallback()
        else:
            waiting.append(route)

    def release(refuse=False):
        released.append(True)
        for route in waiting:
            if refuse:
                route.fulfill(status=400, content_type='application/x-amz-json-1.1',
                              body=json.dumps({'__type': 'ValidationException', 'message': 'refused by the test'}))
            else:
                route.continue_()

    page.route('**/*', handler)
    yield waiting, release
    assert waiting and released, 'nothing was held'
    page.unroute('**/*', handler)


def until(page, condition, what):
    for _ in range(100):
        if condition():
            return
        page.wait_for_timeout(100)
    raise AssertionError(what)


def tabs(team, reference):
    sdk = team.client('apprunner')
    sdk.create_connection(ConnectionName='e2e-link', ProviderType='GITHUB')
    with reference.console('AWS App Runner') as page:
        first, link = (page.get_by_role('tab', name=name, exact=True) for name in ('Auto scaling configurations', 'Connections'))
        expect(page.get_by_role('button', name='Refresh', exact=True).first).to_be_enabled()
        # The panel reads the services, and the first tab reads its own list.
        with held(page, lambda request: operation(request) in ('ListServices', 'ListAutoScalingConfigurations')) as (waiting, release):
            page.reload()
            page.get_by_role('button', name=re.compile('^Catalog service')).click()
            page.get_by_role('option', name=re.compile('^AWS App Runner [0-9]')).click()
            until(page, lambda: len(waiting) == 2, 'the panel and the list did not both read')
            expect(page.get_by_role('button', name=re.compile('^Catalog service'))).to_be_disabled()
            expect(link).to_be_enabled()
            link.click()
            expect(link).to_have_attribute('aria-selected', 'true')
            row = page.get_by_role('row').filter(has_text='e2e-link')
            expect(row).to_be_visible()
            with page.expect_response(lambda response: operation(response.request) == 'ListAutoScalingConfigurations'):
                release()
            expect(page.get_by_role('button', name=re.compile('^Catalog service'))).to_be_enabled()
        expect(link).to_have_attribute('aria-selected', 'true')
        expect(row).to_be_visible()

        # The list's own write holds the tabs, and says so.
        row.get_by_role('radio').check()
        page.get_by_role('button', name='Delete', exact=True).last.click()
        with held(page, lambda request: operation(request) == 'DeleteConnection') as (waiting, release):
            page.get_by_role('dialog').get_by_role('button', name='Delete', exact=True).click()
            until(page, lambda: waiting, 'the connection was not deleted')
            expect(first).to_be_disabled()
            expect(link).to_have_attribute('aria-selected', 'true')
            release()
            expect(first).to_be_enabled()
        first.click()
        expect(first).to_have_attribute('aria-selected', 'true')
    assert not sdk.list_connections()['ConnectionSummaryList']


def panel(reference, title, matches, prepare, act):
    """Hold one write of the panel twice: refused, then accepted."""
    with reference.console(title) as page:
        picker = page.get_by_role('button', name=re.compile('^Catalog service'))
        prepare(page)
        for refuse in (True, False):
            with held(page, matches) as (waiting, release):
                act(page)
                until(page, lambda: waiting, title + ' did not write')
                expect(picker).to_be_disabled()
                with page.expect_response(lambda response: matches(response.request)) as answer:
                    release(refuse)
                assert answer.value.status == (400 if refuse else 200), (title, answer.value.status, answer.value.text())
                expect(picker).to_be_enabled()
            expect(page.get_by_text('refused by the test')).to_have_count(1 if refuse else 0)


def choose(page, field, option):
    page.get_by_role('button', name=re.compile('^' + field)).click()
    page.get_by_role('option', name=option).click()


def press(name):
    return lambda page: page.get_by_role('button', name=name, exact=True).click()


def panels(team, reference):
    build, fis = team.client('codebuild'), team.client('fis')
    build.create_project(name='e2e-held', source={'type': 'NO_SOURCE', 'buildspec': buildspec(build=['true'])}, artifacts={'type': 'NO_ARTIFACTS'},
                         environment=ENVIRONMENT, serviceRole=ROLE, logsConfig=LOGS)
    template = fis.create_experiment_template(description='Wait', roleArn='arn:aws:iam::000000000000:role/fis', stopConditions=[{'source': 'none'}],
                                              actions={'wait': {'actionId': 'aws:fis:wait', 'parameters': {'duration': 'PT1M'}}})['experimentTemplate']['id']
    team.client('route53').create_hosted_zone(Name='held.test', CallerReference='held')

    panel(reference, 'AWS Organizations', lambda r: operation(r) == 'CreateOrganization', lambda page: None, press('Create organization'))
    team.client('organizations').describe_organization()

    def domain(page):
        page.get_by_role('button', name='Local email', exact=True).click()
        page.get_by_role('textbox', name='Local .test domain').fill('held.test')
    panel(reference, 'Amazon Simple Email Service', lambda r: r.method == 'POST' and r.url.endswith('/v2/email/identities'), domain, press('Create domain identity'))
    assert team.client('sesv2').get_email_identity(EmailIdentity='held.test')['IdentityType'] == 'DOMAIN'

    panel(reference, 'AWS Firewall Manager', lambda r: operation(r) == 'AssociateAdminAccount', lambda page: None,
          press('Set this account as default administrator'))
    assert team.client('fms').get_admin_account()['AdminAccount'] == '000000000000'

    def quota(page):
        expect(page.get_by_role('button', name='Submit increase request', exact=True)).to_be_enabled()
    panel(reference, 'Service Quotas', lambda r: operation(r) == 'RequestServiceQuotaIncrease', quota, press('Submit increase request'))
    assert len(team.client('service-quotas').list_requested_service_quota_change_history()['RequestedQuotas']) == 1

    panel(reference, 'AWS CodeBuild', lambda r: operation(r) == 'StartBuild', lambda page: choose(page, 'Build project', 'e2e-held'), press('Start build'))
    assert len(build.list_builds_for_project(projectName='e2e-held')['ids']) == 1

    panel(reference, 'AWS Fault Injection Service', lambda r: r.method == 'POST' and r.url.endswith('/experiments'),
          lambda page: choose(page, 'Experiment template', template), press('Start experiment'))
    assert len(fis.list_experiments()['experiments']) == 1


def silent(team, reference):
    """Panels that report nothing: the page itself sees their writes."""
    panel(reference, 'AWS Shield', lambda r: operation(r) == 'CreateSubscription', lambda page: None, press('Create subscription'))
    assert team.client('shield').get_subscription_state()['SubscriptionState'] == 'ACTIVE'
    panel(reference, 'AWS Compute Optimizer', lambda r: operation(r) == 'UpdateEnrollmentStatus',
          lambda page: expect(page.get_by_role('button', name='Opt in', exact=True)).to_be_enabled(), press('Opt in'))
    assert team.client('compute-optimizer').get_enrollment_status()['status'] == 'Active'
    # A REST write names no operation.
    panel(reference, 'AWS IoT', lambda r: r.method == 'POST' and '/keys-and-certificate' in r.url, lambda page: None, press('Create certificate'))
    iot = team.client('iot')
    certificate, = iot.list_certificates()['certificates']
    # The name of a policy ends the path of its write, and may begin like a read.
    iot.create_policy(policyName='GetShadowPolicy', policyDocument=json.dumps(
        {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'iot:GetThingShadow', 'Resource': '*'}]}))
    iot.attach_policy(policyName='GetShadowPolicy', target=certificate['certificateArn'])
    panel(reference, 'AWS IoT', lambda r: r.method == 'POST' and r.url.endswith('/target-policies/GetShadowPolicy'),
          lambda page: page.get_by_role('radio', name=certificate['certificateId']).check(), press('Detach'))
    assert not iot.list_attached_policies(target=certificate['certificateArn'])['policies']
    panel(reference, 'AWS Security Hub', lambda r: r.method == 'POST' and r.url.endswith('/accounts'), lambda page: None,
          press('Enable Security Hub with the default standards'))
    assert team.client('securityhub').describe_hub()['HubArn']


def quiet(team, reference):
    """A page of a resource reads its packages once and then leaves the menu alone."""
    packages = team.client('codeartifact')
    packages.create_domain(domain='held')
    packages.create_repository(domain='held', repository='held-repo')
    packages.publish_package_version(domain='held', repository='held-repo', format='generic', namespace='held', package='held-tool', packageVersion='1.0.0',
                                     assetName='tool', assetContent=b'tool', assetSHA256=hashlib.sha256(b'tool').hexdigest())
    with reference.console('AWS CodeArtifact') as page:
        reads = []
        page.on('request', lambda request: reads.append(request.url) if '/v1/packages?' in request.url else None)
        page.get_by_role('tab', name='Repositories', exact=True).click()
        page.get_by_role('link', name='held-repo', exact=True).click()
        expect(page.get_by_role('rowheader', name='held-tool', exact=True)).to_be_visible()
        # A read that starts again on each change of the page repeats many times a second.
        page.wait_for_timeout(1000)
        assert len(reads) == 1, len(reads)
        for name in ('Services', 'Edit'):
            expect(page.get_by_role('button', name=name, exact=True)).to_be_enabled()
        page.get_by_role('button', name='Show versions of held-tool', exact=True).click()
        expect(page.get_by_role('rowheader', name='1.0.0', exact=True)).to_be_visible()


ADDRESS = {'ContactName': 'Local Team', 'ContactPhoneNumber': '+81355551234', 'AddressLine1': '1-1 Example', 'City': 'Tokyo',
           'StateOrRegion': 'Tokyo', 'PostalCode': '100-0001', 'CountryCode': 'JP'}


def overlaps(team, reference):
    """A write stays held while another part of the page works, and its answer is shown."""
    outposts = team.client('outposts')
    site = outposts.create_site(Name='held', OperatingAddress=ADDRESS, ShippingAddress=ADDRESS)['Site']['SiteId']
    with reference.console('AWS Outposts') as page:
        picker = page.get_by_role('button', name=re.compile('^Catalog service'))
        page.get_by_role('textbox', name='Site ID or ARN', exact=True).fill(site)
        press('Load saved address')(page)
        expect(page.get_by_text('Loaded', exact=True)).to_be_visible()
        page.get_by_role('textbox', name='City', exact=True).fill('Osaka')
        with held(page, lambda r: r.method == 'PUT' and '/address' in r.url) as (waiting, release):
            press('Replace address')(page)
            until(page, lambda: waiting, 'the address was not replaced')
            page.get_by_label('Outpost ID or ARN', exact=True).fill('op-00000000000000000')
            press('List assets and asset instances')(page)
            expect(page.get_by_text('404: The outpost op-00000000000000000 does not exist.', exact=True)).to_have_count(2)
            expect(picker).to_be_disabled()
            release()
            expect(picker).to_be_enabled()
    assert outposts.get_site_address(SiteId=site, AddressType='OPERATING_ADDRESS')['Address']['City'] == 'Osaka'

    # The name of a listed resource opens its page only when no write is open.
    with reference.console('AWS CodeBuild') as page:
        choose(page, 'Build project', 'e2e-held')
        name = page.get_by_role('link', name='e2e-held', exact=True)
        expect(name).to_be_visible()
        with held(page, lambda r: operation(r) == 'StartBuild') as (waiting, release):
            press('Start build')(page)
            until(page, lambda: waiting, 'the build was not started')
            expect(name).to_have_count(0)
            expect(page.get_by_role('cell', name='e2e-held', exact=True).or_(page.get_by_role('rowheader', name='e2e-held', exact=True)).first).to_be_visible()
            release(True)
            expect(page.get_by_text('refused by the test')).to_be_visible()
        expect(name).to_be_visible()

    # A read of the panel ends while the list still deletes.
    team.client('apprunner').create_connection(ConnectionName='e2e-late', ProviderType='GITHUB')
    with reference.console('AWS App Runner') as page:
        services = page.get_by_role('button', name='Services', exact=True)
        page.get_by_role('tab', name='Connections', exact=True).click()
        page.get_by_role('row').filter(has_text='e2e-late').get_by_role('radio').check()
        page.get_by_role('button', name='Delete', exact=True).last.click()
        with held(page, lambda r: operation(r) == 'DeleteConnection') as (waiting, release):
            page.get_by_role('dialog').get_by_role('button', name='Delete', exact=True).click()
            until(page, lambda: waiting, 'the connection was not deleted')
            expect(services).to_be_disabled()
            with page.expect_response(lambda response: operation(response.request) == 'ListServices'):
                page.get_by_role('button', name='Refresh', exact=True).first.click()
            expect(page.get_by_role('button', name='Refresh', exact=True).first).to_be_enabled()
            expect(services).to_be_disabled()
            release()
            expect(services).to_be_enabled()

    # A panel that reads for one row does not take, and then drop, the choice of another.
    flink = team.client('kinesisanalyticsv2')
    for name in ('e2e-first', 'e2e-second'):
        flink.create_application(ApplicationName=name, RuntimeEnvironment='FLINK-1_20', ServiceExecutionRole=ROLE)
    with reference.console('Amazon Managed Service for Apache Flink') as page:
        first, second = (page.get_by_role('row').filter(has_text=name).get_by_role('radio') for name in ('e2e-first', 'e2e-second'))
        with held(page, lambda r: operation(r) == 'ListApplicationVersions') as (waiting, release):
            first.check()
            until(page, lambda: waiting, 'the versions were not read')
            expect(second).to_be_disabled()
            # The keyboard stays on the chosen row.
            expect(first).to_be_focused()
            release()
            second.check()
        expect(page.get_by_text('Versions of e2e-second: 1')).to_be_visible()


def edits(team, reference):
    """A kind that no operation reads alone shows its new values after an edit."""
    ram = team.client('ram')
    for number in range(103):
        ram.create_resource_share(name='held-%03d' % number, allowExternalPrincipals=False)
    listed = ram.get_resource_shares(resourceOwner='SELF')
    late = ram.get_resource_shares(resourceOwner='SELF', nextToken=listed['nextToken'])['resourceShares'][-1]
    with reference.console('AWS Resource Access Manager') as page:
        def opened(name):
            page.get_by_role('button', name='Next page', exact=True).click()
            page.get_by_role('link', name=name, exact=True).click()

        opened(late['name'])
        error, arn = page.get_by_text('refused by the test'), page.get_by_text(late['resourceShareArn'], exact=True)
        for name, refuse in (('renamed', False), ('unread', True), ('renamed again', False)):
            page.get_by_role('button', name='Edit', exact=True).click()
            page.get_by_role('textbox', name='Name - optional', exact=True).fill(name)
            with held(page, lambda r: r.url.endswith('/getresourceshares')) as (waiting, release):
                page.get_by_role('button', name='Save changes', exact=True).click()
                until(page, lambda: waiting, 'the share was not read again')
                release(refuse)
                expect(error).to_have_count(1 if refuse else 0)
            if refuse:
                # The stored values are not known here, so none is shown.
                expect(arn).to_have_count(0)
                expect(page.get_by_role('button', name='Edit', exact=True)).to_be_disabled()
                page.get_by_role('link', name='Resource shares', exact=True).click()
                opened(name)
            expect(page.get_by_role('heading', name=name, exact=True)).to_be_visible()
            expect(arn.first).to_be_visible()
            stored, = ram.get_resource_shares(resourceOwner='SELF', resourceShareArns=[late['resourceShareArn']])['resourceShares']
            assert stored['name'] == name, stored

    # This edit changes the name by which the update itself looks up.
    dms = team.client('dms')
    provider = dms.create_data_provider(DataProviderName='held-before', Engine='postgres', Settings={'PostgreSqlSettings': {
        'ServerName': 'db.held.test', 'Port': 5432, 'DatabaseName': 'held', 'SslMode': 'none'}})['DataProvider']['DataProviderArn']
    with reference.console('AWS Database Migration Service') as page:
        page.get_by_role('tab', name='Data providers', exact=True).click()
        page.get_by_role('link', name='held-before', exact=True).click()
        page.get_by_role('button', name='Edit', exact=True).click()
        page.get_by_role('textbox', name='Data provider name - optional', exact=True).fill('held-after')
        page.get_by_role('button', name='Save changes', exact=True).click()
        expect(page.get_by_role('heading', name='held-after', exact=True)).to_be_visible()
        expect(page.get_by_text(provider, exact=True).first).to_be_visible()
        # The next edit finds it by the new name.
        page.get_by_role('button', name='Edit', exact=True).click()
        page.get_by_role('textbox', name='Description - optional', exact=True).fill('found again')
        page.get_by_role('button', name='Save changes', exact=True).click()
        expect(page.get_by_text('found again', exact=True).first).to_be_visible()
        expect(page.get_by_role('button', name='Edit', exact=True)).to_be_enabled()
    stored, = dms.describe_data_providers()['DataProviders']
    assert (stored['DataProviderName'], stored['Description']) == ('held-after', 'found again'), stored


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(Path(directory))
        team.start()
        try:
            with Reference(team) as reference:
                tabs(team, reference)
                panels(team, reference)
                silent(team, reference)
                quiet(team, reference)
                overlaps(team, reference)
                edits(team, reference)
        finally:
            team.stop()
    print('Tabs moved during a held read; eleven panels held the service picker during refused and accepted writes, '
          'also while another part of the page worked; edited resources showed their new values.')


if __name__ == '__main__':
    main()
