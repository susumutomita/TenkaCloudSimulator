"""Exercise local blueprint reviews with Google GAPIC, the Material console and Scalar.

Requires google-cloud-telcoautomation 0.5.2 and the browser testing tools.
No Google account, cluster or deployment is involved.
"""
from contextlib import contextmanager
import hashlib
import importlib.metadata
import json
import os
from pathlib import Path
import re
import tempfile

from google.api_core import exceptions
from google.auth.credentials import AnonymousCredentials
from google.cloud import telcoautomation_v1 as telco
from google.cloud.telcoautomation_v1.services.telco_automation.transports.rest import TelcoAutomationRestTransport
from google.protobuf.field_mask_pb2 import FieldMask
from playwright.sync_api import expect

from gcp_dns_sdk import LocalTeam, started
from reflow import assert_reflow
from scalar_reference import Reference

PREFIX = '/_simulator/providers/gcp/telcoautomation'
PRODUCT = 'Telecom Network Automation'
LOCATION = 'projects/tenkacloud-local/locations/us-central1'
PARENT = LOCATION + '/orchestrationClusters/lab'
NAME = PARENT + '/blueprints/training'
STATE = telco.Blueprint.ApprovalState
FILE = 'apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: training\ndata:\n  zone: north\n'


def client(team, token=None):
    class Local(AnonymousCredentials):
        def before_request(self, session, method, url, headers):
            assert url.startswith(f'http://127.0.0.1:{team.port}{PREFIX}/v1/')
            headers['X-Simulator-Token'] = token or team.token

    transport = TelcoAutomationRestTransport(host=team.endpoint + PREFIX, credentials=Local())
    transport._session.trust_env = False
    transport._session.max_redirects = 0
    # Team tokens have no refresh flow. Surface a refused token as HTTP 401.
    transport._session._max_refresh_attempts = 0
    return telco.TelcoAutomationClient(transport=transport)


@contextmanager
def refused(kind):
    try:
        yield
    except kind:
        return
    raise AssertionError(f'expected {kind.__name__}')


def create(sdk, parent=PARENT, key='training'):
    item = sdk.create_blueprint(parent=parent, blueprint_id=key, blueprint={'source_blueprint': 'local-example'}, retry=None)
    assert item.name == parent + '/blueprints/' + key and item.approval_state == STATE.DRAFT
    return item.name


def content(sdk, name):
    item = sdk.get_blueprint(request={'name': name, 'view': telco.BlueprintView.BLUEPRINT_VIEW_FULL}, retry=None)
    config, = item.files
    assert config.path == 'config.yaml' and item.name == name
    return config.content


def from_reference(context, team):
    page = context.new_page()
    page.goto(team.endpoint + '/_simulator/docs/gcp-telco-automation.html')
    page.get_by_role('complementary').get_by_text('Get blueprint', exact=True).click()
    path = '/v1/projects/{project}/locations/{location}/orchestrationClusters/{cluster}/blueprints/{blueprint}'
    page.get_by_role('button', name=f'Test Request (get {path})', exact=True).click()
    target = team.endpoint + PREFIX + '/v1/' + NAME
    with page.expect_response(lambda r: r.request.method == 'GET' and r.url.split('?')[0] == target) as sent:
        page.get_by_role('button', name=re.compile('^Send get request to ')).click()
    response = sent.value
    assert response.status == 200 and response.request.header_value('cookie')
    assert not response.request.header_value('x-simulator-token')
    body = response.json()
    assert (body['name'], body['approvalState'], body['revisionId']) == (NAME, 'APPROVED', '1')
    page.close()


def review(team, sdk):
    axe = Path(os.environ['AXE_SCRIPT'])
    assert hashlib.sha256(axe.read_bytes()).hexdigest() == json.loads((axe.parent / 'provenance.json').read_text())['bundleSha256']
    errors = []
    with Reference(team) as ref:
        def local(route):
            if route.request.url.startswith(team.endpoint + '/'):
                route.continue_()
            else:
                errors.append('request outside team origin')
                route.abort()

        ref.context.route('**/*', local)
        ref.context.on('page', lambda p: p.on('pageerror', lambda error: errors.append(str(error))))
        page = ref.context.new_page()
        page.goto(team.endpoint + '/_simulator/console/')
        page.get_by_role('button', name='Google Cloud', exact=True).click()
        page.get_by_role('button', name='Services', exact=True).click()
        page.get_by_role('menuitem', name=PRODUCT, exact=True).click()
        area = page.get_by_role('region', name=PRODUCT, exact=True)

        def button(label):
            return area.get_by_role('button', name=label, exact=True)

        expect(button('training')).to_be_visible()
        button('Import from library').click()
        key = area.get_by_role('textbox', name='Blueprint ID', exact=True)
        key.fill('training')
        with page.expect_response(lambda r: r.request.method == 'POST' and '/blueprints?' in r.url) as duplicate:
            button('Create').click()
        assert duplicate.value.status == 409
        expect(area.get_by_role('alert')).to_be_visible()
        key.fill('imported')
        button('Create').click()
        expect(button('Delete blueprint')).to_be_enabled()
        imported = PARENT + '/blueprints/imported'
        assert content(sdk, imported) == content(sdk, NAME)
        button('Delete blueprint').click()
        button('Confirm deletion').press('Enter')
        expect(button('training')).to_be_enabled()
        with refused(exceptions.NotFound):
            content(sdk, imported)
        # Reach the draft through the tab order, without forcing focus.
        for _ in range(80):
            page.keyboard.press('Tab')
            if button('training').evaluate('b => document.activeElement === b'):
                break
        expect(button('training')).to_be_focused()
        page.keyboard.press('Enter')
        editor = area.get_by_role('textbox', name='config.yaml', exact=True)
        expect(editor).to_have_value(content(sdk, NAME))
        editor.fill(FILE)
        button('Save file').press('Enter')
        expect(area.get_by_role('status')).to_contain_text('File saved.')
        assert content(sdk, NAME) == FILE
        page.evaluate(axe.read_text())
        for width in (1440, 390):
            page.set_viewport_size({'width': width, 'height': 900})
            assert_reflow(page)
            violations = page.evaluate("""async () => (await axe.run(document,
                {runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21aa']}})).violations.map(v => v.id)""")
            assert not violations, (width, violations)
            if os.environ.get('SIMULATOR_REPORTS'):
                page.screenshot(path=Path(os.environ['SIMULATOR_REPORTS']) / f'telco-{width}.png')
        for action, state in [('Propose', 'PROPOSED'), ('Reject', 'DRAFT'), ('Propose', 'PROPOSED'), ('Approve', 'APPROVED')]:
            button(action).press('Enter')
            expect(area.get_by_text(state, exact=True)).to_be_visible()
            assert sdk.get_blueprint(name=NAME, retry=None).approval_state == STATE[state]
        button('Revision 1').click()
        expect(button('Back to blueprint')).to_be_visible()
        expect(editor).to_have_value(FILE)
        assert editor.evaluate('e => e.readOnly')
        assert_reflow(page)
        from_reference(ref.context, team)
        assert not errors, errors


