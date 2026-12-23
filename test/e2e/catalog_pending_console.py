"""What the service catalog page allows while a request of a service panel is held.

A resource tab can be chosen while the panel of App Runner reads, and the late
answers do not reach the new tab. A write of the list holds the tabs. While a
panel writes, the service picker is off, and it is back after both outcomes.
A held request waits in the browser. A refused one stops there, and every other
one reaches the simulator on release.

The service-scripts job of a manual CI run starts it.
"""
from contextlib import contextmanager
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


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(Path(directory))
        team.start()
        try:
            with Reference(team) as reference:
                tabs(team, reference)
                panels(team, reference)
        finally:
            team.stop()
    print('Tabs moved during a held read; six panels held the service picker during refused and accepted writes.')


if __name__ == '__main__':
    main()
