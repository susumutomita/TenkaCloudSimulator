"""VMware Cloud on AWS through the official Go client, for two teams.

The client is built outside of the repository from test/sdk/vmware-cloud;
docs/vmware-cloud-on-aws.md has the command. It exchanges a local access token
as terraform-provider-vmc does and talks to the built simulator only. With
CHROMIUM_EXECUTABLE the console and the API reference are opened too.

    python3 test/e2e/vmware_cloud.py --client <client>
"""
import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile
import urllib.error
import urllib.request

from aws_catalog import Team
from reflow import assert_reflow

BASE = '/_simulator/providers/vmware-cloud'
OWNER = 'vmc-owner'
FLAGS = ('--vmware-cloud-owner', OWNER)
REGION = 'US_WEST_2'


class Client:
    """One process of the official client, with one line for each call."""

    def __init__(self, binary, team, token):
        self.process = subprocess.Popen(
            [binary, team.endpoint + BASE], stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            # Nothing listens there, so a request to any other host fails.
            env={'VMC_API_TOKEN': token, 'HTTPS_PROXY': 'http://127.0.0.1:9', 'HTTP_PROXY': 'http://127.0.0.1:9'})

    def __enter__(self):
        return self

    def __exit__(self, *_):
        self.process.communicate(timeout=10)

    def ask(self, call, *args):
        self.process.stdin.write(json.dumps({'call': call, 'args': args}) + '\n')
        self.process.stdin.flush()
        line = self.process.stdout.readline()
        assert line, self.process.stderr.read()
        return json.loads(line)

    def __call__(self, call, *args):
        answer = self.ask(call, *args)
        assert 'value' in answer, (call, answer)
        return answer['value']

    def task(self, call, *args, status):
        answer = self(call, *args)
        assert answer['Task']['Status'] == status, answer
        assert (status == 'FAILED') == ('runs no ESXi host' in (answer['Task']['ErrorMessage'] or '')), answer
        return answer

    def refused(self, error, status, call, *args, says=''):
        answer = self.ask(call, *args)
        assert answer.get('error') == error and answer['response']['Status'] == status, answer
        assert says in ' '.join(answer['response']['ErrorMessages']), answer


def token_of(team, name):
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def config(account, subnets, **more):
    return {'Name': 'lab', 'Provider': 'AWS', 'NumHosts': 2, 'Region': 'us-west-2', 'HostInstanceType': 'i4i.metal',
            'AccountLinkSddcConfig': [{'ConnectedAccountId': account, 'CustomerSubnetIds': subnets}], **more}


