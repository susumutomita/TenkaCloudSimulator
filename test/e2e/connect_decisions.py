"""Exercise local Amazon Connect Decisions against the SDK's real Supply Chain data lake."""
from contextlib import closing, contextmanager
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import re
import tempfile

from playwright.sync_api import expect

from aws_catalog import Team, refused
from reflow import assert_reflow
from scalar_reference import Reference

INSTANCES = '/_simulator/v1/connect-decisions/us-east-1/instances'
SKU = 'part-1'
SCHEMA = {
    'name': 'StockRisks',
    'fields': [{'name': name, 'type': kind, 'isRequired': True}
               for name, kind in [('sku', 'STRING'), ('stock', 'INT'), ('target', 'INT')]],
    'primaryKeys': [{'name': 'sku'}],
}


@contextmanager
def started(team):
    try:
        team.start()
        with closing(team.client('supplychain')) as sdk:
            yield sdk
    finally:
        if team.process is not None:
            team.stop()


def local(team, path=INSTANCES, body=None, status=200, token=None, principal=None):
    headers = {'X-Simulator-Token': team.token if token is None else token, 'Content-Type': 'application/json'}
    if principal:
        headers['X-Simulator-Principal'] = principal
    with closing(HTTPConnection('127.0.0.1', team.port, timeout=5)) as connection:
        method = 'GET' if body is None else 'POST'
        connection.request(method, path, json.dumps(body) if body is not None else None, headers)
        response = connection.getresponse()
        data = response.read()
        assert response.status == status, (method, path, status, response.status)
        if status == 200:
            return json.loads(data)
        if status in (401, 403):
            assert SKU.encode() not in data and b'revision' not in data
            if status == 401:
                assert response.headers.get_content_type() == 'application/json'
                assert json.loads(data) == {'error': 'A valid simulator access token is required'}
        elif status == 409:
            assert json.loads(data)['message']


def row(stock, target=9, sku=SKU):
    return {'sku': sku, 'stock': stock, 'target': target}


def send(sdk, instance, dataset, records, operation='UPSERT', status='SUCCEEDED'):
    event = sdk.send_data_integration_event(
        instanceId=instance, eventType='scn.data.dataset', eventGroupId='g', data=json.dumps(records),
        datasetTarget={'datasetIdentifier': dataset, 'operationType': operation})
    details = sdk.get_data_integration_event(instanceId=instance, eventId=event['eventId'])['event']['datasetTargetDetails']
    assert details['datasetLoadExecution']['status'] == status, details


def insight(team, path, state, stock, target=9):
    item, = local(team, path)['insights']
    assert re.fullmatch(r'[A-Za-z0-9_-]{1,128}', item['revision'])
    assert item == dict(row(stock, target), shortfall=max(0, target - stock), status=state, revision=item['revision'])
    return item


def action(name, previous):
    return {'action': name, 'revision': previous['revision']}


