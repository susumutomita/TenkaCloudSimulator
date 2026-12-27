"""Operate Sakura's management API from the console and its data API with boto3."""
from contextlib import closing
import os
import shutil
from tempfile import TemporaryDirectory

from playwright.sync_api import Error, expect, sync_playwright
from reflow import assert_reflow
from sakura_apprun_console import BINARY, CONSOLE, REPORTS, button, login
from sakura_cli import CLI
from sakura_object_storage import MANAGE, refused, s3

ROUTE = CONSOLE + '#/sakura-object-storage'
SITE = MANAGE + 'isk01/v2/'
BUCKET = 'shared-photos'
ITEM = MANAGE + 'fed/v1/buckets/' + BUCKET


def session(browser, cli, failures, writes):
    def local(route):
        request = route.request
        if not request.url.startswith(cli.origin + '/') or '/keys' in request.url or '/s3.' in request.url:
            failures.append('unexpected request')
            route.abort()
            return
        if request.url.startswith(cli.origin + MANAGE) and request.method != 'GET':
            writes.append(request.method)
        route.continue_()

    context = browser.new_context(viewport={'width': 1440, 'height': 960}, service_workers='block')
    context.route('**/*', local)
    context.on('weberror', lambda _: failures.append('page error'))
    return closing(context)


def confirm(page, label, value):
    field = page.get_by_label('Confirm ' + label, exact=True)
    field.fill('wrong')
    expect(button(page, 'Delete')).to_be_disabled()
    field.fill(str(value))
    button(page, 'Delete').click()


def switch_identity(context, cli):
    page = context.new_page()
    page.set_default_timeout(10000)
    page.goto(cli.origin + CONSOLE)
    try:
        page.get_by_label('Access token', exact=True).fill(cli.token)
    except Error:
        raise AssertionError('Could not fill the local operator form') from None
    button(page, 'Open sandbox').click()
    page.wait_for_url(cli.origin + CONSOLE + '**')
    page.goto(cli.origin + CONSOLE + '#/sakura-disks')
    expect(button(page, 'AppRun')).to_be_visible()
    for principal in ('learner', 'other', 'learner'):
        page.locator('summary[aria-label="Account menu"]').click()
        button(page, 'Choose identity').click()
        dialog = page.get_by_role('dialog')
        dialog.get_by_label('Principal name', exact=True).fill(principal)
        with page.expect_response(cli.origin + '/_simulator/v1/capabilities') as discovery:
            button(dialog, 'Choose identity').click()
        assert discovery.value.json()['sakuraObjectStorage']['console'] == (principal == 'learner')
        if principal == 'learner':
            expect(button(page, 'Object Storage')).to_be_visible()
        else:
            expect(button(page, 'Object Storage')).to_have_count(0)


def create(browser, cli):
    failures, writes = [], []
    with session(browser, cli, failures, writes) as owner:
        page = login(owner, cli, 'learner')
        page.goto(cli.origin + CONSOLE + '#/sakura-disks')
        button(page, 'Object Storage').press('Enter')
        expect(page.get_by_role('heading', name='Object Storage', exact=True)).to_be_visible()
        site = page.get_by_role('combobox', name='Site', exact=True)
        site.select_option('isk01')
        button(page, 'Create site account').press('Enter')
        button(page, 'Create bucket').click()
        page.get_by_label('Bucket name', exact=True).fill(BUCKET)
        # Lose the read after the PUT and verify that the UI never repeats it.
        page.route(cli.origin + SITE + 'buckets', lambda route: route.abort(), times=1)
        with page.expect_response(cli.origin + ITEM) as created:
            button(page, 'Create').press('Enter')
        assert created.value.status == 201
        expect(page.get_by_role('main').get_by_role('alert')).to_be_visible()
        expect(page.get_by_text('Changes saved.', exact=True)).to_be_visible()
        button(page, 'Refresh').click()
        expect(button(page, 'View usage')).to_be_visible()
        [bucket] = cli.call('GET', SITE + 'buckets')['data']
        assert bucket['name'] == BUCKET
        site.select_option('tky01')
        expect(button(page, 'Create site account')).to_be_enabled()
        expect(page.get_by_text(BUCKET, exact=True)).to_have_count(0)
        site.select_option('isk01')
        button(page, 'Create permission').click()
        page.get_by_label('Display name', exact=True).fill('Readers')
        page.get_by_role('checkbox', name='Read ' + BUCKET, exact=True).check()
        button(page, 'Create').click()
        expect(button(page, 'Edit permission')).to_be_visible()
        [permission] = cli.call('GET', SITE + 'permissions')['data']
        path = SITE + 'permissions/' + str(permission['id'])
        key = cli.call('POST', path + '/keys', status=201)['data']
        with closing(s3(cli, key)) as client:
            refused(403, client.put_object, Bucket=BUCKET, Key='post', Body=b'test')
            # A PUT replaces every permission field. An open form must not overwrite
            # a change that is already visible through the management API.
            button(page, 'Edit permission').click()
            page.get_by_role('checkbox', name='Write ' + BUCKET, exact=True).check()
            cli.call('PUT', path, {'display_name': 'API readers', 'bucket_controls': [
                {'bucket_name': BUCKET, 'can_read': True, 'can_write': False},
            ]})
            button(page, 'Save changes').press('Enter')
            expect(page.get_by_role('main').get_by_role('alert')).to_contain_text('changed')
            assert cli.call('GET', path)['data']['display_name'] == 'API readers'
            button(page, 'Refresh').click()
            button(page, 'Edit permission').click()
            expect(page.get_by_label('Display name', exact=True)).to_have_value('API readers')
            page.get_by_role('checkbox', name='Write ' + BUCKET, exact=True).check()
            button(page, 'Save changes').press('Enter')
            expect(button(page, 'Edit permission')).to_be_visible()
            client.put_object(Bucket=BUCKET, Key='post', Body=b'test')
            assert client.get_object(Bucket=BUCKET, Key='post')['Body'].read() == b'test'
        assert_reflow(page)
        page.screenshot(path=REPORTS / 'sakura-object-storage-desktop.png', full_page=True)

        with session(browser, cli, failures, writes) as guest:
            other = login(guest, cli, 'other')
            other.goto(cli.origin + CONSOLE + '#/sakura-disks')
            expect(button(other, 'AppRun')).to_be_visible()
            expect(button(other, 'Object Storage')).to_have_count(0)
            other.goto(cli.origin + ROUTE)
            expect(other.get_by_role('main')).to_be_visible()
            expect(other.get_by_text(BUCKET, exact=True)).to_have_count(0)
            cli.call('GET', SITE + 'buckets', status=403, principal='other')
    with session(browser, cli, failures, writes) as operator:
        switch_identity(operator, cli)
    assert not failures and writes == ['POST', 'PUT', 'POST', 'PUT'], (failures, writes)
    return permission['id'], key