def run(team, peer):
    with started(team), started(peer), client(team) as sdk, client(peer) as other:
        source, = sdk.list_public_blueprints(parent=LOCATION, retry=None)
        assert source.name == LOCATION + '/publicBlueprints/local-example'
        assert sdk.get_public_blueprint(name=source.name, retry=None) == source
        create(sdk)
        spare = create(sdk, key='spare')
        pages = list(sdk.list_blueprints(request={'parent': PARENT, 'page_size': 1}, retry=None).pages)
        assert len(pages) == 2 and {page.blueprints[0].name for page in pages} == {NAME, spare}
        sdk.delete_blueprint(name=spare, retry=None)
        regional = create(sdk, PARENT.replace('us-central1', 'europe-west1'))
        foreign = create(other, PARENT.replace('tenkacloud-local', 'telco-peer'))
        with refused(exceptions.Forbidden):
            sdk.get_blueprint(name=foreign, retry=None)
        with client(team, peer.token) as wrong_team, refused(exceptions.Unauthorized):
            wrong_team.get_blueprint(name=NAME, retry=None)
        team.control('PUT', '/_simulator/v1/iam/principals/dns-sdk-outsider/policy',
                     {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
        token = team.control('POST', '/_simulator/v1/access', {'Principal': 'dns-sdk-outsider'})['AccessToken']
        before = content(sdk, NAME)
        with client(team, token) as outsider, refused(exceptions.Forbidden):
            outsider.delete_blueprint(name=NAME, retry=None)
        assert content(sdk, NAME) == before
        review(team, sdk)
        assert content(sdk, regional) == content(other, foreign) == before != FILE
        for service, item in [(sdk, regional), (other, foreign)]:
            service.delete_blueprint(name=item, retry=None)
            with refused(exceptions.NotFound):
                content(service, item)
    with started(team), client(team) as sdk:
        revision, = sdk.list_blueprint_revisions(name=NAME, retry=None)
        assert revision.revision_id == '1' and content(sdk, NAME) == FILE
        changed = FILE.replace('north', 'south')
        draft = sdk.update_blueprint(blueprint={'name': NAME, 'files': [{'path': 'config.yaml', 'content': changed}]},
                                     update_mask=FieldMask(paths=['files']), retry=None)
        assert draft.approval_state == STATE.DRAFT and content(sdk, NAME) == changed
        assert content(sdk, NAME + '@1') == FILE
        assert sdk.propose_blueprint(name=NAME, retry=None).approval_state == STATE.PROPOSED
        assert sdk.reject_blueprint(name=NAME, retry=None).approval_state == STATE.DRAFT
        sdk.propose_blueprint(name=NAME, retry=None)
        assert sdk.approve_blueprint(name=NAME, retry=None).revision_id == '2'
        history = sdk.list_blueprint_revisions(request={'name': NAME, 'page_size': 1}, retry=None)
        assert [v.revision_id for v in history] == ['1', '2']
        assert content(sdk, NAME + '@1') == FILE and content(sdk, NAME + '@2') == changed
        sdk.delete_blueprint(name=NAME, retry=None)
        assert not list(sdk.list_blueprints(parent=PARENT, retry=None))
        with refused(exceptions.NotFound):
            content(sdk, NAME + '@1')


if __name__ == '__main__':
    assert importlib.metadata.version('google-cloud-telcoautomation') == '0.5.2'
    binary = Path(os.environ['SIMULATOR_BINARY']).resolve(strict=True)
    flags = ['--enable-telco-automation']
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        run(LocalTeam(first, binary, extra_args=flags),
            LocalTeam(second, binary, extra_args=flags + ['--gcp-project', 'telco-peer', '--gcp-project-number', '100000000002']))
    print('Telecom Network Automation passed across GAPIC, console and Scalar, including isolation, revision history and cleanup.')
