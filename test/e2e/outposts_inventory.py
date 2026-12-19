"""Drive the Outposts site and Outpost inventory with boto3 across a restart.

Run by hand against dist/tenkacloud-simulator (it is not a CI step; the
aws_catalog_fixtures.py sweep runs the shorter outposts fixture). Nothing here
orders or installs hardware: the simulator stores sites, addresses, rack
properties and Outposts only.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team, call, refused

ADDRESS = {'ContactName': 'Ops', 'ContactPhoneNumber': '+81 3 0000 0000', 'AddressLine1': '1-1 Example',
           'City': 'Tokyo', 'StateOrRegion': 'Tokyo', 'PostalCode': '100-0001', 'CountryCode': 'JP'}


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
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
            team.stop()
            team.start()
            sdk = team.client('outposts')
            got = call(sdk, 'get_site', SiteId=site['SiteId'])['Site']
            assert got['RackPhysicalProperties'] == {'PowerPhase': 'SINGLE_PHASE', 'UplinkGbps': 'UPLINK_100G'}, got
            assert call(sdk, 'get_site_address', SiteId=site['SiteId'], AddressType='SHIPPING_ADDRESS')['Address']['City'] == 'Osaka'
            assert call(sdk, 'list_outposts')['Outposts'][0]['OutpostId'] == outpost['OutpostId']
            refused('NotFoundException', lambda: team.client('outposts', region='ap-northeast-1').get_site(SiteId=site['SiteId']), 404)
            call(sdk, 'delete_outpost', OutpostId=outpost['OutpostId'])
            for identifier in sites:
                call(sdk, 'delete_site', SiteId=identifier)
            assert call(sdk, 'list_sites')['Sites'] == []
            print('outposts inventory ok')
        finally:
            if team.process:
                team.stop()


if __name__ == '__main__':
    main()
