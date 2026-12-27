"""Local CodeCatalyst metadata across boto3, Cloudscape and Scalar. No AWS account or PAT."""
from contextlib import closing, contextmanager
import json
import os
from pathlib import Path
import re
import tempfile

from botocore import UNSIGNED
from botocore.config import Config
from playwright.sync_api import expect

from aws_catalog import Team, refused
from reflow import assert_reflow
from scalar_reference import Reference

SAMPLE = {'spaceName': 'demo', 'projectName': 'sample'}
PROJECT = {'spaceName': 'demo', 'name': 'team-site'}
BUILD = {'id': 'ea19b496-a377-4501-9f34-946fe5eae154', 'name': 'Build',
         'sourceRepositoryName': 'repo', 'sourceBranchName': 'main',
         'definition': {'path': '.codecatalyst/workflows/build.yaml'}, 'status': 'ACTIVE', 'runMode': 'QUEUED'}
LINT = dict(BUILD, id='91112016-c2e9-4156-86ef-de5d9f0874e1', name='Lint', status='INVALID',
            definition={'path': '.codecatalyst/workflows/lint.yaml'})
SPACE = {'name': 'demo', 'regionName': 'us-west-2', 'displayName': 'Demo', 'description': 'Initial',
         'projects': [{'displayName': 'Sample', 'description': 'Sample', 'workflows': [BUILD, LINT]}]}


def client(team, token=None, principal=None):
    # Use the SDK's REST JSON wire format with simulator authentication only.
    sdk = team.client('codecatalyst', token, 'us-west-2', Config(signature_version=UNSIGNED, proxies={}))

    def local(request, **kwargs):
        assert request.url.startswith(team.endpoint + '/v1/spaces') and 'Authorization' not in request.headers
        request.headers['X-Simulator-Service'] = 'codecatalyst'
        if principal:
            request.headers['X-Simulator-Principal'] = principal

    sdk.meta.events.register('before-sign.codecatalyst', local)
    return closing(sdk)


@contextmanager
def started(team):
    fixture = team.directory / 'spaces.json'
    fixture.write_text(json.dumps({'spaces': [SPACE]}))
    try:
        team.start(['--codecatalyst-fixture', str(fixture)])
        with client(team) as sdk:
            yield sdk
    finally:
        if team.process:
            team.stop()


def surfaces(team, sdk):
    errors = []
    with Reference(team) as ref:
        def local(route):
            if route.request.url.startswith(team.endpoint + '/'):
                route.continue_()
            else:
                errors.append('request outside the team')
                route.abort()

        ref.context.route('**/*', local)
        page = ref.context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/codecatalyst')

        def button(name):
            return page.get_by_role('button', name=name, exact=True)

        button('Team Site').click()
        button('Edit').click()
        dialog = page.get_by_role('dialog', name='Edit project', exact=True)
        dialog.get_by_role('textbox', name='Description', exact=True).fill('Edited in console')
        target = team.endpoint + '/v1/spaces/demo/projects'
        with page.expect_response(lambda r: r.request.method == 'PATCH' and r.url == target + '/team-site') as edit:
            dialog.get_by_role('button', name='Save changes', exact=True).press('Enter')
        assert edit.value.status == 200
        expect(dialog).to_be_hidden()
        assert sdk.get_project(**PROJECT)['description'] == 'Edited in console'
        button('Create project').click()
        dialog = page.get_by_role('dialog', name='Create project', exact=True)
        dialog.get_by_role('textbox', name='Project name', exact=True).fill('Scratch')
        dialog.get_by_role('button', name='Create project', exact=True).click()
        expect(dialog).to_be_hidden()
        button('Scratch').click()
        assert sdk.get_project(spaceName='demo', name='scratch')['displayName'] == 'Scratch'
        button('Delete').click()
        dialog = page.get_by_role('dialog', name='Delete project', exact=True)
        dialog.get_by_role('button', name='Delete', exact=True).click()
        expect(dialog).to_be_hidden()
        refused('ResourceNotFoundException', lambda: sdk.get_project(spaceName='demo', name='scratch'), 404)

        button('Sample').click()
        button('Build').click()
        expect(page.get_by_role('heading', name='Workflow details', exact=True)).to_be_visible()
        expect(page.get_by_text(BUILD['definition']['path'], exact=True).first).to_be_visible()
        if os.environ.get('AXE_SCRIPT'):
            page.evaluate(Path(os.environ['AXE_SCRIPT']).read_text())
        for width in (1440, 390):
            page.set_viewport_size({'width': width, 'height': 900})
            assert_reflow(page)
            if os.environ.get('AXE_SCRIPT'):
                violations = page.evaluate("""async () => (await axe.run(document,
                    {runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>v.id)""")
                assert not violations, (width, violations)
            if os.environ.get('SIMULATOR_REPORTS'):
                page.screenshot(path=Path(os.environ['SIMULATOR_REPORTS']) / f'codecatalyst-{width}.png', full_page=True)

        page.set_viewport_size({'width': 1440, 'height': 900})
        page.get_by_role('link', name='CodeCatalyst API reference', exact=True).click()
        page.wait_for_url(team.endpoint + '/_simulator/docs/codecatalyst.html')
        page.get_by_text('ListProjects', exact=True).first.click()
        button('Test Request (post /v1/spaces/{spaceName}/projects)').click()
        with page.expect_response(lambda r: r.request.method == 'POST' and r.url == target) as sent:
            page.get_by_role('button', name=re.compile('^Send post request to ')).click()
        response = sent.value
        assert response.status == 200 and response.request.header_value('cookie')
        assert not response.request.header_value('x-simulator-token') and not response.request.header_value('authorization')
        assert response.json()['items'] == sdk.list_projects(spaceName='demo')['items']
        assert not errors, errors