def browser(team, path, initial, update):
    errors = []
    with Reference(team) as reference:
        def loopback(route):
            if route.request.url.startswith(team.endpoint + '/'):
                route.continue_()
            else:
                errors.append('browser request outside this team')
                route.abort()

        reference.context.route('**/*', loopback)
        page = reference.context.new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.goto(team.endpoint + '/_simulator/console/#/connect-decisions')
        expect(page.get_by_role('heading', name='Shortage insights', exact=True)).to_be_visible()
        card = page.get_by_role('article', name=SKU, exact=True)
        expect(card.get_by_text(SKU, exact=True)).to_be_visible()
        expect(card.get_by_text('Not started', exact=True)).to_be_visible()
        for number in ('2', '9', '7'):
            expect(card.get_by_text(number, exact=True)).to_be_visible()

        if os.environ.get('AXE_SCRIPT'):
            page.evaluate(Path(os.environ['AXE_SCRIPT']).read_text())

        def layout(width):
            page.set_viewport_size({'width': width, 'height': 900})
            assert_reflow(page)
            if os.environ.get('AXE_SCRIPT'):
                violations = page.evaluate("""async () => (await axe.run(document,
                    {runOnly:{type:'tag',values:['wcag2a','wcag2aa','wcag21a','wcag21aa']}})).violations.map(v=>v.id)""")
                assert not violations, (width, violations)
            if os.environ.get('SIMULATOR_REPORTS'):
                page.screenshot(path=Path(os.environ['SIMULATOR_REPORTS']) / f'connect-decisions-{width}.png', full_page=True)

        def click(label, command, previous, state, visible):
            url = team.endpoint + path + '/' + SKU
            with page.expect_response(lambda r: r.request.method == 'POST' and r.url == url) as sent:
                card.get_by_role('button', name=label, exact=True).click()
            response = sent.value
            assert response.status == 200 and response.request.post_data_json == action(command, previous)
            expect(card.get_by_text(visible, exact=True)).to_be_visible()
            result = insight(team, path, state, previous['stock'])
            assert result == response.json() and result['revision'] != previous['revision']
            return result

        layout(1440)
        accepted = click('Accept', 'Accept', initial, 'InProgress', 'In progress')
        local(team, path + '/' + SKU, action('Accept', accepted), 409)
        local(team, path + '/' + SKU, action('ActionTaken', initial), 409)
        assert local(team, path)['insights'] == [accepted]

        # The incoming stock change invalidates a previously valid action, even while still short.
        update(4)
        changed = insight(team, path, 'InProgress', 4)
        assert changed['revision'] != accepted['revision']
        local(team, path + '/' + SKU, action('ActionTaken', accepted), 409)
        refresh = page.get_by_role('button', name='Refresh', exact=True)
        refresh.click()
        expect(card.get_by_text('4', exact=True)).to_be_visible()
        layout(390)
        click('Action taken', 'ActionTaken', changed, 'PendingResolution', 'Pending resolution')
        expect(card.get_by_role('button', name='Action taken', exact=True)).to_have_count(0)
        update(9)
        refresh.click()
        expect(card.get_by_text('Completed', exact=True)).to_be_visible()
        expect(card.get_by_text('0', exact=True)).to_be_visible()
        expect(card.get_by_role('button', name='Accept', exact=True)).to_have_count(0)
        completed = insight(team, path, 'Completed', 9)

        page.set_viewport_size({'width': 1440, 'height': 900})
        href = page.get_by_role('link', name='Local API reference', exact=True).get_attribute('href')
        assert href == '/_simulator/docs/connect-decisions.html'
        page.goto(team.endpoint + href)
        page.get_by_text('ListInstances', exact=True).first.click()
        page.get_by_role('button', name='Test Request (get /_simulator/v1/connect-decisions/{region}/instances)', exact=True).click()
        with page.expect_response(lambda r: r.request.method == 'GET' and r.url == team.endpoint + INSTANCES) as sent:
            page.get_by_role('button', name=re.compile('^Send get request to ')).click()
        response = sent.value
        assert response.status == 200 and response.request.header_value('cookie')
        assert not response.request.header_value('x-simulator-token') and not response.request.header_value('authorization')
        assert response.json() == local(team)
        assert not errors, errors
        return completed


