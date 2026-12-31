"""Check the network console against local IaaS and the served Scalar reference."""
from contextlib import closing
import os
import re
import shutil
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from reflow import assert_reflow
from sakura_apprun_console import BINARY, CONSOLE, REPORTS, button, login
from sakura_cli import BASE, CLI

ROOT = BASE.removesuffix('/disk')
ROUTE = CONSOLE + '#/sakura-network'
DOCS = '/_simulator/docs/sakura-network'
TYPES = {'switch': 'Switch', 'bridge': 'Bridge', 'interface': 'Interface', 'packetfilter': 'Packet filter'}


def session(browser, cli, operations):
    failures = []

    def local(route):
        if not route.request.url.startswith(cli.origin + '/'):
            failures.append('external request')
            route.abort()
            return
        route.continue_()

    def record(response):
        path = urlsplit(response.url).path
        # The test navigates from Disks. Count only console network operations.
        if path == BASE and response.request.method == 'GET':
            return
        if response.ok and path.startswith(ROOT + '/'):
            relative = re.sub(r'/\d+', '/{id}', path[len(ROOT):], count=1)
            operations.add((response.request.method.lower(), re.sub(r'/\d+$', '/{target}', relative)))

    context = browser.new_context(viewport={'width': 1440, 'height': 960}, service_workers='block')
    context.route('**/*', local)
    context.on('response', record)
    context.on('weberror', lambda _: failures.append('page error'))
    return context, failures


def reference(context, cli, bridge, switch):
    docs = context.new_page()
    docs.set_default_timeout(18000)
    with docs.expect_response(cli.origin + DOCS + '/network.json') as document:
        docs.goto(cli.origin + DOCS + '.html')
    spec = document.value.json()
    assert spec['servers'] == [{'url': ROOT}]
    expected = {(method, path) for path, methods in spec['paths'].items() for method in methods}
    assert len(expected) == 27
    expect(docs.get_by_role('heading', name='ListBridges', exact=True).first).to_be_visible()
    button(docs, 'Test Request (get /bridge)').click()
    with docs.expect_response(lambda r: r.request.method == 'GET' and urlsplit(r.url).path == ROOT + '/bridge') as sent:
        docs.get_by_role('button').filter(has_text='Send Request').last.click()
    assert sent.value.status == 200
    [row] = sent.value.json()['Bridges']
    assert row['ID'] == bridge and row['SwitchInZone']['ID'] == switch
    docs.close()
    return expected


def select(page, label, value):
    page.get_by_role('combobox', name=label, exact=True).select_option(value)


def fill(page, label, value):
    page.get_by_label(label, exact=True).fill(value)


def choose(page, kind, key=None):
    select(page, 'Resource type', kind)
    if key:
        button(page, key).click()
        expect(button(page, 'Edit')).to_be_visible()


def connect(page, kind, key):
    select(page, TYPES[kind], key)
    button(page, 'Connect ' + TYPES[kind].lower()).click()
    expect(button(page, 'Disconnect ' + TYPES[kind].lower())).to_be_enabled()


def disconnect(page, kind):
    button(page, 'Disconnect ' + TYPES[kind].lower()).click()
    expect(button(page, 'Connect ' + TYPES[kind].lower())).to_be_visible()


def remove(page, kind, key):
    button(page, 'Delete ' + TYPES[kind].lower()).click()
    fill(page, 'Confirm resource ID', 'wrong')
    expect(button(page, 'Delete')).to_be_disabled()
    fill(page, 'Confirm resource ID', key)
    button(page, 'Delete').press('Enter')


def create(page, cli, kind, server):
    choose(page, kind)
    button(page, 'Create ' + TYPES[kind].lower()).click()
    if kind == 'interface':
        fill(page, 'Server ID', server)
    else:
        fill(page, 'Name', 'lab-' + kind)
    if kind == 'packetfilter':
        button(page, 'Add rule').click()
        select(page, 'Protocol', 'ip')
        select(page, 'Action', 'deny')
    button(page, 'Create').press('Enter')
    expect(button(page, 'Edit')).to_be_visible()
    one = TYPES[kind].title().replace(' ', '')
    path = ROOT + '/' + kind
    [row] = cli.call('GET', path)[one + ('es' if kind == 'switch' else 's')]
    key = row['ID']
    expect(page.get_by_role('main')).to_contain_text(key)
    path += '/' + key
    button(page, 'Edit').click()
    if kind == 'packetfilter':
        fill(page, 'Rule description', 'outdated')
        cli.call('PUT', path, {'PacketFilter': {'Expression': []}, 'OriginalExpressionHash': row['ExpressionHash']})
        button(page, 'Save changes').click()
        expect(page.get_by_role('main').get_by_role('alert')).to_contain_text('409')
        assert cli.call('GET', path)[one]['Expression'] == []
        button(page, 'Refresh').click()
        button(page, 'Edit').click()
        button(page, 'Add rule').click()
        fill(page, 'Rule description', 'local')
        fill(page, 'Source network', '192.0.2.0/24')
        fill(page, 'Destination port', '443')
    elif kind == 'interface':
        fill(page, 'User IP address', '192.0.2.7')
    else:
        fill(page, 'Description', 'local')
    button(page, 'Save changes').click()
    expect(button(page, 'Edit')).to_be_visible()
    updated = cli.call('GET', path)[one]
    if kind == 'packetfilter':
        [rule] = updated['Expression']
        assert rule['Description'] == 'local' and rule['DestinationPort'] == '443'
    elif kind == 'interface':
        assert updated['UserIPAddress'] == '192.0.2.7' and updated['Server']['ID'] == server
    else:
        assert updated['Description'] == 'local'
    return key