def after_restart(browser, cli, permission, key):
    failures, writes = [], []
    with session(browser, cli, failures, writes) as owner:
        page = login(owner, cli, 'learner')
        page.goto(cli.origin + ROUTE)
        button(page, 'View usage').click()
        usage = cli.call('GET', SITE + 'buckets/' + BUCKET + '/usage')['data']
        assert usage == {'num_objects_per_bucket': 1, 'amount_gib_per_bucket': 4 / (1 << 30)}
        expect(button(page, 'Back to overview')).to_be_visible()
        expect(page.get_by_role('main')).to_contain_text('4 bytes')
        page.set_viewport_size({'width': 390, 'height': 844})
        page.get_by_role('combobox', name='Language', exact=True).select_option('ja')
        expect(page.get_by_text('4 バイト', exact=True)).to_be_visible()
        assert_reflow(page)
        page.screenshot(path=REPORTS / 'sakura-object-storage-mobile.png', full_page=True)
        page.get_by_role('combobox', name='言語', exact=True).select_option('en')
        button(page, 'Back to overview').click()
        expect(button(page, 'Delete bucket')).to_be_visible()
        assert_reflow(page)
        page.screenshot(path=REPORTS / 'sakura-object-storage-overview.png', full_page=True)
        button(page, 'Delete bucket').click()
        with page.expect_response(cli.origin + ITEM) as denied:
            confirm(page, 'bucket name', BUCKET)
        assert denied.value.status == 409
        expect(page.get_by_role('main').get_by_role('alert')).to_be_visible()
        with closing(s3(cli, key)) as client:
            client.delete_object(Bucket=BUCKET, Key='post')
        page.reload()
        button(page, 'Delete permission').click()
        confirm(page, 'permission ID', permission)
        expect(button(page, 'Create permission')).to_be_enabled()
        assert cli.call('GET', SITE + 'permissions')['data'] == []
        button(page, 'Delete bucket').click()
        confirm(page, 'bucket name', BUCKET)
        expect(button(page, 'Delete site account')).to_be_enabled()
        assert cli.call('GET', SITE + 'buckets')['data'] == []
        cli.call('PUT', ITEM, {'cluster_id': 'isk01'}, status=409)
        account = cli.call('GET', SITE + 'account')['data']
        button(page, 'Delete site account').click()
        confirm(page, 'account ID', account['resource_id'])
        expect(button(page, 'Create site account')).to_be_enabled()
        cli.call('GET', SITE + 'account', status=404)
    assert not failures and writes == ['DELETE'] * 4, (failures, writes)


def run():
    REPORTS.mkdir(parents=True, exist_ok=True)
    exe = os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium')
    with TemporaryDirectory(prefix='sakura-storage-') as directory, sync_playwright() as playwright:
        with closing(playwright.chromium.launch(executable_path=exe)) as browser:
            with closing(CLI(str(BINARY), directory, 'storage-console')) as cli:
                permission, key = create(browser, cli)
            with closing(CLI(str(BINARY), directory, 'storage-console')) as cli:
                with TemporaryDirectory(prefix='sakura-other-') as other:
                    with closing(CLI(str(BINARY), other, 'other-console')) as second:
                        second.call('GET', SITE + 'account', status=404)
                        second.call('POST', SITE + 'account', status=201)
                        second.call('PUT', ITEM, {'cluster_id': 'isk01'}, status=201)
                        assert second.call('GET', SITE + 'permissions')['data'] == []
                        assert second.call('GET', SITE + 'buckets/' + BUCKET + '/usage')['data']['num_objects_per_bucket'] == 0
                        second.call('DELETE', ITEM, status=204)
                        second.call('DELETE', SITE + 'account', status=204)
                after_restart(browser, cli, permission, key)
    print('Sakura Object Storage console, permissions, S3, restart and cleanup passed')


if __name__ == '__main__':
    run()
