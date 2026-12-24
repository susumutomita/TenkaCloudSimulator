"""Run an AWS IoT job on a thing group through the SDK, the device API and the console, across a restart."""
import os
import re
import tempfile
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from scalar_reference import Reference

ARN = 'arn:aws:iot:us-east-1:000000000000:'


def choose(page, label, option):
    # The option reads "<title> <bound> / <official>"; other titles share the prefix,
    # so the title must be followed by the operation count.
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option) + ' [0-9]')).click()


def console(pw, team):
    browser = pw.chromium.launch(chromium_sandbox=True, executable_path=os.environ.get('CHROMIUM_EXECUTABLE'))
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
    choose(page, 'Catalog service', 'AWS IoT')
    return browser, page, outside, errors


def refused(call, code):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return
    raise AssertionError('expected ' + code)


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            iot, device = team.client('iot'), team.client('iot-jobs-data')
            for name in ('pump-1', 'pump-2', 'pump-3'):
                iot.create_thing(thingName=name)
            iot.create_thing_group(thingGroupName='line-a')
            for name in ('pump-1', 'pump-2'):
                iot.add_thing_to_thing_group(thingGroupName='line-a', thingName=name)
            assert iot.list_things_in_thing_group(thingGroupName='line-a')['things'] == ['pump-1', 'pump-2']
            iot.create_job(jobId='sdk-job', targets=[ARN + 'thinggroup/line-a'], document='{"operation":"reboot"}')
            # The snapshot is taken at creation: a thing added later gets no execution.
            iot.add_thing_to_thing_group(thingGroupName='line-a', thingName='pump-3')
            things = [s['thingArn'] for s in iot.list_job_executions_for_job(jobId='sdk-job')['executionSummaries']]
            assert things == [ARN + 'thing/pump-1', ARN + 'thing/pump-2'], things

            started = device.start_next_pending_job_execution(thingName='pump-1', statusDetails={'step': 'download'})['execution']
            assert started['jobId'] == 'sdk-job' and started['status'] == 'IN_PROGRESS' and started['jobDocument'] == '{"operation":"reboot"}', started
            state = device.update_job_execution(jobId='sdk-job', thingName='pump-1', status='SUCCEEDED', expectedVersion=started['versionNumber'],
                includeJobExecutionState=True)['executionState']
            assert state == {'status': 'SUCCEEDED', 'statusDetails': {'step': 'download'}, 'versionNumber': 3}, state
            refused(lambda: device.update_job_execution(jobId='sdk-job', thingName='pump-1', status='IN_PROGRESS'), 'InvalidStateTransitionException')
            refused(lambda: iot.cancel_job_execution(jobId='sdk-job', thingName='pump-1'), 'InvalidStateTransitionException')
            assert iot.describe_job(jobId='sdk-job')['job']['status'] == 'IN_PROGRESS'

            with Reference(team, pw) as reference:
                seen = reference.rest('iot', 'DescribeJob', 'GET', '/jobs/{jobId}', {'jobId': 'sdk-job'})['job']
                assert (seen['jobId'], seen['status'], seen['jobProcessDetails']['numberOfSucceededThings']) == ('sdk-job', 'IN_PROGRESS', 1), seen
                seen = reference.rest('iot-jobs-data', 'DescribeJobExecution', 'GET', '/things/{thingName}/jobs/{jobId}',
                                      {'jobId': 'sdk-job', 'thingName': 'pump-1'})['execution']
                assert (seen['thingName'], seen['status'], seen['versionNumber']) == ('pump-1', 'SUCCEEDED', 3), seen

            browser, page, outside, errors = console(pw, team)
            page.get_by_role('row', name=re.compile('sdk-job')).get_by_role('radio').click()
            # The resource table of the page lists the same things.
            executions = page.get_by_role('table', name=re.compile('^Executions'))
            expect(executions.get_by_role('cell', name='pump-2', exact=True)).to_be_visible()
            expect(executions.get_by_role('cell', name='SUCCEEDED', exact=True)).to_be_visible()
            page.get_by_label('Job ID').fill('console-job')
            page.get_by_label('Targets').fill('pump-3\ngroup:line-a')
            page.get_by_role('button', name='Create job', exact=True).click()
            expect(page.get_by_text('Job created: console-job')).to_be_visible()
            expect(executions.get_by_role('cell', name='pump-3', exact=True)).to_be_visible()
            page.get_by_role('button', name='Cancel job', exact=True).click()
            expect(page.get_by_text('Job canceled: console-job')).to_be_visible()
            job = iot.describe_job(jobId='console-job')['job']
            assert job['status'] == 'CANCELED' and job['jobProcessDetails']['numberOfCanceledThings'] == 3, job
            pending = device.get_pending_job_executions(thingName='pump-3')
            assert pending['inProgressJobs'] == [] and pending['queuedJobs'] == [], pending
            assert not outside and not errors, (outside, errors)
            browser.close()

            team.stop()
            team.start()
            pending = device.get_pending_job_executions(thingName='pump-2')
            assert [j['jobId'] for j in pending['queuedJobs']] == ['sdk-job'], pending
            device.update_job_execution(jobId='sdk-job', thingName='pump-2', status='IN_PROGRESS')
            device.update_job_execution(jobId='sdk-job', thingName='pump-2', status='FAILED', statusDetails={'reason': 'checksum'})
            job = iot.describe_job(jobId='sdk-job')['job']
            assert job['status'] == 'COMPLETED' and job['jobProcessDetails']['numberOfFailedThings'] == 1, job
            browser, page, outside, errors = console(pw, team)
            page.get_by_role('row', name=re.compile('sdk-job')).get_by_role('radio').click()
            expect(page.get_by_role('cell', name='FAILED', exact=True)).to_be_visible()
            page.get_by_role('button', name='Delete job', exact=True).click()
            expect(page.get_by_text('Job deleted: sdk-job')).to_be_visible()
            refused(lambda: iot.describe_job(jobId='sdk-job'), 'ResourceNotFoundException')
            assert not outside and not errors, (outside, errors)
            browser.close()
            print('AWS IoT jobs ran through the SDK, the device API and the console across a restart')
        finally:
            if team.process is not None:
                team.stop()


if __name__ == '__main__':
    main()
