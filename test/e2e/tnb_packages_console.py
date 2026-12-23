"""Onboard Telco Network Builder packages through boto3 and the real console, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). boto3
onboards and enables a function package; the console panel shows its VNFD,
creates a network package, validates and uploads a CSAR built at run time,
enables it and creates a network instance, which stays NOT_INSTANTIATED.
After a restart the instance and the stored descriptor are still there; a
second team's process sees none of it. The console then deletes the instance
and boto3 cleans up. No AWS account or network.
"""
import os
import re
import tempfile
from urllib.parse import urlsplit

from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team, refused
from tnb_packages import fixture_values


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def select_row(page, table, text):
    page.get_by_role('table', name=table).get_by_role('row').filter(has_text=text).get_by_role('radio').check(force=True)


def browse(pw, team, steps):
    with pw.chromium.launch(chromium_sandbox=os.environ.get('CHROMIUM_NO_SANDBOX') != '1', executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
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
        choose(page, 'Catalog service', 'AWS Telco Network Builder')
        expect(page.get_by_text('Telco Network Builder packages', exact=True)).to_be_visible()
        steps(page)
        assert not errors and not outside, (errors, outside)
        ctx.close()


def main():
    values = fixture_values()
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other_dir, sync_playwright() as pw:
        team, other = Team(directory), Team(other_dir)
        team.start()
        other.start()
        try:
            tnb = team.client('tnb')
            fp = tnb.create_sol_function_package()['id']
            tnb.put_sol_function_package_content(vnfPkgId=fp, contentType='application/zip', file=values['function_zip'])
            tnb.update_sol_function_package(vnfPkgId=fp, operationalState='ENABLED')
            state = {}

            def onboard(page):
                select_row(page, 'Onboarding packages', fp)
                page.get_by_role('button', name='Show descriptor', exact=True).click()
                expect(page.get_by_label('VNFD')).to_have_value(values['vnfd_text'])
                page.get_by_role('button', name='Create network package', exact=True).click()
                expect(page.get_by_text('Network package created', exact=True)).to_be_visible()
                np = tnb.list_sol_network_packages()['networkPackages'][0]['id']
                state['np'] = np
                select_row(page, 'Onboarding packages', np)
                upload = {'name': 'network.zip', 'mimeType': 'application/zip'}
                page.get_by_label('Package file').set_input_files({**upload, 'buffer': values['not_a_zip']})
                page.get_by_role('button', name='Upload', exact=True).click()
                expect(page.get_by_text('The package file is not a .zip archive.', exact=True)).to_be_visible()
                assert tnb.get_sol_network_package(nsdInfoId=np)['nsdOnboardingState'] == 'CREATED'
                page.get_by_label('Package file').set_input_files({**upload, 'buffer': values['network_zip']})
                page.get_by_role('button', name='Validate', exact=True).click()
                expect(page.get_by_text('The package content is valid. Nothing was stored.', exact=True)).to_be_visible()
                assert tnb.get_sol_network_package(nsdInfoId=np)['nsdOnboardingState'] == 'CREATED'
                page.get_by_label('Package file').set_input_files({**upload, 'buffer': values['network_zip']})
                page.get_by_role('button', name='Upload', exact=True).click()
                expect(page.get_by_text('Package content onboarded', exact=True)).to_be_visible()
                expect(page.get_by_role('button', name='Create network instance', exact=True)).to_be_disabled()
                page.get_by_role('button', name='Enable', exact=True).click()
                expect(page.get_by_text('Package enabled', exact=True)).to_be_visible()
                page.get_by_label('New network instance name').fill('console-instance')
                page.get_by_role('button', name='Create network instance', exact=True).click()
                expect(page.get_by_text('Network instance created (not instantiated)', exact=True)).to_be_visible()
                expect(page.get_by_role('table', name='Network instance records').get_by_role('row').filter(has_text='console-instance').get_by_text('NOT_INSTANTIATED')).to_be_visible()
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                page.set_viewport_size({'width': 1440, 'height': 960})
            browse(pw, team, onboard)
            np = state['np']
            network = tnb.get_sol_network_package(nsdInfoId=np)
            assert network['nsdOnboardingState'] == 'ONBOARDED' and network['nsdUsageState'] == 'IN_USE' and network['nsdId'] == values['nsd_id'], network
            instances = tnb.list_sol_network_instances()['networkInstances']
            assert [i['nsInstanceName'] for i in instances] == ['console-instance'] and instances[0]['nsState'] == 'NOT_INSTANTIATED', instances
            ni = instances[0]['id']
            started = tnb.instantiate_sol_network_instance(nsInstanceId=ni)['nsLcmOpOccId']
            assert tnb.get_sol_network_operation(nsLcmOpOccId=started)['operationState'] == 'FAILED'
            assert other.client('tnb').list_sol_network_instances()['networkInstances'] == []
            refused('ResourceNotFoundException', lambda: other.client('tnb').get_sol_network_package(nsdInfoId=np), 404)
            team.stop()
            team.start()
            tnb = team.client('tnb')
            assert tnb.get_sol_network_instance(nsInstanceId=ni)['nsState'] == 'NOT_INSTANTIATED'
            assert tnb.get_sol_network_package_descriptor(nsdInfoId=np)['nsd'].read() == values['nsd_bytes']

            def remove(page):
                select_row(page, 'Network instance records', ni)
                page.get_by_role('button', name='Delete network instance', exact=True).click()
                expect(page.get_by_text('Network instance deleted', exact=True)).to_be_visible()
                expect(page.get_by_text('No network instances in this Region', exact=True)).to_be_visible()
            browse(pw, team, remove)
            assert tnb.list_sol_network_instances()['networkInstances'] == []
            assert tnb.get_sol_network_package(nsdInfoId=np)['nsdUsageState'] == 'NOT_IN_USE'
            tnb.update_sol_network_package(nsdInfoId=np, nsdOperationalState='DISABLED')
            tnb.delete_sol_network_package(nsdInfoId=np)
            tnb.update_sol_function_package(vnfPkgId=fp, operationalState='DISABLED')
            tnb.delete_sol_function_package(vnfPkgId=fp)
            assert tnb.list_sol_function_packages()['functionPackages'] == [] and tnb.list_sol_network_packages()['networkPackages'] == []
        finally:
            for t in (team, other):
                if t.process is not None:
                    t.stop()
    print('Telco Network Builder SDK and console onboarding, refused upload without change, validation without storing, '
          'network instance record, restart, isolation, console deletion and cleanup passed.')


if __name__ == '__main__':
    main()