def run(team, peer):
    with started(team) as sdk, started(peer) as other:
        instance = sdk.create_instance(instanceName='plant-1')['instance']['instanceId']
        path = f'{INSTANCES}/{instance}/insights'
        item = path + '/' + SKU
        summary = {'instanceId': instance, 'instanceName': 'plant-1', 'hasDataset': False}
        dataset = {'instanceId': instance, 'namespace': 'default', 'name': 'stock_risks'}
        assert local(team)['instances'] == [summary]
        local(team, path, status=404)
        arn = sdk.create_data_lake_dataset(**dataset, schema=SCHEMA)['dataset']['arn']
        assert local(team)['instances'] == [dict(summary, hasDataset=True)]
        assert local(team, path)['insights'] == []
        send(sdk, instance, arn, [row(2), row(9, sku='sufficient')])
        initial = insight(team, path, 'NotStarted', 2)
        accept = action('Accept', initial)
        participant = team.control('POST', '/_simulator/v1/access', {'Principal': 'planner'})['AccessToken']
        for identity in ({'token': participant}, {'principal': 'planner'}):
            local(team, path, status=403, **identity)
            local(team, item, accept, 403, **identity)
        local(peer, path, status=401, token=team.token)
        local(peer, item, accept, 401, token=team.token)
        assert local(peer)['instances'] == [] and other.list_instances()['instances'] == []
        local(peer, path, status=404)
        local(peer, item, accept, 404)
        local(team, path.replace('us-east-1', 'us-west-2'), status=404)
        local(team, item, dict(accept, stock=9), 400)
        local(team, item, action('Complete', initial), 400)
        send(sdk, instance, arn, [row(9), {'sku': 'incomplete'}], status='FAILED')
        assert local(team, path)['insights'] == [initial]

        def update(stock):
            send(sdk, instance, arn, [row(stock)])

        completed = browser(team, path, initial, update)
        local(team, item, action('Accept', completed), 409)
        update(2)
        reopened = insight(team, path, 'NotStarted', 2)
        assert reopened['revision'] != initial['revision']
        local(team, item, accept, 409)
        pending = local(team, item, action('ActionTaken', reopened))
        assert pending == insight(team, path, 'PendingResolution', 2)

    with started(team) as sdk:
        assert pending == insight(team, path, 'PendingResolution', 2)
        send(sdk, instance, arn, [row(3)])
        insight(team, path, 'PendingResolution', 3)
        send(sdk, instance, arn, [row(3, target=10)])
        reset = insight(team, path, 'NotStarted', 3, 10)
        local(team, item, action('Accept', reset))
        send(sdk, instance, arn, [{'sku': SKU}], 'DELETE')
        assert local(team, path)['insights'] == []
        send(sdk, instance, arn, [row(3, target=10)])
        after_delete = insight(team, path, 'NotStarted', 3, 10)
        assert after_delete['revision'] != reset['revision']
        local(team, item, action('Accept', reset), 409)

        # The native lake permits APPEND duplicates and negative ints. Neither forms a valid local view.
        send(sdk, instance, arn, [row(3, target=10)], 'APPEND')
        local(team, path, status=409)
        send(sdk, instance, arn, [row(-1)])
        local(team, path, status=409)
        send(sdk, instance, arn, [row(2)])
        current = insight(team, path, 'NotStarted', 2)
        local(team, item, action('Accept', current))
        sdk.delete_data_lake_dataset(**dataset)
        local(team, path, status=404)
        assert local(team)['instances'] == [summary]
        arn = sdk.create_data_lake_dataset(**dataset, schema=SCHEMA)['dataset']['arn']
        send(sdk, instance, arn, [row(2)])
        fresh = insight(team, path, 'NotStarted', 2)
        assert fresh['revision'] != current['revision']
        local(team, item, action('Accept', current), 409)
        local(team, item, action('Accept', fresh))
        # The view must reject an oversized dataset, never display a misleading first page.
        send(sdk, instance, arn, [row(0, sku=f'part-{n}') for n in range(2, 101)])
        batch = local(team, path)['insights']
        assert len(batch) == 100 and {r['sku'] for r in batch} == {f'part-{n}' for n in range(1, 101)}
        send(sdk, instance, arn, [row(0, sku='part-101')])
        local(team, path, status=409)
        sdk.delete_instance(instanceId=instance)
        local(team, path, status=404)
        assert local(team)['instances'] == [] and sdk.list_instances()['instances'] == []
        refused('ResourceNotFoundException', lambda: sdk.get_data_lake_dataset(**dataset), 404)


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        run(Team(first), Team(second))
    print('Amazon Connect Decisions passed SDK ingestion, console and Scalar, stale actions, isolation, restart and cleanup.')
