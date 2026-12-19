"""AWS IoT FleetWise campaigns through the real binary, the pinned boto3 and Cloudscape.

One team process serves a signal catalog, an active model and decoder
manifest pair, a vehicle with its AWS IoT thing in a fleet, and a campaign
that the console approves, suspends and resumes across a restart. Every
console move is read back with the SDK. No AWS account, credentials or network.
"""
import re
from contextlib import ExitStack
from urllib.parse import urlsplit

from playwright.sync_api import expect

from aws_catalog import refused

CAN = {'isBigEndian': False, 'isSigned': False, 'startBit': 0, 'offset': 0, 'factor': 1, 'length': 8}


def setup(fw):
    catalog = fw.create_signal_catalog(name='signals', nodes=[
        {'branch': {'fullyQualifiedName': 'Vehicle'}},
        {'sensor': {'fullyQualifiedName': 'Vehicle.Speed', 'dataType': 'DOUBLE', 'unit': 'km/h'}}])['arn']
    model = fw.create_model_manifest(name='sedan', signalCatalogArn=catalog, nodes=['Vehicle.Speed'])['arn']
    fw.update_model_manifest(name='sedan', status='ACTIVE')
    decoder = fw.create_decoder_manifest(name='sedan-can', modelManifestArn=model,
        networkInterfaces=[{'interfaceId': 'can0', 'type': 'CAN_INTERFACE', 'canInterface': {'name': 'can0'}}],
        signalDecoders=[{'fullyQualifiedName': 'Vehicle.Speed', 'type': 'CAN_SIGNAL', 'interfaceId': 'can0',
                         'canSignal': {'messageId': 256, **CAN}}])['arn']
    fw.update_decoder_manifest(name='sedan-can', status='ACTIVE')
    assert fw.get_decoder_manifest(name='sedan-can')['status'] == 'ACTIVE'
    fw.create_vehicle(vehicleName='car-1', modelManifestArn=model, decoderManifestArn=decoder)
    fleet = fw.create_fleet(fleetId='fleet-a', signalCatalogArn=catalog)['arn']
    fw.associate_vehicle_fleet(vehicleName='car-1', fleetId='fleet-a')
    fw.create_campaign(name='speeding', signalCatalogArn=catalog, targetArn=fleet,
                       collectionScheme={'timeBasedCollectionScheme': {'periodMs': 10000}},
                       signalsToCollect=[{'name': 'Vehicle.Speed'}],
                       dataDestinationConfigs=[{'s3Config': {'bucketArn': 'arn:aws:s3:::fleet-telemetry'}}])
    # A signal outside the catalog is refused, so collection stays bound to known signals.
    refused('ValidationException', lambda: fw.create_campaign(name='other', signalCatalogArn=catalog, targetArn=fleet,
            collectionScheme={'timeBasedCollectionScheme': {'periodMs': 10000}}, signalsToCollect=[{'name': 'Vehicle.Gone'}],
            dataDestinationConfigs=[{'s3Config': {'bucketArn': 'arn:aws:s3:::fleet-telemetry'}}]), 400)
    return catalog


def status(fw):
    return fw.get_campaign(name='speeding')['status'], fw.get_vehicle_status(vehicleName='car-1')['campaigns'][0]['status']


def open_campaign(browser, team, clean):
    context = clean.enter_context(browser.new_context(service_workers='block'))
    origin = urlsplit(team.endpoint)
    context.route('**/*', lambda route: route.continue_() if urlsplit(route.request.url)[:2] == origin[:2] else route.abort())
    assert context.request.post(team.endpoint + '/_simulator/login', form={'token': team.token}, max_redirects=0).status == 303
    page = context.new_page()
    page.goto(team.endpoint + '/_simulator/console/')
    page.get_by_role('button', name='Services', exact=True).click()
    page.get_by_role('menuitem', name='Service catalog', exact=True).click()
    page.get_by_role('button', name=re.compile('^Catalog service')).click()
    page.get_by_role('option', name=re.compile('^AWS IoT FleetWise [0-9]')).click()
    page.get_by_role('tab', name='Campaigns', exact=True).click()
    page.get_by_role('link', name='speeding', exact=True).click()
    panel = page.locator('div').filter(has=page.get_by_role('heading', name='Campaign state', exact=True)).filter(has_text='Signals to collect').last
    return context, page, panel


