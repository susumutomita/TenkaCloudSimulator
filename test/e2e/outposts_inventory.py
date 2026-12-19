"""Drive the Outposts site and Outpost inventory with boto3 across a restart.

Run by hand against dist/tenkacloud-simulator (it is not a CI step; the
aws_catalog_fixtures.py sweep runs the shorter outposts fixture). Nothing here
orders or installs hardware: the simulator stores sites, addresses, rack
properties and Outposts only, and the asset inventory of every Outpost is
empty. The run also covers a participant with a narrowed policy, a second
team with its own process, database and token, and a client that disconnects
in the middle of a request body.
"""
import json
import socket
import tempfile
import urllib.error
import urllib.request

from botocore.auth import SigV4Auth
from botocore.awsrequest import AWSRequest
from botocore.credentials import Credentials
from aws_catalog import Team, call, refused

ADDRESS = {'ContactName': 'Ops', 'ContactPhoneNumber': '+81 3 0000 0000', 'AddressLine1': '1-1 Example',
           'City': 'Tokyo', 'StateOrRegion': 'Tokyo', 'PostalCode': '100-0001', 'CountryCode': 'JP'}


def inventory(sdk, outpost):
    """The asset and asset-instance lists of an Outpost, through the SDK paginators."""
    assets = [item for page in sdk.get_paginator('list_assets').paginate(OutpostIdentifier=outpost) for item in page['Assets']]
    instances = [item for page in sdk.get_paginator('list_asset_instances').paginate(OutpostIdentifier=outpost) for item in page['AssetInstances']]
    return assets, instances


