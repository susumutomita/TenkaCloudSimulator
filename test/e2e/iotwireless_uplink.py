"""Drive AWS IoT Wireless against the built simulator: provision a destination,
profiles, a gateway and a LoRaWAN device with boto3, route the documented test
uplink from the Cloudscape console and from the SDK, restart, and clean up."""
import os
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team, refused


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('iotwireless')
            sdk.create_destination(Name='uplinks', ExpressionType='RuleName', Expression='ProcessUplinks',
                                   RoleArn='arn:aws:iam::000000000000:role/iotwireless-destination')
            profile = sdk.create_device_profile(Name='class-a', LoRaWAN={'MacVersion': '1.0.3', 'RfRegion': 'US915', 'SupportsJoin': True})['Id']
            service = sdk.create_service_profile(Name='default', LoRaWAN={'AddGwMetadata': True})['Id']
            gateway = sdk.create_wireless_gateway(Name='roof', LoRaWAN={'GatewayEui': 'a1-b2-c3-d4-e5-f6-07-08', 'RfRegion': 'US915'})['Id']
            refused('ConflictException', lambda: sdk.create_wireless_gateway(LoRaWAN={'GatewayEui': 'A1B2C3D4E5F60708'}), 409)
            assert sdk.get_wireless_gateway_statistics(WirelessGatewayId=gateway)['ConnectionStatus'] == 'Disconnected'
            device = sdk.create_wireless_device(Type='LoRaWAN', Name='sensor', DestinationName='uplinks',
                                                LoRaWAN={'DevEui': '0011223344556677', 'DeviceProfileId': profile, 'ServiceProfileId': service})['Id']
            refused('ResourceNotFoundException', lambda: sdk.create_wireless_device(Type='LoRaWAN', DestinationName='missing'), 404)
            refused('ConflictException', lambda: sdk.delete_destination(Name='uplinks'), 409)
            assert 'LastUplinkReceivedAt' not in sdk.get_wireless_device_statistics(WirelessDeviceId=device)
            with pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
                ctx = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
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
                page.get_by_role('option', name=re.compile('^AWS IoT Wireless')).click()
                page.get_by_role('tab', name=re.compile('wireless device', re.I)).click()
                expect(page.get_by_text(device, exact=True)).to_be_visible()
                page.get_by_role('radio', name=device).check()
                page.get_by_role('button', name='Send test uplink', exact=True).click()
                expect(page.get_by_text(re.compile('routed to destination uplinks'))).to_be_visible()
                stats = sdk.get_wireless_device_statistics(WirelessDeviceId=device)
                assert stats['LastUplinkReceivedAt'] and stats['LoRaWAN']['DevEui'] == '0011223344556677', stats
                expect(page.get_by_text(stats['LastUplinkReceivedAt'], exact=True).first).to_be_visible()
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                reference = ctx.new_page()
                reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=iotwireless')
                reference.get_by_text('ListWirelessGateways', exact=True).first.click()
                reference.get_by_role('button', name='Test Request (get /wireless-gateways)', exact=True).click()
                with reference.expect_response(lambda r: urlsplit(r.url).path == '/wireless-gateways' and r.request.method == 'GET') as response:
                    reference.get_by_role('button', name=re.compile('^Send get request to ')).click()
                sent = response.value
                assert sent.status == 200 and sent.request.header_value('x-simulator-service') == 'iotwireless', (sent.status, sent.text())
                assert [g['Id'] for g in sent.json()['WirelessGatewayList']] == [gateway], sent.json()
                assert not outside and not errors, (outside, errors)
                ctx.close()
            result = sdk.test_wireless_device(Id=device)['Result']
            assert 'routed to destination uplinks (RuleName ProcessUplinks)' in result and 'Nothing was delivered: ' in result, result
            last = sdk.get_wireless_device_statistics(WirelessDeviceId=device)['LastUplinkReceivedAt']
            team.stop()
            team.start()
            sdk = team.client('iotwireless')
            assert sdk.get_wireless_device_statistics(WirelessDeviceId=device)['LastUplinkReceivedAt'] == last
            [listed] = sdk.list_wireless_devices(DestinationName='uplinks')['WirelessDeviceList']
            assert listed['Id'] == device and listed['LastUplinkReceivedAt'] == last, listed
            assert sdk.get_wireless_device(Identifier='0011223344556677', IdentifierType='DevEui')['Name'] == 'sensor'
            refused('UnknownOperationException', lambda: sdk.send_data_to_wireless_device(Id=device, TransmitMode=0, PayloadData='SGVsbG8='), 501)
            sdk.delete_wireless_device(Id=device)
            sdk.delete_wireless_gateway(Id=gateway)
            sdk.delete_destination(Name='uplinks')
            sdk.delete_device_profile(Id=profile)
            sdk.delete_service_profile(Id=service)
            assert not sdk.list_wireless_devices()['WirelessDeviceList'] and not sdk.list_wireless_gateways()['WirelessGatewayList']
            assert not sdk.list_destinations()['DestinationList']
        finally:
            team.stop()
    print('IoT Wireless provisioning, console and SDK test uplinks, Scalar Send, restart readback, refusals and cleanup passed.')


if __name__ == '__main__':
    main()
