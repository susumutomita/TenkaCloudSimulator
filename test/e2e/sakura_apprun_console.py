"""Sakura AppRun (shared) configuration through the built console and native API."""
from contextlib import closing
import os
from pathlib import Path
import shutil
from tempfile import TemporaryDirectory

from playwright.sync_api import Error, expect, sync_playwright
from reflow import assert_reflow
from sakura_cli import CLI

BINARY = Path(os.environ.get('SIMULATOR_BINARY', 'dist/tenkacloud-simulator')).resolve()
REPORTS = Path(os.environ.get('SIMULATOR_REPORTS', 'reports'))
APPRUN = '/_simulator/providers/sakura/cloud/api/apprun/1.0/apprun/api/'
APPS = APPRUN + 'applications'
CONSOLE = '/_simulator/console/'


def button(page, name):
    return page.get_by_role('button', name=name, exact=True)


def login(context, cli, principal):
    token = cli.call('POST', '/_simulator/v1/access', {'Principal': principal})['AccessToken']
    page = context.new_page()
    page.set_default_timeout(10000)
    page.goto(cli.origin + CONSOLE)
    try:
        page.get_by_label('Access token', exact=True).fill(token)
    except Error:
        raise AssertionError('Could not fill the local login form') from None
    button(page, 'Open sandbox').click()
    page.wait_for_url(cli.origin + CONSOLE + '**')
    return page