def disconnect_mid_body(team):
    """Send a signed CreateSite whose body stops short, then close the socket."""
    body = json.dumps({'Name': 'never stored'}).encode()
    request = AWSRequest(method='POST', url=team.endpoint + '/sites', data=body,
                         headers={'Content-Type': 'application/json', 'X-Simulator-Token': team.token})
    SigV4Auth(Credentials('TCSIMCATALOG', 'dummy-local-only'), 'outposts', 'us-east-1').add_auth(request)
    prepared = request.prepare()
    head = f'POST /sites HTTP/1.1\r\nHost: 127.0.0.1:{team.port}\r\n'
    head += ''.join(f'{name}: {value}\r\n' for name, value in prepared.headers.items())
    with socket.create_connection(('127.0.0.1', team.port), timeout=5) as connection:
        connection.sendall(head.encode() + b'\r\n' + body[:5])


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other_directory:
        team = Team(directory)
        other = Team(other_directory)
        team.start()
        other.start()
        try:
            sdk = team.client('outposts')
            site = call(sdk, 'create_site', Name='Tokyo lab', OperatingAddress=ADDRESS,
                        RackPhysicalProperties={'PowerPhase': 'SINGLE_PHASE'})['Site']
            assert site['OperatingAddressCity'] == 'Tokyo' and site['OperatingAddressCountryCode'] == 'JP'
            sites = [site['SiteId']]
            for index in range(2):
                sites.append(call(sdk, 'create_site', Name=f'site {index}')['Site']['SiteId'])
            outpost = call(sdk, 'create_outpost', Name='rack one', SiteId=site['SiteArn'], AvailabilityZoneId='use1-az1')['Outpost']
            assert outpost['SiteArn'] == site['SiteArn'] and 'LifeCycleStatus' not in outpost
            refused('NotFoundException', lambda: sdk.create_outpost(Name='orphan', SiteId='os-00000000000000000'), 404)
            refused('ConflictException', lambda: sdk.delete_site(SiteId=site['SiteId']), 409)
            call(sdk, 'update_site_address', SiteId=site['SiteId'], AddressType='SHIPPING_ADDRESS', Address={**ADDRESS, 'City': 'Osaka'})
            call(sdk, 'update_site_rack_physical_properties', SiteId=site['SiteId'], UplinkGbps='UPLINK_100G')
            # Page through every site two at a time; the SDK paginator follows NextToken.
            names = []
            for page in sdk.get_paginator('list_sites').paginate(PaginationConfig={'PageSize': 2}):
                names += [item['Name'] for item in page['Sites']]
            assert names == ['Tokyo lab', 'site 0', 'site 1'], names
            call(sdk, 'list_outposts', AvailabilityZoneIdFilter=['use1-az1'])

            # The inventory of a stored Outpost is computed from stored state: no hardware is installed.
            assert inventory(sdk, outpost['OutpostId']) == ([], []), inventory(sdk, outpost['OutpostId'])
            assert call(sdk, 'list_assets', OutpostIdentifier=outpost['OutpostArn'], StatusFilter=['ACTIVE'], MaxResults=5)['Assets'] == []
            refused('NotFoundException', lambda: sdk.list_assets(OutpostIdentifier='op-00000000000000000'), 404)
            refused('ValidationException', lambda: sdk.list_assets(OutpostIdentifier=outpost['OutpostId'], NextToken='1##abc'), 400)
            refused('NotFoundException', lambda: team.client('outposts', region='ap-northeast-1').list_asset_instances(
                OutpostIdentifier=outpost['OutpostId']), 404)
            # Catalog items, orders and capacity tasks stay refused.
            refused('UnknownOperationException', lambda: sdk.list_catalog_items(), 501)
            refused('UnknownOperationException', lambda: sdk.list_orders(), 501)
            refused('UnknownOperationException', lambda: sdk.list_capacity_tasks(), 501)

            # A participant may read the assets of this Outpost only; an explicit deny wins.
            policy = {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'outposts:ListAssets', 'Resource': outpost['OutpostArn']}]}
            team.control('PUT', '/_simulator/v1/iam/principals/rack-reader/policy', policy)
            reader = team.client('outposts', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'rack-reader'})['AccessToken'])
            assert reader.list_assets(OutpostIdentifier=outpost['OutpostId'])['Assets'] == []
            refused('AccessDeniedException', lambda: reader.list_asset_instances(OutpostIdentifier=outpost['OutpostId']), 403)
            refused('AccessDeniedException', lambda: reader.list_assets(OutpostIdentifier='op-00000000000000000'), 403)
            refused('AccessDeniedException', lambda: reader.list_sites(), 403)
            policy['Statement'].append({'Effect': 'Deny', 'Action': 'outposts:ListAssets', 'Resource': '*'})
            team.control('PUT', '/_simulator/v1/iam/principals/rack-reader/policy', policy)
            refused('AccessDeniedException', lambda: reader.list_assets(OutpostIdentifier=outpost['OutpostId']), 403)

            # The second team has its own process, database and token authority.
            other_sdk = other.client('outposts')
            assert call(other_sdk, 'list_sites')['Sites'] == [] and call(other_sdk, 'list_outposts')['Outposts'] == []
            refused('NotFoundException', lambda: other_sdk.list_assets(OutpostIdentifier=outpost['OutpostId']), 404)
            try:
                urllib.request.urlopen(urllib.request.Request(other.endpoint + '/_simulator/health',
                                                              headers={'X-Simulator-Token': team.token}), timeout=5)
            except urllib.error.HTTPError as error:
                assert error.code == 401, error.code
            else:
                raise AssertionError('a token crossed team authorities')
            other.stop()

            # A client that disconnects in the middle of a body stores nothing, and the process keeps answering.
            count = len(call(sdk, 'list_sites')['Sites'])
            disconnect_mid_body(team)
            assert len(call(sdk, 'list_sites')['Sites']) == count
            team.stop()
            team.start()
            sdk = team.client('outposts')
            got = call(sdk, 'get_site', SiteId=site['SiteId'])['Site']
            assert got['RackPhysicalProperties'] == {'PowerPhase': 'SINGLE_PHASE', 'UplinkGbps': 'UPLINK_100G'}, got
            assert call(sdk, 'get_site_address', SiteId=site['SiteId'], AddressType='SHIPPING_ADDRESS')['Address']['City'] == 'Osaka'
            assert call(sdk, 'list_outposts')['Outposts'][0]['OutpostId'] == outpost['OutpostId']
            assert inventory(sdk, outpost['OutpostId']) == ([], [])
            refused('NotFoundException', lambda: team.client('outposts', region='ap-northeast-1').get_site(SiteId=site['SiteId']), 404)
            call(sdk, 'delete_outpost', OutpostId=outpost['OutpostId'])
            refused('NotFoundException', lambda: sdk.list_assets(OutpostIdentifier=outpost['OutpostId']), 404)
            for identifier in sites:
                call(sdk, 'delete_site', SiteId=identifier)
            assert call(sdk, 'list_sites')['Sites'] == []
            print('outposts inventory ok')
        finally:
            for running in (team, other):
                if running.process:
                    running.stop()


if __name__ == '__main__':
    main()
