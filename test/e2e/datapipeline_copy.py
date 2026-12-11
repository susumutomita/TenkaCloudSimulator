"""Drive a Data Pipeline CSV copy through the SDK, the Cloudscape console and a restart.

Run by hand against the built binary (it is not part of test/e2e/check.py or CI):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/datapipeline_copy.py
"""
import json
import os
import re
import tempfile
import time
from urllib.parse import urlsplit

from botocore.config import Config
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team

BODY = 'id,name\n1,héllo 日本\n2,plain\n'
TRUST = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'datapipeline.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}
POLICY = {'Version': '2012-10-17', 'Statement': [
    {'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::dp-e2e/in/*'},
    {'Effect': 'Allow', 'Action': 's3:PutObject', 'Resource': 'arn:aws:s3:::dp-e2e/out/*'}]}


def sv(k, v): return {'key': k, 'stringValue': v}
def rv(k, v): return {'key': k, 'refValue': v}


OBJECTS = [
    {'id': 'Default', 'name': 'Default', 'fields': [sv('scheduleType', 'ondemand'), sv('role', 'DataPipelineE2ERole')]},
    {'id': 'In', 'name': 'In', 'fields': [sv('type', 'S3DataNode'), sv('filePath', 's3://dp-e2e/in/data.csv'), sv('s3EncryptionType', 'NONE')]},
    {'id': 'Out', 'name': 'Out', 'fields': [sv('type', 'S3DataNode'), sv('filePath', 's3://dp-e2e/out/copy.csv'), sv('s3EncryptionType', 'NONE')]},
    {'id': 'Copy', 'name': 'Copy', 'fields': [sv('type', 'CopyActivity'), rv('input', 'In'), rv('output', 'Out'), sv('workerGroup', 'local-copy')]},
]


def wait_status(sdk, pid, instance, want):
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        got = sdk.describe_objects(pipelineId=pid, objectIds=[instance])['pipelineObjects'][0]['fields']
        status = next(f['stringValue'] for f in got if f['key'] == '@status')
        if status == want:
            return
        time.sleep(0.5)
    raise AssertionError(f'{instance} never became {want}')


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            iam = team.client('iam')
            s3 = team.client('s3', config=Config(request_checksum_calculation='when_required', response_checksum_validation='when_required'))
            sdk = team.client('datapipeline')
            iam.create_role(RoleName='DataPipelineE2ERole', AssumeRolePolicyDocument=json.dumps(TRUST))
            iam.put_role_policy(RoleName='DataPipelineE2ERole', PolicyName='copy', PolicyDocument=json.dumps(POLICY))
            s3.create_bucket(Bucket='dp-e2e')
            s3.put_object(Bucket='dp-e2e', Key='in/data.csv', Body=BODY.encode())
            pid = sdk.create_pipeline(name='e2e-copy', uniqueId='e2e-1')['pipelineId']
            result = sdk.put_pipeline_definition(pipelineId=pid, pipelineObjects=OBJECTS)
            assert result['errored'] is False, result
            with pw.chromium.launch(chromium_sandbox=not os.environ.get('CHROMIUM_NO_SANDBOX'), executable_path=os.environ.get('CHROMIUM_EXECUTABLE')) as browser:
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
                page.get_by_role('option', name=re.compile('^AWS Data Pipeline')).click()
                expect(page.get_by_text(pid, exact=True)).to_be_visible()
                page.get_by_role('row', name=re.compile('e2e-copy')).locator('input[type=radio]').check(force=True)
                expect(page.get_by_text('PENDING', exact=True).first).to_be_visible()
                page.get_by_role('button', name='Activate', exact=True).click()
                expect(page.get_by_text('@Copy_run1', exact=True)).to_be_visible()
                wait_status(sdk, pid, '@Copy_run1', 'FINISHED')
                page.get_by_role('button', name='Refresh').click()
                expect(page.get_by_text('FINISHED', exact=True).first).to_be_visible()
                assert s3.get_object(Bucket='dp-e2e', Key='out/copy.csv')['Body'].read().decode() == BODY
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not outside and not errors, (outside, errors)
                ctx.close()
            team.stop()
            team.start()
            wait_status(sdk, pid, '@Copy_run1', 'FINISHED')
            assert s3.get_object(Bucket='dp-e2e', Key='out/copy.csv')['Body'].read().decode() == BODY
            sdk.deactivate_pipeline(pipelineId=pid)
            sdk.delete_pipeline(pipelineId=pid)
            assert not sdk.list_pipelines()['pipelineIdList']
            assert s3.get_object(Bucket='dp-e2e', Key='out/copy.csv')['Body'].read().decode() == BODY
        finally:
            team.stop()
    print('Data Pipeline CSV copy through the SDK and Cloudscape, restart and cleanup passed.')


if __name__ == '__main__':
    main()
