"""Load an AWS Supply Chain data lake from Amazon S3 and events as a restricted author, and read it back.

Uses boto3, the console, the API reference, a second team, a revoked policy and a restart. The service-scripts
job of a manual CI run starts it; aws_catalog_fixtures.py (make e2e) calls every operation with the supplychain
fixture. Screenshots go to SIMULATOR_REPORTS/supplychain when it is set.
"""
import json
import os
from pathlib import Path
import sqlite3
import tempfile
import time

from botocore.config import Config
from playwright.sync_api import expect

from aws_catalog import Team, refused
from scalar_reference import Reference

S3 = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required')
SHOTS = os.environ.get('SIMULATOR_REPORTS') and Path(os.environ['SIMULATOR_REPORTS'], 'supplychain')
FIELDS = [{'name': 'id', 'type': 'STRING', 'isRequired': True}, {'name': 'qty', 'type': 'INT', 'isRequired': False}]
SCHEMA = {'name': 'Parts', 'fields': FIELDS, 'primaryKeys': [{'name': 'id'}]}


def policy(team, *extra):
    """The rights of the learner who loads the data lake; extra statements narrow them."""
    team.control('PUT', '/_simulator/v1/iam/principals/planner/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': 'scn:*', 'Resource': '*'},
        {'Effect': 'Allow', 'Action': 's3:ListBucket', 'Resource': ['arn:aws:s3:::erp-files', 'arn:aws:s3:::erp-missing']},
        {'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::erp-files/in/*'},
        {'Effect': 'Allow', 'Action': 's3:PutObject', 'Resource': 'arn:aws:s3:::erp-files/out/*'}, *extra]})


def end(role, at, **options):
    """The source or target of a flow: a dataset ARN, or bucket/prefix of Amazon S3."""
    if at.startswith('arn:'):
        return {role + 'Type': 'DATASET', 'dataset' + role.title(): {'datasetIdentifier': at, **({'options': options} if options else {})}}
    bucket, _, prefix = at.partition('/')
    return {role + 'Type': 'S3', 's3' + role.title(): {'bucketName': bucket, 'prefix': prefix, **({'options': options} if options else {})}}


def flow(source, target):
    return {'sources': [{'sourceName': 'input', **source}], 'transformation': {'transformationType': 'NONE'}, 'target': target}


def runs(sdk, instance, name, count):
    """The executions of a flow once there are as many as expected."""
    deadline = time.monotonic() + 20
    while len(found := sdk.list_data_integration_flow_executions(instanceId=instance, flowName=name)['flowExecutions']) < count:
        assert time.monotonic() < deadline, (name, found)
        time.sleep(0.2)
    assert len(found) == count, (name, found)
    return found


def rows(team, table):
    with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as database:
        return database.execute(f'SELECT count(*) FROM {table}').fetchone()[0]


def shot(page, name):
    if SHOTS:
        SHOTS.mkdir(parents=True, exist_ok=True)
        page.screenshot(path=SHOTS / (name + '.png'), full_page=True)