def configure(browser, cli, operations):
    server = cli.call('POST', ROOT + '/server', {'Server': {
        'Name': 'web', 'ServerPlan': {'CPU': 2, 'MemoryMB': 4096},
    }}, 201)['Server']['ID']
    context, failures = session(browser, cli, operations)
    with closing(context):
        page = login(context, cli, 'learner')
        page.goto(cli.origin + CONSOLE + '#/sakura-disks')
        button(page, 'Network').press('Enter')
        expect(page.get_by_role('heading', name='Network', exact=True)).to_be_visible()
        expect(page.locator('a[href="' + DOCS + '.html"]')).to_be_visible()
        bridge = create(page, cli, 'bridge', server)
        switch = create(page, cli, 'switch', server)
        connect(page, 'bridge', bridge)
        remove(page, 'switch', switch)
        expect(page.get_by_role('main').get_by_role('alert')).to_contain_text('409')
        button(page, 'Refresh').click()
        expect(button(page, 'Disconnect bridge')).to_be_visible()
        packet = create(page, cli, 'packetfilter', server)
        nic = create(page, cli, 'interface', server)
        connect(page, 'switch', 'shared')
        assert cli.call('GET', ROOT + '/interface/' + nic)['Interface']['Switch']['Scope'] == 'shared'
        disconnect(page, 'switch')
        connect(page, 'switch', switch)
        connect(page, 'packetfilter', packet)
        assert_reflow(page)
        page.screenshot(path=REPORTS / 'sakura-network-desktop.png', full_page=True)
        assert ('get', '/bridge') in operations
        expected = reference(context, cli, bridge, switch)
    assert not failures, failures
    guest, failures = session(browser, cli, operations)
    with closing(guest):
        page = login(guest, cli, 'other')
        page.goto(cli.origin + CONSOLE + '#/sakura-disks')
        expect(button(page, 'AppRun')).to_be_visible()
        expect(button(page, 'Network')).to_have_count(0)
        page.goto(cli.origin + ROUTE)
        expect(page.get_by_role('main')).to_be_visible()
        expect(button(page, switch)).to_have_count(0)
        cli.call('GET', ROOT + '/switch', status=403, principal='other')
    assert not failures, failures
    return expected, server, {'bridge': bridge, 'switch': switch, 'interface': nic, 'packetfilter': packet}


def cleanup(browser, cli, operations, server, ids):
    row = cli.call('GET', ROOT + '/interface/' + ids['interface'])['Interface']
    assert row['Switch']['ID'] == ids['switch'] and row['PacketFilter']['ID'] == ids['packetfilter']
    context, failures = session(browser, cli, operations)
    with closing(context):
        page = login(context, cli, 'learner')
        page.goto(cli.origin + ROUTE)
        choose(page, 'interface', ids['interface'])
        page.set_viewport_size({'width': 390, 'height': 844})
        select(page, 'Language', 'ja')
        expect(button(page, 'スイッチを切断')).to_be_visible()
        expect(page.get_by_role('main')).to_contain_text('192.0.2.7')
        assert_reflow(page)
        page.screenshot(path=REPORTS / 'sakura-network-mobile.png', full_page=True)
        select(page, '言語', 'en')
        disconnect(page, 'switch')
        disconnect(page, 'packetfilter')
        for kind in ('interface', 'switch', 'bridge', 'packetfilter'):
            if kind != 'interface':
                choose(page, kind, ids[kind])
            if kind == 'switch':
                disconnect(page, 'bridge')
            remove(page, kind, ids[kind])
            expect(page.get_by_text('No resources of this type.', exact=True)).to_be_visible()
            assert cli.call('GET', ROOT + '/' + kind)['Total'] == 0
        cli.call('DELETE', ROOT + '/server/' + server)
        assert cli.call('GET', ROOT + '/server')['Total'] == 0
    assert not failures, failures


def run():
    REPORTS.mkdir(parents=True, exist_ok=True)
    exe = os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium')
    operations = set()
    with TemporaryDirectory(prefix='sakura-network-') as directory, sync_playwright() as playwright:
        with closing(playwright.chromium.launch(executable_path=exe)) as browser:
            with closing(CLI(str(BINARY), directory, 'network-console')) as cli:
                expected, server, ids = configure(browser, cli, operations)
            with TemporaryDirectory(prefix='sakura-other-') as other:
                with closing(CLI(str(BINARY), other, 'other-console')) as second:
                    for kind in ids:
                        assert second.call('GET', ROOT + '/' + kind)['Total'] == 0
            with closing(CLI(str(BINARY), directory, 'network-console')) as cli:
                cleanup(browser, cli, operations, server, ids)
    assert operations == expected, operations ^ expected
    print('Sakura network console, 27 operations, Scalar Send, restart and cleanup passed')


if __name__ == '__main__':
    run()
