"""Shared Claude workspace state across Cloudscape, AnthropicAWS and Scalar.

Requires the same anthropic[aws] package as claude_platform.py and Playwright.
All inputs are synthetic. The simulator has no inference backend in this test.
"""
from contextlib import contextmanager
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect

from aws_catalog import Team
from claude_platform import MODEL, connect
from reflow import assert_reflow
from scalar_reference import Reference

WORKSPACES = '/v1/organizations/workspaces'


@contextmanager
def signed_in(team, browser, token, width):
    context = browser.new_context(viewport={'width': width, 'height': 900}, service_workers='block')
    errors = []

    def local(route):
        if route.request.url.startswith(team.endpoint + '/'):
            route.continue_()
        else:
            errors.append('request outside the team')
            route.abort()

    try:
        context.route('**/*', local)
        login = context.request.post(team.endpoint + '/_simulator/login', form={'token': token}, max_redirects=0)
        assert login.status == 303
        page = context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/claude-platform')
        expect(page.get_by_role('heading', name='Workspaces', exact=True)).to_be_visible()
        yield page
        assert not errors, errors
    finally:
        context.close()


def from_reference(team, page):
    page.goto(team.endpoint + '/_simulator/docs/claude-platform.html')
    page.get_by_text('List workspaces', exact=True).first.click()
    page.get_by_role('button', name=f'Test Request (get {WORKSPACES})', exact=True).click()
    with page.expect_response(lambda r: urlsplit(r.url).path == WORKSPACES and r.request.method == 'GET') as sent:
        page.get_by_role('button', name=re.compile('^Send get request to ')).click()
    answer = sent.value
    assert answer.status == 200
    assert answer.request.header_value('cookie') and not answer.request.header_value('x-simulator-token')
    return {w['id']: w['name'] for w in answer.json()['data']}


def button(parent, name):
    return parent.get_by_role('button', name=name, exact=True)


def submit(page, action, name, save, path, status=200, tag=None):
    button(page, action).click()
    title = 'Edit workspace' if action == 'Edit' else save
    dialog = page.get_by_role('dialog', name=title, exact=True)
    if name:
        dialog.get_by_label('Workspace name', exact=True).fill(name)
    if tag:
        button(dialog, 'Add tag').click()
        dialog.get_by_role('textbox', name='Key 1', exact=True).fill(tag[0])
        dialog.get_by_role('textbox', name='Value 1', exact=True).fill(tag[1])
    assert_reflow(page)
    with page.expect_response(lambda r: urlsplit(r.url).path == path and r.request.method == 'POST') as saved:
        button(dialog, save).click()
    assert saved.value.status == status
    if status == 200:
        expect(dialog).to_be_hidden()


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-claude-console-') as directory:
        team = Team(directory)
        try:
            team.start()
            with connect(team, 'wrkspc_unused', region='us-east-1') as sdk, Reference(team) as ref:
                api = sdk.organization.workspaces
                seed = api.create(name='   ', tags={'Owner': 'test'})
                with signed_in(team, ref.browser, team.token, 1440) as page:
                    page.get_by_text('Include default workspace', exact=True).click()
                    button(page, 'Default').click()
                    expect(button(page, 'Edit')).to_be_visible()
                    expect(button(page, 'Archive')).to_have_count(0)
                    button(page, 'Edit').click()
                    dialog = page.get_by_role('dialog', name='Edit workspace', exact=True)
                    expect(dialog.get_by_label('Workspace name', exact=True)).to_be_disabled()
                    button(dialog, 'Cancel').click()
                    page.get_by_text('Include default workspace', exact=True).click()
                    # Names containing only spaces use their ID as the link text.
                    button(page, seed.id).click()
                    expect(page.get_by_text('No models configured', exact=True)).to_be_visible()
                    submit(page, 'Edit', 'Renamed', 'Save changes', WORKSPACES + '/' + seed.id)
                    changed = api.retrieve(seed.id)
                    assert changed.name == 'Renamed' and changed.tags == seed.tags
                    submit(page, 'Create workspace', 'From console', 'Create workspace', WORKSPACES, tag=('Stage', 'test'))
                    expect(button(page, 'From console')).to_be_visible()
                    ids = {w.name: w.id for w in api.list()}
                    assert api.retrieve(ids['From console']).tags == {'Stage': 'test'}
                    assert from_reference(team, page) == {seed.id: 'Renamed', ids['From console']: 'From console'}

                team.control('PUT', '/_simulator/v1/iam/principals/reader/policy', {'Version': '2012-10-17', 'Statement': [
                    {'Effect': 'Allow', 'Action': ['aws-external-anthropic:ListWorkspaces'], 'Resource': '*'}]})
                reader = team.control('POST', '/_simulator/v1/access', {'Principal': 'reader'})['AccessToken']
                with signed_in(team, ref.browser, reader, 390) as page:
                    expect(button(page, 'Renamed')).to_be_visible()
                    submit(page, 'Create workspace', 'Forbidden', 'Create workspace', WORKSPACES, 403)
                    expect(page.get_by_text('Access denied', exact=True)).to_be_visible()
                    assert_reflow(page)
                    assert {w.name: w.id for w in api.list()} == ids

            team.stop()
            # A mapping advertises the local ID even if the model server is offline.
            team.start(['--bedrock-runtime-backend', 'ollama', '--bedrock-ollama-url', 'http://127.0.0.1:11434',
                        '--claude-platform-model', MODEL + '=synthetic:latest'])
            with connect(team, 'wrkspc_unused', region='us-east-1') as sdk, Reference(team) as ref:
                with signed_in(team, ref.browser, team.token, 390) as page:
                    for name, identity in ids.items():
                        button(page, name).click()
                        expect(page.get_by_text(re.compile(re.escape(MODEL)))).to_be_visible()
                        submit(page, 'Archive', None, 'Archive workspace', f'{WORKSPACES}/{identity}/archive')
                        expect(button(page, name)).to_have_count(0)
                        assert sdk.organization.workspaces.retrieve(identity).archived_at
                    assert list(sdk.organization.workspaces.list()) == []
                    page.get_by_text('Include archived workspaces', exact=True).click()
                    for name in ids:
                        expect(button(page, name)).to_be_visible()
                    assert_reflow(page)
        finally:
            if team.process:
                team.stop()
    print('Claude workspaces passed across SDK, console and Scalar, including denial, restart and archive.')


if __name__ == '__main__':
    main()
