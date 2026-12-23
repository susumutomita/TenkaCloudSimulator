"""Drive the Compute Optimizer workflow through boto3 and the real console, across a restart.

Run by hand against dist/tenkacloud-simulator (no CI step runs it). The
recommendations are operator-supplied synthetic fixture data, not AWS findings.
"""
import os
import re
import tempfile
from urllib.parse import urlsplit

from botocore.exceptions import ClientError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team
from compute_optimizer import BATCH, TOKYO, WEB, recommendations_flags
from scalar_reference import Reference


def choose(page, label, option):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    page.get_by_role('option', name=re.compile('^' + re.escape(option))).click()


def refused(call, code, status):
    try:
        call()
    except ClientError as error:
        got = (error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode'])
        assert got == (code, status), got
        return
    raise AssertionError('the call was not refused with ' + code)


def arns(response):
    return [r['instanceArn'] for r in response['instanceRecommendations']]


def participant(team, name, statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': statements})
    return team.client('compute-optimizer', token=team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken'])


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other_directory, \
            recommendations_flags() as flags, sync_playwright() as pw:
        team, other = Team(directory), Team(other_directory)
        team.start(flags)
        other.start(flags)
        try:
            sdk = team.client('compute-optimizer')
            assert sdk.get_enrollment_status()['status'] == 'Inactive'
            refused(sdk.get_ec2_instance_recommendations, 'OptInRequiredException', 403)
            # A participant without a Compute Optimizer permission is denied before the opt-in check.
            nobody = participant(team, 'optimizer-nobody', [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}])
            for call in (nobody.get_enrollment_status, nobody.get_ec2_instance_recommendations,
                         lambda: nobody.update_enrollment_status(status='Active')):
                refused(call, 'AccessDeniedException', 403)
            assert sdk.get_enrollment_status()['status'] == 'Inactive'
            # A participant allowed to read but explicitly denied the update cannot opt in.
            reader = participant(team, 'optimizer-reader', [
                {'Effect': 'Allow', 'Action': 'compute-optimizer:*', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'compute-optimizer:UpdateEnrollmentStatus', 'Resource': '*'}])
            refused(lambda: reader.update_enrollment_status(status='Active'), 'AccessDeniedException', 403)
            assert reader.get_enrollment_status()['status'] == 'Inactive'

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
                choose(page, 'Catalog service', 'AWS Compute Optimizer')
                expect(page.get_by_text('This Region is not opted in. Opt in to list its recommendations.')).to_be_visible()
                # Opt in from the console and see the same state through the SDK.
                page.get_by_role('button', name='Opt in', exact=True).click()
                expect(page.get_by_text('i-0123456789abcdef0', exact=True)).to_be_visible()
                expect(page.get_by_text('i-0123456789abcdef1', exact=True)).to_be_visible()
                expect(page.get_by_text('40.125', exact=True)).to_be_visible()
                assert sdk.get_enrollment_status()['status'] == 'Active'
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                assert not errors and not outside, (errors, outside)

            listed = sdk.get_ec2_instance_recommendations()
            assert arns(listed) == [WEB, BATCH] and listed['errors'] == [], listed
            assert arns(reader.get_ec2_instance_recommendations(filters=[{'name': 'Finding', 'values': ['Underprovisioned']}])) == [BATCH]
            cpu = listed['instanceRecommendations'][0]['utilizationMetrics'][0]
            assert cpu == {'name': 'Cpu', 'statistic': 'Maximum', 'value': 40.125}, cpu
            with Reference(team, pw) as reference:
                assert reference.target('compute-optimizer', 'GetEnrollmentStatus', {})['status'] == 'Active'
                seen = reference.target('compute-optimizer', 'GetEC2InstanceRecommendations', {})
                assert arns(seen) == [WEB, BATCH] and seen['instanceRecommendations'][0]['utilizationMetrics'][0] == cpu, seen
            # Regions and teams are isolated: neither Tokyo nor the other team's process opted in.
            tokyo = team.client('compute-optimizer', region='ap-northeast-1')
            refused(tokyo.get_ec2_instance_recommendations, 'OptInRequiredException', 403)
            tokyo.update_enrollment_status(status='Active')
            assert arns(tokyo.get_ec2_instance_recommendations()) == [TOKYO]
            far = other.client('compute-optimizer')
            assert far.get_enrollment_status()['status'] == 'Inactive'
            refused(far.get_ec2_instance_recommendations, 'OptInRequiredException', 403)
            refused(sdk.get_recommendation_summaries, 'UnknownOperationException', 501)

            updated = sdk.get_enrollment_status()['lastUpdatedTimestamp']
            team.stop()
            team.start(flags)
            sdk = team.client('compute-optimizer')
            status = sdk.get_enrollment_status()
            assert status['status'] == 'Active' and status['lastUpdatedTimestamp'] == updated, status
            assert arns(sdk.get_ec2_instance_recommendations()) == [WEB, BATCH]
            # A restart without the operator file keeps the enrollment and serves no recommendation.
            team.stop()
            team.start()
            sdk = team.client('compute-optimizer')
            assert sdk.get_enrollment_status()['status'] == 'Active'
            assert sdk.get_ec2_instance_recommendations()['instanceRecommendations'] == []
            # Opting out withdraws the recommendations.
            assert sdk.update_enrollment_status(status='Inactive')['status'] == 'Inactive'
            refused(sdk.get_ec2_instance_recommendations, 'OptInRequiredException', 403)
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('Compute Optimizer workflow passed')


if __name__ == '__main__':
    main()