def lifecycle(vmc, team):
    [org] = vmc('Orgs.List')
    assert org['ProjectState'] == 'CREATED' and vmc('Orgs.Get', org['Id'])['Id'] == org['Id']
    org = org['Id']
    [account] = vmc('ConnectedAccounts.Get', org)
    assert (account['AccountNumber'], account['State']) == ('000000000000', 'ACTIVE')
    account = account['Id']

    # The subnets are those that the AWS clients make in the same simulator.
    ec2 = team.client('ec2', region='us-west-2')
    vpc = ec2.create_vpc(CidrBlock='10.20.0.0/16')['Vpc']['VpcId']
    a, b, small = [ec2.create_subnet(VpcId=vpc, CidrBlock=cidr, AvailabilityZone=zone)['Subnet']['SubnetId']
                   for cidr, zone in (('10.20.0.0/24', 'us-west-2a'), ('10.20.1.0/24', 'us-west-2b'), ('10.20.2.0/28', 'us-west-2a'))]
    found = vmc('CompatibleSubnets.Get', org, account, REGION)
    assert {s['SubnetId']: s['Compatible'] for s in found['VpcMap'][vpc]['Subnets']} == {a: True, b: True, small: False}, found
    assert found['CustomerAvailableZones'] == ['us-west-2a', 'us-west-2b'], found
    assert vmc('CompatibleSubnets.Get', org, account, 'US_EAST_1')['VpcMap'] == {}

    # An SDDC is saved, and its provisioning fails with the reason.
    made = vmc.task('Sddcs.Create', org, config(account, [a]), status='FAILED')
    sddc = made['Task']['ResourceId']
    got = vmc('Sddcs.Get', org, sddc)
    resources = got['ResourceConfig']
    assert (got['SddcState'], got['AccountLinkState'], resources['Region'], resources['VcUrl'], resources['NsxMgrUrl']) == ('FAILED', 'UNLINKED', REGION, None, None), got
    [primary] = resources['Clusters']
    assert primary['ClusterState'] == 'FAILED' and [h['EsxState'] for h in primary['EsxHostList']] == ['FAILED'] * 2, primary
    assert vmc('Primarycluster.Get', org, sddc)['ClusterId'] == primary['ClusterId']
    [connection] = vmc('SddcConnections.Get', org, sddc)
    assert (connection['State'], connection['SubnetId'], connection['VpcId']) == ('BROKEN', a, vpc), connection
    assert vmc('Sddcs.Patch', org, sddc, {'Name': 'renamed'})['Name'] == 'renamed'

    cluster = vmc.task('Clusters.Create', org, sddc, {'NumHosts': 3, 'HostCpuCoresCount': 16}, status='FAILED')['ClusterId']
    vmc.task('Esxs.Create', org, sddc, {'NumHosts': 2, 'ClusterId': cluster}, status='FAILED')
    vmc.task('Esxs.Create', org, sddc, {'NumHosts': 1, 'ClusterId': cluster}, 'remove', status='FINISHED')
    assert [len(c['EsxHostList']) for c in vmc('Sddcs.Get', org, sddc)['ResourceConfig']['Clusters']] == [2, 4]

    # What needs a running SDDC, a wrong value and a limit have the error of the service.
    vmc.refused('InvalidRequest', 400, 'Sddcs.Create', org, config(account, [small]), says='/26')
    vmc.refused('InvalidRequest', 400, 'Sddcs.Create', org, config(account, [a], VpcCidr='10.20.0.0/20'), says='overlap')
    vmc.refused('InvalidRequest', 400, 'Sddcs.Create', org, config(account, [a], NumHosts=17), says='16')
    vmc.refused('InvalidRequest', 400, 'Clusters.Delete', org, sddc, primary['ClusterId'], says='primary')
    vmc.refused('NotFound', 404, 'Sddcs.Get', org, 'missing')
    for call, args in (('PrivateDNS.Update', (org, sddc)), ('Convert.Create', (org, sddc)), ('AccountLink.Get', (org,))):
        answer = vmc.ask(call, *args)
        assert answer['error'] == 'Error' and answer['response']['ErrorCode'] == 'NOT_SUPPORTED', answer
    vmc.task('Sddcs.Create', org, config(account, [a, b], DeploymentType='MultiAZ'), True, status='FINISHED')
    stretched = vmc.task('Sddcs.Create', org, config(account, [a, b], DeploymentType='MultiAZ'), status='FAILED')['Task']['ResourceId']
    zones = [h['AvailabilityZone'] for h in vmc('Primarycluster.Get', org, stretched)['EsxHostList']]
    assert sorted(zones) == ['us-west-2a', 'us-west-2b'], zones
    vmc.task('Clusters.Delete', org, sddc, cluster, status='FINISHED')
    vmc.task('Sddcs.Delete', org, stretched, status='FINISHED')
    assert [s['Id'] for s in vmc('Sddcs.List', org)] == [sddc]
    assert {s['Id']: s['SddcState'] for s in vmc('Sddcs.List', org, True)} == {sddc: 'FAILED', stretched: 'DELETED'}
    vmc.refused('InvalidRequest', 400, 'Tasks.Update', org, made['Task']['Id'], 'cancel', says='ended')
    return org, sddc, made['Task']['Id']


def plain(team, method, path, token=None, body=None):
    headers = {'csp-auth-token': token} if token else {}
    request = urllib.request.Request(team.endpoint + BASE + path, method=method, headers=headers, data=body)
    try:
        with urllib.request.urlopen(request, timeout=10) as answer:
            return answer.status, json.loads(answer.read())
    except urllib.error.HTTPError as error:
        return error.code, json.loads(error.read())


def denied(binary, team, org, sddc):
    """A wrong API token gets no access token, and another identity sees nothing."""
    wrong = subprocess.run([binary, team.endpoint + BASE], input='', env={'VMC_API_TOKEN': 'not-a-token'}, capture_output=True, text=True, timeout=30)
    assert wrong.returncode == 1 and '400' in wrong.stderr and 'invalid_grant' in wrong.stderr, wrong
    status, answer = plain(team, 'GET', '/vmc/api/orgs', 'not-a-token')
    assert status == 401 and answer['error_code'] == 'UNAUTHENTICATED' and answer['path'] == '/vmc/api/orgs', answer
    with Client(binary, team, token_of(team, 'other')) as other:
        assert other('Orgs.List') == []
        other.refused('Unauthorized', 403, 'Sddcs.Get', org, sddc)
        other.refused('Unauthorized', 403, 'Sddcs.Delete', org, sddc)


