"""One ROSA configuration shared by Cloudscape, the local API and Scalar Send."""
import argparse
from contextlib import closing
import os
from pathlib import Path
import shutil
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import Error, expect, sync_playwright

from aws_catalog import Team
from reflow import assert_reflow
from rosa import FLAGS, PATH, sdk


def exercise(team, browser, client):
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'learner'})['AccessToken']
    owner = sdk(client, team) if client else None
    failures, writes = [], []

    def local(route):
        r = route.request
        if not r.url.startswith(team.endpoint + '/'):
            failures.append('outside simulator')
            route.abort()
            return
        if r.url.startswith(team.endpoint + PATH) and r.method != 'GET':
            writes.append(r.method)
        route.continue_()

    with closing(browser.new_context(viewport={'width': 1440, 'height': 960}, service_workers='block')) as context:
        context.route('**/*', local)
        context.on('weberror', lambda _: failures.append('page error'))
        page = context.new_page()
        page.set_default_timeout(12000)

        def button(name):
            return page.get_by_role('button', name=name, exact=True)

        def capture(label):
            assert_reflow(page)
            if directory := os.environ.get('SIMULATOR_REPORTS'):
                page.screenshot(path=Path(directory) / ('rosa-' + label + '.png'), full_page=True)

        page.goto(team.endpoint + '/_simulator/console/')
        try:
            page.get_by_label('Access token', exact=True).fill(token)
        except Error:
            raise AssertionError('Could not enter the local token') from None
        button('Open sandbox').click()
        button('ROSA').press('Enter')
        button('Create cluster').click()
        page.get_by_role('textbox', name='Cluster name', exact=True).fill('cloud-demo')
        workers = page.get_by_role('spinbutton', name='Desired workers', exact=True)
        workers.fill('1')
        button('Create').click()
        expect(workers).to_have_attribute('aria-invalid', 'true')
        assert not writes
        workers.fill('4')
        button('Create').click()
        expect(page.get_by_role('heading', level=1, name='cloud-demo')).to_be_visible()
        expect(page.get_by_text('pending', exact=True)).to_be_visible()
        capture('detail')
        [saved] = team.control('GET', PATH, token=token)['items']
        assert saved['name'] == 'cloud-demo' and saved['nodes']['compute'] == 4
        key = saved['id']
        if owner:
            assert owner('get', ID=key)['compute'] == 4
            owner('scale', ID=key, Compute=5)
            button('Refresh').click()
            expect(page.get_by_text('5', exact=True)).to_be_visible()

        button('Edit workers').click()
        workers.fill('6')
        # The committed change survives an interrupted read. Only repeat the GET.
        page.route(team.endpoint + PATH + '/' + key, lambda route: route.abort() if
                   route.request.method == 'GET' else route.fallback())
        button('Save changes').click()
        expect(page.get_by_role('main').get_by_role('alert').first).to_be_visible()
        expect(page.get_by_text('Changes saved.', exact=True)).to_be_visible()
        page.unroute(team.endpoint + PATH + '/' + key)
        button('Refresh').click()
        expect(page.get_by_text('6', exact=True)).to_be_visible()
        page.set_viewport_size({'width': 390, 'height': 844})
        page.get_by_role('combobox', name='Language', exact=True).select_option('ja')
        expect(button('ワーカー数を編集')).to_be_visible()
        capture('mobile')
        page.get_by_role('combobox', name='言語', exact=True).select_option('en')
        button('Back to clusters').click()
        expect(button('cloud-demo')).to_be_visible()
        assert_reflow(page)
        page.set_viewport_size({'width': 1440, 'height': 960})

        # Exercise the actual Test Request panel against the owner's saved state.
        docs = context.new_page()
        docs.set_default_timeout(18000)
        docs.goto(team.endpoint + '/_simulator/docs/rosa.html')
        expect(docs.get_by_role('heading', name='ListClusters', exact=True).first).to_be_visible()
        docs.get_by_role('button', name='Test Request (get /api/clusters_mgmt/v1/clusters)', exact=True).click()
        with docs.expect_response(lambda response: response.request.method == 'GET' and urlsplit(response.url).path == PATH) as sent:
            docs.get_by_role('button').filter(has_text='Send Request').last.click()
        assert sent.value.status == 200
        [row] = sent.value.json()['items']
        assert row['id'] == key and row['nodes']['compute'] == 6 and row['state'] == 'pending'
        docs.close()
        button('cloud-demo').click()
        button('Delete cluster').click()
        confirm = page.get_by_role('textbox', name='Confirm cluster name', exact=True)
        confirm.fill('other')
        expect(button('Delete')).to_be_disabled()
        confirm.fill('cloud-demo')
        button('Delete').click()
        expect(button('Create cluster')).to_be_enabled()
        assert team.control('GET', PATH, token=token)['total'] == 0
        if owner:
            owner('get', 404, ID=key)
        assert writes == ['POST', 'PATCH', 'DELETE'], writes
        assert not failures, failures


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--client', type=Path)
    client = parser.parse_args().client
    with tempfile.TemporaryDirectory(prefix='rosa-ui-') as directory, sync_playwright() as pw:
        team = Team(directory)
        try:
            team.start(FLAGS)
            exe = os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium')
            with closing(pw.chromium.launch(executable_path=exe)) as browser:
                exercise(team, browser, client)
        finally:
            if team.process:
                team.stop()
    print('ROSA configuration through Cloudscape and Scalar Send passed')


if __name__ == '__main__':
    main()
