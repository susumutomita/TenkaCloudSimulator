"""Read and change AWS Data Exchange state through real Scalar Sends of the embedded API reference.

Flow: boto3 creates two S3 objects, a data set and revision, imports both objects
as assets and exports one. The embedded API reference (Scalar "Send" in a real
Chromium) then lists the same assets with the sizes boto3 reported, reads the
completed jobs, lists jobs, and renames an asset that boto3 reads back. A
participant allowed only dataexchange:GetJob reads the job through Scalar but is
refused UpdateAsset (403, name unchanged), and a second team (own process,
database and token) gets 404 for the same job. Cleanup removes every resource.
Run by hand after building dist/tenkacloud-simulator; no CI step runs it.
CHROMIUM_EXECUTABLE may name the browser binary.
"""
from contextlib import ExitStack
import json
import os
import re
import tempfile
from urllib.parse import urlsplit

from botocore.config import Config
from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team

SERVICE = 'dataexchange'
REFERENCE = '/_simulator/docs/catalog.html?api=dataexchange'
NOCHECKSUM = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required')
BODIES = {'scalar/a.bin': bytes(range(256)) * 3, 'scalar/b.txt': 'reference é text\n'.encode()}


class Reference:
    """One logged-in browser context; every Send is checked on the emitted HTTP request."""

    def __init__(self, browser, team, token, stack):
        self.team = team
        self.attempts = []
        self.errors = []
        self.outside = []
        self.context = browser.new_context(service_workers='block', viewport={'width': 1440, 'height': 960})
        stack.callback(self.context.close)
        origin = urlsplit(team.endpoint).netloc

        def local(route):
            parts = urlsplit(route.request.url)
            if parts.scheme == 'http' and parts.netloc == origin:
                route.continue_()
            else:
                self.outside.append(parts.hostname)
                route.abort()

        self.context.route('**/*', local)
        login = self.context.request.post(team.endpoint + '/_simulator/login', form={'token': token}, max_redirects=0)
        assert login.status == 303, login.status
        login.dispose()

    def send(self, operation, method, template, params, status, body=None, error=None):
        page = self.context.new_page()
        sent = []
        try:
            page.on('pageerror', lambda error: self.errors.append(str(error)))
            page.on('request', lambda r: sent.append(r) if urlsplit(r.url).path.startswith('/v1/') else None)
            with page.expect_response(lambda r: urlsplit(r.url).path == '/_simulator/docs/catalog/dataexchange.json') as loaded:
                page.goto(self.team.endpoint + REFERENCE)
            spec = loaded.value.json()['paths'][template][method.lower()]
            assert spec['summary'] == operation, spec['summary']
            page.get_by_text(operation, exact=True).first.click()
            page.get_by_role('button', name=f'Test Request ({method.lower()} {template})', exact=True).click()
            dialog = page.get_by_role('dialog').filter(has=page.get_by_role('button', name='Close Client', exact=True))
            for name, value in params.items():
                row = dialog.get_by_role('row').filter(
                    has=page.get_by_role('checkbox', name=f'Include {name} in request', exact=True))
                expect(row).to_have_count(1)
                field = row.get_by_role('combobox', name='Value', exact=True)
                field.fill(value)
                field.press('Tab')
                expect(field).to_have_text(value)
            if body is not None:
                block = dialog.get_by_role('region', name='Request: ' + operation, exact=True)
                block.get_by_role('tab', name='Body', exact=True).press('Enter')
                editor = block.locator('.cm-content[contenteditable=true]:visible')
                editor.click()
                editor.press('ControlOrMeta+a')
                page.keyboard.insert_text(json.dumps(body))
                assert json.loads(editor.inner_text()) == body
            assert not sent, 'Scalar sent a request before Send'
            path = template
            for name, value in params.items():
                path = path.replace('{' + name + '}', value)
            with page.expect_response(lambda r: urlsplit(r.url).path == path and r.request.method == method) as observed:
                dialog.get_by_role('button', name=re.compile(f'^Send {method.lower()} request to ')).click()
            response = observed.value
            assert [r.url for r in sent] == [response.request.url], [r.url for r in sent]
            assert response.status == status, (operation, response.status, response.text())
            request = response.request
            assert request.header_value('x-simulator-service') == SERVICE
            assert request.header_value('x-simulator-region') in (None, 'us-east-1')
            assert request.header_value('cookie')
            for header in ('authorization', 'x-simulator-token', 'x-amz-target'):
                assert not request.header_value(header), header
            if body is not None:
                assert request.post_data_json == body
            text = response.text()
            # rest-json names the modeled error in X-Amzn-ErrorType; the body keeps only Message.
            assert (response.header_value('x-amzn-errortype') or '').split(':')[0] == (error or ''), response.headers
            assert not self.errors and not self.outside, (self.errors, self.outside)
            self.attempts.append([operation, status])
            return json.loads(text) if text else {}
        finally:
            page.close()


def stop_team(team):
    if team.process is not None:
        team.stop()