def browse(team, instance, parts):
    """The console creates an asc dataset and shows the lake; the reference sends an event."""
    with Reference(team) as reference:
        with reference.console('AWS Supply Chain') as page:
            expect(page.get_by_role('link', name='plant-1', exact=True)).to_be_visible()
            shot(page, 'instances')
            page.get_by_role('tab', name='Datasets', exact=True).click()
            page.get_by_role('button', name='Create dataset', exact=True).click()
            page.locator('#catalog-field-name').fill('product')
            page.get_by_role('button', name='Create', exact=True).click()
            page.get_by_role('link', name='product', exact=True).first.click()
            expect(page.get_by_text('product_group_id').first).to_be_visible()
            shot(page, 'dataset')
        for tab, text in (('Flows', 'load'), ('Executions', 'FAILED'), ('Events', 'scn.data.dataset'), ('Bill of materials import jobs', 'Bill of materials import job')):
            with reference.console('AWS Supply Chain') as page:
                page.get_by_role('tab', name=tab, exact=True).click()
                where = page if tab.startswith('Bill') else page.get_by_role('table')  # the hidden limits have these words too
                expect(where.get_by_text(text).first).to_be_visible()
                page.wait_for_load_state('networkidle')
                shot(page, tab.split()[0].lower())
                assert page.evaluate('document.documentElement.scrollWidth <= document.documentElement.clientWidth')
        sent = reference.rest('supplychain', 'SendDataIntegrationEvent', 'POST', '/api-data/data-integration/instance/{instanceId}/data-integration-events',
                              {'instanceId': instance}, {'eventType': 'scn.data.dataset', 'eventGroupId': 'reference', 'data': '{"id":"from-reference"}',
                                                         'datasetTarget': {'datasetIdentifier': parts, 'operationType': 'APPEND'}})
        assert sent['eventId']


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-supplychain-') as directory, tempfile.TemporaryDirectory(prefix='tcsim-supplychain-b-') as other:
        team, rival = Team(directory), Team(other)
        team.start()
        try:
            policy(team)
            planner = team.control('POST', '/_simulator/v1/access', {'Principal': 'planner'})['AccessToken']
            sdk, s3 = team.client('supplychain', planner), team.client('s3', config=S3)
            s3.create_bucket(Bucket='erp-files')
            put = lambda key, body: s3.put_object(Bucket='erp-files', Key=key, Body=body.encode())

            def exported(expected):
                """The flow from the dataset follows within about a second."""
                deadline = time.monotonic() + 20
                while (text := s3.get_object(Bucket='erp-files', Key='out/lake/export.csv')['Body'].read().decode()) != expected:
                    assert time.monotonic() < deadline, text
                    time.sleep(0.2)
            instance = sdk.create_instance(instanceName='plant-1')['instance']['instanceId']
            lake = f'arn:aws:scn:us-east-1:000000000000:instance/{instance}/namespaces/'
            sdk.create_data_lake_namespace(instanceId=instance, name='plant')
            parts = sdk.create_data_lake_dataset(instanceId=instance, namespace='plant', name='parts', schema=SCHEMA)['dataset']['arn']
            assert parts == lake + 'plant/datasets/parts', parts

            # A flow needs the caller's own rights on the files it names.
            refused('AccessDeniedException', lambda: sdk.create_data_integration_flow(instanceId=instance, name='foreign', **flow(end('source', 'other-files/in'), end('target', parts))), 403)
            refused('AccessDeniedException', lambda: sdk.create_data_integration_flow(instanceId=instance, name='foreign', **flow(end('source', parts), end('target', 'erp-files/elsewhere'))), 403)
            refused('ValidationException', lambda: sdk.create_data_integration_flow(instanceId=instance, name='foreign', **flow(end('source', 'erp-missing/in'), end('target', parts))), 400)
            refused('AccessDeniedException', lambda: sdk.create_bill_of_materials_import_job(instanceId=instance, s3uri='s3://erp-files/private/bom.csv'), 403)
            put('in/parts/0.csv', 'id,qty\nearly,1\n')
            sdk.create_data_integration_flow(instanceId=instance, name='load', **flow(end('source', 'erp-files/in/parts'), end('target', parts, dedupeRecords=True)))
            sdk.create_data_integration_flow(instanceId=instance, name='export', **flow(end('source', parts), end('target', 'erp-files/out/lake')))
            put('in/parts/1.csv', 'id,qty\na,1\na,2\n')
            first = runs(sdk, instance, 'load', 1)[0]
            assert first['status'] == 'SUCCEEDED' and first['sourceInfo']['s3Source'] == {'bucketName': 'erp-files', 'key': 'in/parts/1.csv'}, first
            runs(sdk, instance, 'export', 1)
            exported('id,qty\nearly,1\na,2\n')
            put('in/parts/2.csv', 'id,qty\nb,many\n')
            wrong = runs(sdk, instance, 'load', 2)[1]
            assert wrong['status'] == 'FAILED' and 'qty' in wrong['message'], wrong
            exported('id,qty\nearly,1\na,2\n')
            s3.delete_object(Bucket='erp-files', Key='in/parts/2.csv')

            # An event is stored whole or not at all, and once for one token.
            def event(data, **more):
                sent = sdk.send_data_integration_event(instanceId=instance, eventType='scn.data.dataset', eventGroupId='g', data=json.dumps(data),
                                                       datasetTarget={'datasetIdentifier': parts, 'operationType': 'UPSERT'}, **more)['eventId']
                return sent, sdk.get_data_integration_event(instanceId=instance, eventId=sent)['event']['datasetTargetDetails']['datasetLoadExecution']
            assert event([{'id': 'c'}, {'qty': 1}])[1]['status'] == 'FAILED'
            token = 'event-token-' + '0' * 30
            sent, load = event({'id': 'a', 'qty': 7}, clientToken=token)
            assert load == {'status': 'SUCCEEDED'}, load
            exported('id,qty\nearly,1\na,7\n')
            browse(team, instance, parts)
            exported('id,qty\nearly,1\na,7\nfrom-reference,\n')

            # The current policy of the author decides at every run.
            policy(team, {'Effect': 'Deny', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::erp-files/in/parts/3.csv'})
            put('in/parts/3.csv', 'id\nsecret\n')
            denied = runs(sdk, instance, 'load', 3)[2]
            assert denied['status'] == 'FAILED' and 's3:GetObject' in denied['message'], denied
            policy(team, {'Effect': 'Deny', 'Action': 'scn:DeleteDataLakeDataset', 'Resource': parts})
            refused('AccessDeniedException', lambda: sdk.delete_data_lake_dataset(instanceId=instance, namespace='plant', name='parts'), 403)

            # A restart keeps records, tokens and the place in Amazon S3.
            team.stop()
            team.start()
            planner = team.control('POST', '/_simulator/v1/access', {'Principal': 'planner'})['AccessToken']
            sdk, s3 = team.client('supplychain', planner), team.client('s3', config=S3)
            assert event({'id': 'a', 'qty': 7}, clientToken=token)[0] == sent
            time.sleep(2.5)
            assert len(runs(sdk, instance, 'load', 3)) == 3
            put('in/parts/4.csv', 'id,qty\nd,4\n')
            assert runs(sdk, instance, 'load', 4)[3]['status'] == 'SUCCEEDED'
            exported('id,qty\nfrom-reference,\nearly,1\na,2\nsecret,\nd,4\n')

            rival.start()
            try:
                assert rival.client('supplychain').list_instances()['instances'] == []
                refused('ResourceNotFoundException', lambda: rival.client('supplychain').get_data_lake_dataset(instanceId=instance, namespace='plant', name='parts'), 404)
            finally:
                rival.stop()

            # Deleting the namespace deletes the records, deleting the instance the rest.
            assert rows(team, 'aws_scn_records') > 0
            sdk.delete_data_lake_namespace(instanceId=instance, name='plant')
            assert rows(team, 'aws_scn_records') == 0
            sdk.delete_instance(instanceId=instance)
            refused('ResourceNotFoundException', lambda: sdk.get_instance(instanceId=instance), 404)
            with sqlite3.connect(f'file:{team.database}?mode=ro', uri=True) as database:
                left = database.execute("SELECT count(*) FROM aws_catalog_resources WHERE service='supplychain'").fetchone()[0]
            assert left == 0 and rows(team, 'aws_scn_flows') == 0, left
        finally:
            team.stop()
    print('Supply chain flows, events, the console and the reference agreed through a revoked policy, a restart and a second team.')


if __name__ == '__main__':
    main()