def exercise(browser, cli):
    failures, writes = [], []

    def local(route):
        if not route.request.url.startswith(cli.origin + '/'):
            failures.append('external request')
            route.abort()
            return
        if route.request.url.startswith(cli.origin + APPRUN) and route.request.method != 'GET':
            writes.append(route.request.method)
        route.continue_()

    def session():
        context = browser.new_context(viewport={'width': 1440, 'height': 960}, service_workers='block')
        context.route('**/*', local)
        context.on('weberror', lambda _: failures.append('page error'))
        return closing(context)

    with session() as owner:
        page = login(owner, cli, 'learner')
        page.goto(cli.origin + CONSOLE + '#/sakura-disks')
        button(page, 'AppRun').press('Enter')
        expect(page.get_by_role('heading', name='Applications', exact=True)).to_be_visible()
        expect(button(page, 'Enable AppRun')).to_be_enabled()
        assert not writes
        button(page, 'Enable AppRun').press('Enter')
        button(page, 'Create application').click()
        name, image = 'local  日本語', 'registry.invalid/web:1'
        page.get_by_label('Application name', exact=True).fill(name)
        page.get_by_label('Container image', exact=True).fill(image)
        page.get_by_role('combobox', name='Language', exact=True).select_option('ja')
        expect(page.get_by_label('アプリケーション名', exact=True)).to_have_value(name)
        expect(page.get_by_label('コンテナイメージ', exact=True)).to_have_value(image)
        page.get_by_role('combobox', name='言語', exact=True).select_option('en')
        port = page.get_by_role('spinbutton', name='Port', exact=True)
        port.fill('8012')
        button(page, 'Create').press('Enter')
        expect(page.get_by_role('alert')).to_contain_text('reserved')
        assert writes == ['POST']
        port.fill('8080')
        button(page, 'Create').press('Enter')
        expect(page.get_by_role('heading', name=name, exact=True)).to_be_visible()
        expect(page.get_by_role('heading', name='Versions', exact=True)).to_be_visible()
        expect(page.get_by_text('UnHealthy', exact=True).first).to_be_visible()
        assert_reflow(page)
        page.screenshot(path=REPORTS / 'sakura-apprun-desktop.png', full_page=True)

        [row] = cli.call('GET', APPS)['data']
        assert row['name'] == name and row['status'] == 'UnHealthy' and not row['public_url']
        path = APPS + '/' + row['id']
        original = cli.call('GET', path)
        assert original['components'][0]['deploy_source']['container_registry']['image'] == image
        [first] = cli.call('GET', path + '/versions')['data']

        # A different signed-in participant must not be offered registration or see the saved app.
        with session() as other:
            denied = login(other, cli, 'other')
            with denied.expect_response(cli.origin + APPRUN + 'user') as response:
                denied.goto(cli.origin + CONSOLE + '#/sakura-apprun')
            assert response.value.status == 403
            expect(denied.get_by_role('main').get_by_role('alert')).to_be_visible()
            expect(button(denied, 'Enable AppRun')).to_have_count(0)
            expect(denied.get_by_text(name, exact=True)).to_have_count(0)

        # An API change while the form is open must survive an unrelated edit.
        button(page, 'Edit settings').click()
        expect(port).to_have_value('8080')
        cli.call('PATCH', path, {'port': 8181})
        cli.call('PUT', path + '/traffics', [
            {'version_name': first['name'], 'percent': 40}, {'is_latest_version': True, 'percent': 60},
        ])
        page.get_by_role('spinbutton', name='Timeout (seconds)', exact=True).fill('90')
        # Interrupt only the read after the real PATCH. Refresh must not repeat the write.
        page.route(cli.origin + path + '/versions', lambda route: route.abort(), times=1)
        with page.expect_response(lambda r: r.url == cli.origin + path and r.request.method == 'PATCH') as updated:
            button(page, 'Save changes').click()
        assert updated.value.status == 200
        expect(page.get_by_role('main').get_by_role('alert')).to_be_visible()
        expect(page.get_by_text('Changes saved.', exact=True)).to_be_visible()
        button(page, 'Refresh').click()
        expect(page.get_by_role('heading', name='Versions', exact=True)).to_be_visible()
        saved = cli.call('GET', path)
        assert saved['timeout_seconds'] == 90 and saved['port'] == 8181
        assert saved['components'] == original['components']
        latest, middle, oldest = cli.call('GET', path + '/versions')['data']
        assert oldest == first and len({v['id'] for v in (latest, middle, oldest)}) == 3
        expect(page.get_by_text('8181', exact=True)).to_be_visible()
        for version, text in ((latest, '60% Latest'), (middle, '—'), (oldest, '40% Pinned')):
            expect(page.get_by_role('row').filter(has_text=version['name'])).to_contain_text(text)

        page.set_viewport_size({'width': 390, 'height': 844})
        button(page, 'Back to applications').click()
        expect(button(page, name)).to_be_visible()
        assert_reflow(page)
        button(page, name).click()
        expect(page.get_by_text(latest['name'], exact=True)).to_be_visible()
        assert_reflow(page)
        page.screenshot(path=REPORTS / 'sakura-apprun-mobile.png', full_page=True)
        button(page, 'Delete application').click()
        confirm = page.get_by_label('Confirm application name', exact=True)
        expect(page.locator('.sakura-form strong bdi')).to_have_css('white-space', 'break-spaces')
        confirm.fill(' '.join(name.split()))
        expect(button(page, 'Delete')).to_be_disabled()
        confirm.fill(name)
        button(page, 'Delete').click()
        expect(button(page, 'Create application')).to_be_enabled()
        expect(button(page, name)).to_have_count(0)
        assert cli.call('GET', APPS)['data'] == []
        cli.call('GET', path + '/versions', status=404)
    assert writes == ['POST', 'POST', 'PATCH', 'DELETE'], writes
    assert not failures, failures


def run():
    REPORTS.mkdir(parents=True, exist_ok=True)
    executable = os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium')
    with TemporaryDirectory(prefix='apprun-console-') as directory, sync_playwright() as playwright:
        with closing(CLI(str(BINARY), directory, 'apprun-console')) as cli:
            with closing(playwright.chromium.launch(executable_path=executable)) as browser:
                exercise(browser, cli)
    print('Sakura AppRun console and native configuration lifecycle passed')


if __name__ == '__main__':
    run()
