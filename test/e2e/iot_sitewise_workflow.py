"""Drive the AWS IoT SiteWise asset workflow through the real binary with boto3.

Asset models with a hierarchy, a parent and a child asset, an association,
ingestion with timestamp validation, current and historical queries with
pagination, a restart, and the deletion order are exercised. No AWS account,
credentials or network is used. No CI step runs this script; it is run by hand.
"""
import tempfile
import time

from botocore.config import Config
from aws_catalog import Team, refused


def client(team):
    # The official api. and data. host prefixes cannot address the loopback endpoint.
    return team.client('iotsitewise', config=Config(inject_host_prefix=False))


def wait_active(read, limit=15):
    expires = time.monotonic() + limit
    while read() != 'ACTIVE':
        assert time.monotonic() < expires, 'resource did not become ACTIVE'
        time.sleep(0.25)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sw = client(team)
            pump = sw.create_asset_model(assetModelName='Pump', assetModelProperties=[
                {'name': 'flow', 'dataType': 'DOUBLE', 'unit': 'L/min', 'type': {'measurement': {}}},
                {'name': 'serial', 'dataType': 'STRING', 'type': {'attribute': {'defaultValue': 'P-0'}}}])['assetModelId']
            refused('ConflictingOperationException', lambda: sw.create_asset(assetName='early', assetModelId=pump))
            wait_active(lambda: sw.describe_asset_model(assetModelId=pump)['assetModelStatus']['state'])
            station = sw.create_asset_model(assetModelName='Station', assetModelHierarchies=[{'name': 'pumps', 'childAssetModelId': pump}])['assetModelId']
            wait_active(lambda: sw.describe_asset_model(assetModelId=station)['assetModelStatus']['state'])
            model = sw.describe_asset_model(assetModelId=pump)
            flow = next(p['id'] for p in model['assetModelProperties'] if p['name'] == 'flow')
            hierarchy = sw.describe_asset_model(assetModelId=station)['assetModelHierarchies'][0]['id']
            parent = sw.create_asset(assetName='Station 1', assetModelId=station)['assetId']
            child = sw.create_asset(assetName='Pump 1', assetModelId=pump, tags={'line': 'a'})['assetId']
            for asset in (parent, child):
                wait_active(lambda: sw.describe_asset(assetId=asset)['assetStatus']['state'])
            sw.associate_assets(assetId=parent, hierarchyId=hierarchy, childAssetId=child)
            refused('ResourceAlreadyExistsException', lambda: sw.associate_assets(assetId=parent, hierarchyId=hierarchy, childAssetId=child))
            assert [a['id'] for a in sw.list_associated_assets(assetId=child, traversalDirection='PARENT')['assetSummaries']] == [parent]

            now = int(time.time())
            values = [{'value': {'doubleValue': 10.0 + i}, 'timestamp': {'timeInSeconds': now - 300 + i * 60}} for i in range(5)]
            stale = {'value': {'doubleValue': 1.0}, 'timestamp': {'timeInSeconds': now - 8 * 24 * 3600}}
            future = {'value': {'doubleValue': 1.0}, 'timestamp': {'timeInSeconds': now + 3600}}
            errors = sw.batch_put_asset_property_value(entries=[
                {'entryId': 'good', 'assetId': child, 'propertyId': flow, 'propertyValues': values},
                {'entryId': 'bad', 'assetId': child, 'propertyId': flow, 'propertyValues': [stale, future]},
                {'entryId': 'type', 'assetId': child, 'propertyId': flow, 'propertyValues': [{'value': {'stringValue': 'x'}, 'timestamp': {'timeInSeconds': now - 10}}]}])['errorEntries']
            codes = {e['entryId']: sorted({x['errorCode'] for x in e['errors']}) for e in errors}
            assert codes == {'bad': ['TimestampOutOfRangeException'], 'type': ['InvalidRequestException']}, codes
            latest = sw.get_asset_property_value(assetId=child, propertyId=flow)['propertyValue']
            assert latest['value']['doubleValue'] == 14.0 and latest['quality'] == 'GOOD', latest

            team.stop()
            team.start()
            sw = client(team)
            pages, token = [], None
            while True:
                kwargs = {'assetId': child, 'propertyId': flow, 'maxResults': 2, 'timeOrdering': 'DESCENDING'}
                if token:
                    kwargs['nextToken'] = token
                page = sw.get_asset_property_value_history(**kwargs)
                pages.append([v['value']['doubleValue'] for v in page['assetPropertyValueHistory']])
                token = page.get('nextToken')
                if not token:
                    break
            assert pages == [[14.0, 13.0], [12.0, 11.0], [10.0]], pages
            assert sw.list_tags_for_resource(resourceArn=sw.describe_asset(assetId=child)['assetArn'])['tags'] == {'line': 'a'}

            refused('ConflictingOperationException', lambda: sw.delete_asset(assetId=child))
            refused('ConflictingOperationException', lambda: sw.delete_asset_model(assetModelId=pump))
            sw.disassociate_assets(assetId=parent, hierarchyId=hierarchy, childAssetId=child)
            assert sw.delete_asset(assetId=child)['assetStatus']['state'] == 'DELETING'
            refused('ResourceNotFoundException', lambda: sw.get_asset_property_value(assetId=child, propertyId=flow))
            sw.delete_asset(assetId=parent)
            sw.delete_asset_model(assetModelId=station)
            sw.delete_asset_model(assetModelId=pump)
            assert sw.list_asset_models()['assetModelSummaries'] == []
        finally:
            if team.process is not None:
                team.stop()
    print('SiteWise models, assets, association, ingestion with timestamp checks, queries, restart, paging and cleanup passed.')


if __name__ == '__main__':
    main()