def move(page, panel, label, expected):
    panel.get_by_role('button', name=label, exact=True).click()
    expect(page.get_by_text('The campaign is now ' + expected, exact=True)).to_be_visible()
    expect(panel.get_by_role('button', name=label, exact=True)).to_have_count(0)


def check_campaigns(browser, team):
    fw = team.client('iotfleetwise')
    with ExitStack() as clean:
        clean.callback(fw.close)
        catalog = setup(fw)
        assert status(fw) == ('WAITING_FOR_APPROVAL', 'CREATED')
        context, page, panel = open_campaign(browser, team, clean)
        expect(panel).to_contain_text('WAITING_FOR_APPROVAL')
        expect(panel).to_contain_text('Vehicle.Speed')
        move(page, panel, 'Approve', 'RUNNING')
        assert status(fw) == ('RUNNING', 'READY')
        move(page, panel, 'Suspend', 'SUSPENDED')
        assert status(fw) == ('SUSPENDED', 'SUSPENDED')
        # The SDK cannot make a move the panel does not offer either.
        refused('ValidationException', lambda: fw.update_campaign(name='speeding', action='SUSPEND'), 400)
        context.close()

        team.stop()
        team.start()
        assert status(fw) == ('SUSPENDED', 'SUSPENDED')
        context, page, panel = open_campaign(browser, team, clean)
        expect(panel).to_contain_text('SUSPENDED')
        move(page, panel, 'Resume', 'RUNNING')
        assert status(fw) == ('RUNNING', 'READY')

        # A participant allowed to read but explicitly denied UpdateCampaign is refused
        # with HTTP 400 AccessDeniedException and the campaign is unchanged.
        arn = fw.get_campaign(name='speeding')['arn']
        team.control('PUT', '/_simulator/v1/iam/principals/fleet-reader/policy', {'Version': '2012-10-17', 'Statement': [
            {'Effect': 'Allow', 'Action': ['iotfleetwise:GetCampaign', 'iotfleetwise:UpdateCampaign'], 'Resource': arn},
            {'Effect': 'Deny', 'Action': 'iotfleetwise:UpdateCampaign', 'Resource': arn}]})
        reader = team.client('iotfleetwise', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'fleet-reader'})['AccessToken'])
        clean.callback(reader.close)
        assert reader.get_campaign(name='speeding')['status'] == 'RUNNING'
        refused('AccessDeniedException', lambda: reader.update_campaign(name='speeding', action='SUSPEND'), 400)
        assert status(fw) == ('RUNNING', 'READY')

        fw.update_campaign(name='speeding', action='SUSPEND')
        fw.delete_campaign(name='speeding')
        page.reload()
        fw.disassociate_vehicle_fleet(vehicleName='car-1', fleetId='fleet-a')
        fw.delete_fleet(fleetId='fleet-a')
        fw.delete_vehicle(vehicleName='car-1')
        team.client('iot').delete_thing(thingName='car-1')
        fw.delete_decoder_manifest(name='sedan-can')
        fw.delete_model_manifest(name='sedan')
        assert fw.delete_signal_catalog(name='signals')['arn'] == catalog
        assert not fw.list_campaigns()['campaignSummaries'] and not fw.list_vehicles()['vehicleSummaries']


if __name__ == '__main__':
    import os
    from pathlib import Path
    from tempfile import TemporaryDirectory

    from playwright.sync_api import sync_playwright
    from aws_catalog import Team

    executable = Path(os.environ['CHROMIUM_EXECUTABLE']).resolve(strict=True)
    with TemporaryDirectory(prefix='fleetwise-browser-') as directory, sync_playwright() as playwright:
        team = Team(directory)
        team.start()
        try:
            with playwright.chromium.launch(
                    executable_path=str(executable), chromium_sandbox=True,
                    args=['--proxy-server=http://127.0.0.1:9', '--proxy-bypass-list=127.0.0.1',
                          '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']) as browser:
                check_campaigns(browser, team)
        finally:
            team.stop()
    print('IoT FleetWise manifests, vehicle and fleet, Cloudscape campaign approve, suspend and resume across a restart, '
          'SDK readback and a participant denial passed')