def console(team):
    """The owner makes and deletes an SDDC on the screen, and the reference opens."""
    from playwright.sync_api import expect, sync_playwright
    outside, errors = [], []
    with sync_playwright() as p:
        browser = p.chromium.launch(executable_path=os.environ['CHROMIUM_EXECUTABLE'], args=['--no-sandbox'])
        page = browser.new_context(viewport={'width': 1280, 'height': 1000}).new_page()
        page.on('pageerror', lambda error: errors.append(str(error)))
        page.on('request', lambda request: outside.append(request.url) if not request.url.startswith((team.endpoint, 'data:', 'blob:')) else None)
        page.goto(team.endpoint + '/_simulator/console/')
        page.get_by_label('Access token', exact=True).fill(token_of(team, OWNER))
        page.get_by_role('button', name='Open sandbox', exact=True).click()
        page.get_by_role('button', name='VMware Cloud', exact=True).click()
        page.get_by_role('button', name='Services', exact=True).click()
        page.get_by_label('Search services in VMware Cloud').fill('sddc')
        page.get_by_role('menuitem', name='VMware Cloud on AWS', exact=True).click()
        expect(page.get_by_role('heading', level=1, name='SDDCs')).to_be_visible()
        expect(page.get_by_role('row').filter(has_text='renamed')).to_contain_text('FAILED')
        page.get_by_role('button', name='Create SDDC').click()
        form = page.get_by_role('dialog')
        for name, value in (('name *', 'from-console'), ('num_hosts *', '1'), ('region *', 'us-west-2')):
            form.get_by_label(name, exact=True).fill(value)
        form.get_by_label('provider *', exact=True).select_option('AWS')
        form.get_by_label('sddc_type', exact=True).select_option('1NODE')
        form.get_by_role('button', name='Create SDDC').click()
        expect(form.get_by_role('alert')).to_contain_text('account_link_sddc_config is required')
        form.get_by_label('account_link_config.delay_account_link', exact=True).check()
        form.get_by_role('button', name='Create SDDC').click()
        expect(page.get_by_text('SDDC-PROVISION: FAILED')).to_be_visible()
        row = page.get_by_role('row').filter(has_text='from-console')
        expect(row).to_contain_text('DELAYED')
        page.get_by_role('button', name='Clusters').click()
        page.get_by_label('SDDC', exact=True).select_option(label='from-console')
        expect(page.get_by_role('row').filter(has_text='Cluster-1')).to_contain_text('FAILED')
        page.get_by_role('button', name='SDDCs', exact=True).click()
        row.get_by_role('radio').check()
        page.get_by_role('button', name='Delete', exact=True).click()
        page.get_by_role('dialog').get_by_role('button', name='Delete').click()
        expect(page.get_by_text('SDDC-DELETE: FINISHED')).to_be_visible()
        expect(row).to_have_count(0)
        for width in (1280, 390):
            page.set_viewport_size({'width': width, 'height': 1000})
            assert_reflow(page)
            if os.environ.get('SIMULATOR_REPORTS'):
                page.screenshot(path=Path(os.environ['SIMULATOR_REPORTS']) / f'vmware-cloud-{width}.png')
        page.goto(team.endpoint + '/_simulator/docs/vmware-cloud.html')
        expect(page.get_by_role('heading', name='Orgs.List')).to_be_visible()
        browser.close()
    assert not errors and not outside, (errors, outside)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--client', required=True, type=Path)
    binary = str(parser.parse_args().client.resolve())
    with tempfile.TemporaryDirectory(prefix='tcsim-vmc-a-') as a, tempfile.TemporaryDirectory(prefix='tcsim-vmc-b-') as b:
        first, second = Team(a), Team(b)
        try:
            first.start(FLAGS)
            second.start(FLAGS)
            with Client(binary, first, token_of(first, OWNER)) as vmc:
                org, sddc, task = lifecycle(vmc, first)
            denied(binary, first, org, sddc)
            with Client(binary, second, token_of(second, OWNER)) as other:
                [own] = other('Orgs.List')
                assert own['Id'] != org and other('Sddcs.List', own['Id']) == []
                other.refused('Unauthorized', 403, 'Sddcs.Get', org, sddc)
            first.stop()
            first.start(FLAGS)
            with Client(binary, first, token_of(first, OWNER)) as vmc:
                assert vmc('Sddcs.Get', org, sddc)['Name'] == 'renamed' and vmc('Tasks.Get', org, task)['Task']['Status'] == 'FAILED'
                assert len(vmc('Tasks.List', org)) == 8
            if os.environ.get('CHROMIUM_EXECUTABLE'):
                console(first)
            else:
                print('console: not run, because CHROMIUM_EXECUTABLE is not set')
            # Without its flag the simulator does not have the provider.
            second.stop()
            second.start()
            assert 'vmwareCloud' not in second.control('GET', '/_simulator/v1/capabilities')
        finally:
            for team in (first, second):
                if team.process:
                    team.stop()
    print('vmware_cloud: passed')


if __name__ == '__main__':
    main()