def run(team, peer):
    with started(team) as sdk, started(peer) as other:
        space, = sdk.list_spaces()['items']
        assert space['name'] == 'demo' and space['regionName'] == 'us-west-2'
        assert sdk.update_space(name='demo', description='Changed')['description'] == 'Changed'
        refused('ConflictException', lambda: sdk.delete_space(name='demo'), 409)
        refused('ValidationException', lambda: sdk.create_project(spaceName='demo', displayName='bad!'), 400)
        created = sdk.create_project(spaceName='demo', displayName='Team Site')
        assert created['name'] == 'team-site' and created['ResponseMetadata']['HTTPStatusCode'] == 201
        refused('ConflictException', lambda: sdk.create_project(spaceName='demo', displayName='Team Site'), 409)
        assert sdk.update_project(**PROJECT, description='SDK')['description'] == 'SDK'
        pages = list(sdk.get_paginator('list_projects').paginate(spaceName='demo', PaginationConfig={'PageSize': 1}))
        assert len(pages) == 2 and {p['items'][0]['name'] for p in pages} == {'sample', 'team-site'}
        refused('ValidationException', lambda: other.list_projects(spaceName='demo', nextToken=pages[0]['nextToken']), 400)
        pages = list(sdk.get_paginator('list_workflows').paginate(**SAMPLE, PaginationConfig={'PageSize': 1}))
        assert len(pages) == 2 and {p['items'][0]['status'] for p in pages} == {'ACTIVE', 'INVALID'}
        flow = sdk.get_workflow(**SAMPLE, id=BUILD['id'])
        assert all(flow[k] == v for k, v in {**SAMPLE, **BUILD}.items())
        assert flow['createdTime'] <= flow['lastUpdatedTime']
        refused('UnsupportedOperationException', lambda: sdk.start_workflow_run(**SAMPLE, workflowId=BUILD['id']), 501)

        with client(team, peer.token) as foreign:
            refused('401', foreign.list_spaces, 401)
        team.control('PUT', '/_simulator/v1/iam/principals/reader/policy',
                     {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': '*', 'Resource': '*'}]})
        token = team.control('POST', '/_simulator/v1/access', {'Principal': 'reader'})['AccessToken']
        with client(team, token) as participant, client(team, principal='reader') as selected:
            refused('AccessDeniedException', lambda: participant.delete_project(**PROJECT), 403)
            refused('AccessDeniedException', selected.list_spaces, 403)
        assert sdk.get_project(**PROJECT)['description'] == 'SDK'
        surfaces(team, sdk)
        assert other.get_space(name='demo')['description'] == 'Initial'
        refused('ResourceNotFoundException', lambda: other.get_project(**PROJECT), 404)
        other.delete_project(spaceName='demo', name='sample')
        other.delete_space(name='demo')
        assert other.list_spaces()['items'] == []

    with started(team) as sdk:
        assert sdk.get_project(**PROJECT)['description'] == 'Edited in console'
        assert sdk.get_space(name='demo')['description'] == 'Changed'
        assert sdk.get_workflow(**SAMPLE, id=BUILD['id'])['createdTime'] == flow['createdTime']
        sdk.delete_project(**PROJECT)
        sdk.delete_project(spaceName='demo', name='sample')
        assert sdk.list_projects(spaceName='demo')['items'] == []
        sdk.create_project(spaceName='demo', displayName='Sample')
        assert sdk.list_workflows(**SAMPLE)['items'] == []
        refused('ResourceNotFoundException', lambda: sdk.get_workflow(**SAMPLE, id=BUILD['id']), 404)
        sdk.delete_project(spaceName='demo', name='sample')
        sdk.delete_space(name='demo')
    with started(team) as sdk:
        assert sdk.list_spaces()['items'] == []
        refused('ResourceNotFoundException', lambda: sdk.get_space(name='demo'), 404)


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        run(Team(first), Team(second))
    print('CodeCatalyst passed SDK, console, Scalar, two-team isolation, restart and cleanup.')