def main():
    receipt = {}
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir, ExitStack() as stack:
        team, peer = Team(a_dir), Team(b_dir)
        for authority in (team, peer):
            stack.callback(stop_team, authority)
            authority.start()
        dx, s3 = team.client('dataexchange'), team.client('s3', config=NOCHECKSUM)
        for bucket in ('dx-ref-src', 'dx-ref-dst'):
            s3.create_bucket(Bucket=bucket)
        for key, data in BODIES.items():
            s3.put_object(Bucket='dx-ref-src', Key=key, Body=data)
        ds = dx.create_data_set(AssetType='S3_SNAPSHOT', Name='reference', Description='Scalar readback')['Id']
        rev = dx.create_revision(DataSetId=ds)['Id']
        ids = {'DataSetId': ds, 'RevisionId': rev}
        imported = dx.create_job(Type='IMPORT_ASSETS_FROM_S3', Details={'ImportAssetsFromS3': {
            **ids, 'AssetSources': [{'Bucket': 'dx-ref-src', 'Key': key} for key in BODIES]}})['Id']
        dx.start_job(JobId=imported)
        assert dx.get_job(JobId=imported)['State'] == 'COMPLETED'
        sdk_assets = {a['Id']: a for a in dx.list_revision_assets(**ids)['Assets']}
        by_name = {a['Name']: a['Id'] for a in sdk_assets.values()}
        exported = dx.create_job(Type='EXPORT_ASSETS_TO_S3', Details={'ExportAssetsToS3': {**ids, 'AssetDestinations': [
            {'AssetId': by_name['scalar/b.txt'], 'Bucket': 'dx-ref-dst', 'Key': 'out/b.txt'}]}})['Id']
        dx.start_job(JobId=exported)
        assert s3.get_object(Bucket='dx-ref-dst', Key='out/b.txt')['Body'].read() == BODIES['scalar/b.txt']

        team.control('PUT', '/_simulator/v1/iam/principals/dx-reference-reader/policy', {
            'Version': '2012-10-17',
            'Statement': [{'Effect': 'Allow', 'Action': 'dataexchange:GetJob', 'Resource': '*'}]})
        reader = team.control('POST', '/_simulator/v1/access', {'Principal': 'dx-reference-reader'})['AccessToken']

        playwright = stack.enter_context(sync_playwright())
        browser = playwright.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE'))
        stack.callback(browser.close)
        owner = Reference(browser, team, team.token, stack)
        limited = Reference(browser, team, reader, stack)
        other = Reference(browser, peer, peer.token, stack)

        # The reference lists exactly the assets boto3 listed, with the same sizes.
        listed = owner.send('ListRevisionAssets', 'GET', '/v1/data-sets/{DataSetId}/revisions/{RevisionId}/assets', ids, 200)
        assert [a['Name'] for a in listed['Assets']] == ['scalar/b.txt', 'scalar/a.bin'], listed
        for asset in listed['Assets']:
            size = asset['AssetDetails']['S3SnapshotAsset']['Size']
            assert size == sdk_assets[asset['Id']]['AssetDetails']['S3SnapshotAsset']['Size'] == len(BODIES[asset['Name']])
        job = owner.send('GetJob', 'GET', '/v1/jobs/{JobId}', {'JobId': imported}, 200)
        assert job['State'] == 'COMPLETED' and job['Type'] == 'IMPORT_ASSETS_FROM_S3', job
        assert [s['Key'] for s in job['Details']['ImportAssetsFromS3']['AssetSources']] == list(BODIES), job
        jobs = owner.send('ListJobs', 'GET', '/v1/jobs', {}, 200)
        assert [j['Id'] for j in jobs['Jobs']] == [exported, imported], jobs
        assert [j['State'] for j in jobs['Jobs']] == ['COMPLETED', 'COMPLETED'], jobs

        # A rename through the reference is what boto3 reads back.
        asset = by_name['scalar/a.bin']
        asset_params = {**ids, 'AssetId': asset}
        asset_path = '/v1/data-sets/{DataSetId}/revisions/{RevisionId}/assets/{AssetId}'
        renamed = owner.send('UpdateAsset', 'PATCH', asset_path, asset_params, 200, {'Name': 'scalar/renamed.bin'})
        assert renamed['Name'] == 'scalar/renamed.bin' and renamed['Id'] == asset, renamed
        assert dx.get_asset(**ids, AssetId=asset)['Name'] == 'scalar/renamed.bin'

        # A participant allowed only GetJob reads the job and is refused the rename, which changes nothing.
        assert limited.send('GetJob', 'GET', '/v1/jobs/{JobId}', {'JobId': exported}, 200)['State'] == 'COMPLETED'
        limited.send('UpdateAsset', 'PATCH', asset_path, asset_params, 403, {'Name': 'scalar/denied.bin'}, 'AccessDeniedException')
        assert dx.get_asset(**ids, AssetId=asset)['Name'] == 'scalar/renamed.bin'

        # Another team's reference does not see this team's job.
        other.send('GetJob', 'GET', '/v1/jobs/{JobId}', {'JobId': imported}, 404, error='ResourceNotFoundException')

        dx.delete_revision(**ids)
        dx.delete_data_set(DataSetId=ds)
        assert dx.list_jobs()['Jobs'] == [] and dx.list_data_sets()['DataSets'] == []
        for bucket, keys in (('dx-ref-src', list(BODIES)), ('dx-ref-dst', ['out/b.txt'])):
            for key in keys:
                s3.delete_object(Bucket=bucket, Key=key)
            s3.delete_bucket(Bucket=bucket)
        receipt.update(owner=owner.attempts, reader=limited.attempts, peer=other.attempts)
    print(json.dumps({**receipt, 'cleanup': True}))
    print('Data Exchange state created by boto3 was read and renamed through real Scalar Sends; denial and a second team checked')


if __name__ == '__main__':
    main()
