"""Drive the Storage Gateway local appliance through the SDK, the Cloudscape console and a restart.

Run by hand against the built binary (it is not part of test/e2e/check.py or CI):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/storagegateway_appliance.py
"""
import os
import re
import tempfile
import urllib.error
import urllib.parse
import urllib.request
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from aws_catalog import Team

GIB = 1024 ** 3


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def activation_key(team, region='us-east-1'):
    """GET the appliance endpoint like a gateway VM and read activationKey from the redirect."""
    opener = urllib.request.build_opener(NoRedirect)
    request = urllib.request.Request(team.endpoint + '/_simulator/v1/storagegateway/activation?activationRegion=' + region,
                                     headers={'X-Simulator-Token': team.token})
    try:
        opener.open(request, timeout=5)
    except urllib.error.HTTPError as redirect:
        assert redirect.code == 302, redirect.code
        location = redirect.headers['Location']
        return urllib.parse.parse_qs(urllib.parse.urlsplit(location).query)['activationKey'][0]
    raise AssertionError('the appliance did not redirect')


def refused(call, code, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == 'InvalidGatewayRequestException', error.response
        assert error.response.get('error', {}).get('errorCode', code) == code or code in str(error.response), error.response
        return error
    raise AssertionError('call was not refused')


def fixture_values(team):
    """Activation keys for the catalog fixture, issued by the running team's appliance."""
    return {f'activation_key_{i}': activation_key(team) for i in (1, 2, 3)}


def main():
    from playwright.sync_api import expect, sync_playwright
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('storagegateway')
            key = activation_key(team)
            vtl = sdk.activate_gateway(ActivationKey=key, GatewayName='tape-gw', GatewayTimezone='GMT+9:00', GatewayRegion='us-east-1',
                                       GatewayType='VTL', Tags=[{'Key': 'team', 'Value': 'a'}])['GatewayARN']
            refused(sdk.activate_gateway, 'ActivationKeyNotFound', ActivationKey=key, GatewayName='again', GatewayTimezone='GMT', GatewayRegion='us-east-1')
            info = sdk.describe_gateway_information(GatewayARN=vtl)
            assert info['GatewayState'] == 'RUNNING' and info['GatewayType'] == 'VTL' and info['GatewayNetworkInterfaces'] == [{'Ipv4Address': '127.0.0.1'}], info
            disks = sdk.list_local_disks(GatewayARN=vtl)['Disks']
            assert len(disks) == 2 and all(d['DiskSizeInBytes'] == 150 * GIB for d in disks), disks
            refused(sdk.create_tape_with_barcode, 'NoDisksAvailable', GatewayARN=vtl, TapeSizeInBytes=100 * GIB, TapeBarcode='E2E001')
            sdk.add_cache(GatewayARN=vtl, DiskIds=[disks[0]['DiskId']])
            tape = sdk.create_tape_with_barcode(GatewayARN=vtl, TapeSizeInBytes=100 * GIB, TapeBarcode='E2E001')['TapeARN']
            batch = sdk.create_tapes(GatewayARN=vtl, TapeSizeInBytes=200 * GIB, ClientToken='e2e-token', NumTapesToCreate=2, TapeBarcodePrefix='E')['TapeARNs']
            assert sdk.create_tapes(GatewayARN=vtl, TapeSizeInBytes=200 * GIB, ClientToken='e2e-token', NumTapesToCreate=2, TapeBarcodePrefix='E')['TapeARNs'] == batch
            tapes = sdk.describe_tapes(GatewayARN=vtl, Limit=2)
            assert len(tapes['Tapes']) == 2 and 'Marker' in tapes and tapes['Tapes'][0]['TapeCreatedDate'].year == tapes['Tapes'][0]['TapeCreatedDate'].year
            rest = sdk.describe_tapes(GatewayARN=vtl, Limit=2, Marker=tapes['Marker'])
            assert len(rest['Tapes']) == 1 and 'Marker' not in rest
            sdk.delete_tape(GatewayARN=vtl, TapeARN=tape)
            refused(sdk.create_tape_with_barcode, 'InvalidParameters', GatewayARN=vtl, TapeSizeInBytes=100 * GIB, TapeBarcode='E2E001')

            cached = sdk.activate_gateway(ActivationKey=activation_key(team), GatewayName='volume-gw', GatewayTimezone='GMT', GatewayRegion='us-east-1', GatewayType='CACHED')['GatewayARN']
            sdk.add_cache(GatewayARN=cached, DiskIds=[d['DiskId'] for d in sdk.list_local_disks(GatewayARN=cached)['Disks']])
            volume = sdk.create_cached_iscsi_volume(GatewayARN=cached, VolumeSizeInBytes=10 * GIB, TargetName='data', NetworkInterfaceId='127.0.0.1', ClientToken='e2e-volume')
            assert volume['TargetARN'] == cached + '/target/iqn.1997-05.com.amazon:data', volume
            [described] = sdk.describe_cached_iscsi_volumes(VolumeARNs=[volume['VolumeARN']])['CachediSCSIVolumes']
            assert described['VolumeStatus'] == 'AVAILABLE' and described['VolumeSizeInBytes'] == 10 * GIB, described

            files = sdk.activate_gateway(ActivationKey=activation_key(team), GatewayName='file-gw', GatewayTimezone='GMT', GatewayRegion='us-east-1', GatewayType='FILE_S3')['GatewayARN']
            share = sdk.create_nfs_file_share(GatewayARN=files, ClientToken='e2e-share', Role='arn:aws:iam::000000000000:role/gateway', LocationARN='arn:aws:s3:::e2e-bucket')['FileShareARN']
            [nfs] = sdk.describe_nfs_file_shares(FileShareARNList=[share])['NFSFileShareInfoList']
            assert re.fullmatch('/e2e-bucket-[0-9a-f]{32}', nfs['Path']) and nfs['NFSFileShareDefaults']['FileMode'] == '0666' and nfs['FileShareStatus'] == 'AVAILABLE', nfs
            refused(sdk.shutdown_gateway, 'NotSupported', GatewayARN=files)

            sdk.shutdown_gateway(GatewayARN=vtl)
            refused(sdk.list_local_disks, 'GatewayNotConnected', GatewayARN=vtl)
            # Another Region sees nothing.
            other = team.client('storagegateway', region='ap-northeast-1')
            assert other.list_gateways()['Gateways'] == [] and other.list_tapes()['TapeInfos'] == []
            refused(other.describe_gateway_information, 'GatewayNotFound', GatewayARN=vtl)

            # A participant allowed only to list cannot shut down or read a gateway.
            team.control('PUT', '/_simulator/v1/iam/principals/viewer/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'storagegateway:ListGateways', 'Resource': '*'}]})
            viewer = team.client('storagegateway', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'viewer'})['AccessToken'])
            assert len(viewer.list_gateways()['Gateways']) == 3
            try:
                viewer.start_gateway(GatewayARN=vtl)
                raise AssertionError('a denied start succeeded')
            except ClientError as error:
                assert error.response['Error']['Code'] == 'AccessDeniedException' and error.response['ResponseMetadata']['HTTPStatusCode'] == 403

            team.stop()
            team.start()
            sdk = team.client('storagegateway')
            assert sdk.describe_gateway_information(GatewayARN=vtl)['GatewayState'] == 'SHUTDOWN'
            sdk.start_gateway(GatewayARN=vtl)
            assert len(sdk.describe_tapes(GatewayARN=vtl)['Tapes']) == 2
            assert sdk.list_tags_for_resource(ResourceARN=vtl)['Tags'] == [{'Key': 'team', 'Value': 'a'}]
            assert [v['VolumeARN'] for v in sdk.list_volumes(GatewayARN=cached)['VolumeInfos']] == [volume['VolumeARN']]
            assert [s['FileShareARN'] for s in sdk.list_file_shares()['FileShareInfoList']] == [share]

            with pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                for viewport in ({'width': 1440, 'height': 960}, {'width': 390, 'height': 844}):
                    ctx = browser.new_context(service_workers='block', viewport=viewport)
                    outside, errors = [], []

                    def guard(route):
                        parts = urlsplit(route.request.url)
                        if parts.scheme == 'http' and parts.netloc == urlsplit(team.endpoint).netloc:
                            route.continue_()
                        else:
                            outside.append(parts.hostname)
                            route.abort()
                    ctx.route('**/*', guard)
                    assert ctx.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
                    page = ctx.new_page()
                    page.on('pageerror', lambda error: errors.append(str(error)))
                    page.goto(team.endpoint + '/_simulator/console/#/catalog')
                    page.get_by_role('button', name=re.compile('^Catalog service')).click()
                    page.get_by_role('option', name=re.compile('^AWS Storage Gateway')).click()
                    expect(page.get_by_text('tape-gw', exact=True)).to_be_visible()
                    expect(page.get_by_text('file-gw', exact=True)).to_be_visible()
                    if viewport['width'] == 1440:
                        page.get_by_role('button', name='Get activation key', exact=True).click()
                        expect(page.get_by_label('Activation key')).to_have_value(re.compile(r'^[A-Z0-9]{5}(-[A-Z0-9]{5}){4}$'))
                        page.get_by_label('Gateway name').fill('console-gw')
                        page.get_by_role('button', name='Activate gateway', exact=True).click()
                        expect(page.get_by_text('console-gw', exact=True)).to_be_visible()
                        page.get_by_role('row', name=re.compile('tape-gw')).get_by_role('radio').check()
                        expect(page.get_by_text('E2E001', exact=True)).to_have_count(0)
                        expect(page.get_by_role('heading', name=re.compile('^Tapes'))).to_be_visible()
                        page.get_by_label('Barcode').fill('CONSOLE1')
                        page.get_by_role('button', name='Create tape', exact=True).click()
                        expect(page.get_by_text('CONSOLE1', exact=True)).to_be_visible()
                        page.screenshot(path=os.path.join(directory, 'storagegateway.png'), full_page=True)
                    assert not outside and not errors, (outside, errors)
                    ctx.close()
            assert any(g['GatewayName'] == 'console-gw' for g in sdk.list_gateways()['Gateways'])
            assert any(t['TapeBarcode'] == 'CONSOLE1' for t in sdk.describe_tapes(GatewayARN=vtl)['Tapes'])

            for arn in [g['GatewayARN'] for g in sdk.list_gateways()['Gateways']]:
                sdk.delete_gateway(GatewayARN=arn)
            assert sdk.list_gateways()['Gateways'] == [] and sdk.list_tapes()['TapeInfos'] == [] and sdk.list_volumes()['VolumeInfos'] == []
            print('storagegateway appliance e2e: ok')
        finally:
            if team.process:
                team.stop()


if __name__ == '__main__':
    main()
