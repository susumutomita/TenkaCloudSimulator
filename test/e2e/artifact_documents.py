"""Operator-supplied synthetic AWS Artifact documents for the end-to-end runs.

The simulator has no report and no customer agreement of its own. These are
fixture data, not AWS compliance reports and not agreements with AWS.

Run as a script, it drives the SDK and the console of one team against the
built binary, restarts it with and without the file, and checks a second team.
It is run by hand: no CI step runs it.
"""
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import tempfile
from urllib.parse import urlsplit
import urllib.request

REPORT_A = 'report-AAAAAAAAAAAAAAAA'
REPORT_B = 'report-BBBBBBBBBBBBBBBB'
REPORT_C = 'report-CCCCCCCCCCCCCCCC'
AGREEMENT = 'customer-agreement-0000000000000001'


def documents():
    return {
        'reports': [
            {'id': REPORT_A, 'version': 3, 'name': 'Synthetic fixture report A', 'description': 'Operator-supplied synthetic report',
             'periodStart': '2026-01-01T00:00:00Z', 'periodEnd': '2026-06-30T23:59:59.250Z', 'createdAt': '2026-07-01T09:30:00.125Z',
             'state': 'PUBLISHED', 'series': 'Synthetic', 'category': 'Training', 'companyName': 'Example Operator',
             'productName': 'Simulator', 'acceptanceType': 'EXPLICIT', 'uploadState': 'COMPLETE',
             'termDocument': {'text': 'Synthetic fixture terms'}, 'reportDocument': {'text': 'Synthetic fixture report content'}},
            {'id': REPORT_B, 'version': 1, 'name': 'Synthetic fixture report B'},
            {'id': REPORT_C, 'version': 1, 'name': 'Synthetic fixture report C'},
        ],
        'customerAgreements': [
            {'id': AGREEMENT, 'arn': 'arn:aws:artifact::000000000000:customer-agreement/' + AGREEMENT,
             'name': 'Synthetic fixture agreement', 'agreementArn': 'arn:aws:artifact:::agreement/agreement-FIXTURE',
             'effectiveStart': '2026-03-04T05:06:07.008Z', 'type': 'DEFAULT', 'acceptanceTerms': ['I accept'], 'terminateTerms': ['I terminate']},
        ],
    }


@contextmanager
def documents_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-artifact-') as directory:
        path = Path(directory) / 'documents.json'
        path.write_text(json.dumps(documents()))
        yield ('--artifact-documents-file', str(path))


def main():
    from botocore.exceptions import ClientError
    from playwright.sync_api import expect, sync_playwright
    from aws_catalog import Team

    def refused(call, code, status):
        try:
            call()
        except ClientError as error:
            got = (error.response['Error']['Code'], error.response['ResponseMetadata']['HTTPStatusCode'])
            assert got == (code, status), got
        else:
            raise AssertionError(code + ' expected')

    with documents_flags() as flags, tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir, sync_playwright() as pw:
        team, other = Team(a_dir), Team(b_dir)
        team.start(flags)
        other.start()
        try:
            sdk = team.client('artifact')
            first = sdk.list_reports(maxResults=2)
            assert [r['id'] for r in first['reports']] == [REPORT_A, REPORT_B] and first['nextToken']
            assert first['reports'][0]['arn'] == 'arn:aws:artifact:us-east-1::report/' + REPORT_A + ':3'
            assert first['reports'][0]['periodEnd'].isoformat() == '2026-06-30T23:59:59.250000+00:00'
            assert 'createdAt' not in first['reports'][0]
            pages = list(sdk.get_paginator('list_reports').paginate(PaginationConfig={'PageSize': 2}))
            assert [r['id'] for page in pages for r in page['reports']] == [REPORT_A, REPORT_B, REPORT_C]
            detail = sdk.get_report_metadata(reportId=REPORT_A)['reportDetails']
            assert detail['version'] == 3 and detail['createdAt'].isoformat() == '2026-07-01T09:30:00.125000+00:00'
            assert sdk.get_report_metadata(reportId=REPORT_A, reportVersion=3)['reportDetails']['id'] == REPORT_A
            refused(lambda: sdk.get_report_metadata(reportId=REPORT_A, reportVersion=2), 'ResourceNotFoundException', 404)
            term = sdk.get_term_for_report(reportId=REPORT_A)['termToken']
            with urllib.request.urlopen(sdk.get_report(reportId=REPORT_A, termToken=term)['documentPresignedUrl'], timeout=5) as document:
                assert document.read() == b'Synthetic fixture report content'
            [agreement] = sdk.list_customer_agreements()['customerAgreements']
            assert agreement['id'] == AGREEMENT and agreement['state'] == 'ACTIVE' and agreement['awsAccountId'] == '000000000000'

            # A participant without an Artifact statement is refused; one allowed a single report reads only that report.
            team.control('PUT', '/_simulator/v1/iam/principals/artifact-reader/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'artifact:GetReportMetadata', 'Resource': 'arn:aws:artifact:us-east-1::report/' + REPORT_B + ':1'},
                {'Effect': 'Allow', 'Action': 'artifact:GetReport', 'Resource': '*'},
                {'Effect': 'Allow', 'Action': 'artifact:ListCustomerAgreements', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'artifact:ListCustomerAgreements', 'Resource': '*'}]})
            reader = team.client('artifact', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'artifact-reader'})['AccessToken'])
            assert reader.get_report_metadata(reportId=REPORT_B)['reportDetails']['name'] == 'Synthetic fixture report B'
            refused(lambda: reader.get_report_metadata(reportId=REPORT_A), 'AccessDeniedException', 403)
            refused(lambda: reader.get_term_for_report(reportId=REPORT_A), 'AccessDeniedException', 403)
            refused(lambda: reader.get_report(reportId=REPORT_A, termToken=term), 'ValidationException', 400)
            refused(lambda: reader.get_report_metadata(reportId='report-ZZZZZZZZZZZZZZZZ'), 'AccessDeniedException', 403)
            refused(lambda: reader.list_reports(), 'AccessDeniedException', 403)
            refused(lambda: reader.list_customer_agreements(), 'AccessDeniedException', 403)

            # The second team has its own process, database and token, and no file.
            assert other.client('artifact').list_reports()['reports'] == []
            refused(lambda: other.client('artifact').get_report_metadata(reportId=REPORT_A), 'ResourceNotFoundException', 404)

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
                page.get_by_role('button', name=re.compile('^Catalog service')).click()
                page.get_by_role('option', name=re.compile('^AWS Artifact')).click()
                expect(page.get_by_text('Synthetic fixture report A', exact=True)).to_be_visible()
                expect(page.get_by_text('Synthetic fixture agreement', exact=True)).to_be_visible()
                page.get_by_role('radio', name=REPORT_A).check()
                expect(page.get_by_text('Report metadata: ' + REPORT_A)).to_be_visible()
                expect(page.get_by_text('arn:aws:artifact:us-east-1::report/' + REPORT_A + ':3', exact=True)).to_be_visible()
                expect(page.get_by_text('2026-07-01T09:30:00.125Z', exact=True)).to_be_visible()
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                if os.environ.get('ARTIFACT_SCREENSHOT'):
                    page.screenshot(path=os.environ['ARTIFACT_SCREENSHOT'], full_page=True)
                page.set_viewport_size({'width': 390, 'height': 844})
                expect(page.get_by_text('Report metadata: ' + REPORT_A)).to_be_visible()
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                reference = ctx.new_page()
                reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=artifact')
                expect(reference.get_by_text('ListReports', exact=True).first).to_be_visible()
                expect(reference.get_by_text('GetReportMetadata', exact=True).first).to_be_visible()
                assert not outside and not errors, (outside, errors)
                ctx.close()

            # The same file after a restart continues a token issued before it.
            sdk.put_account_settings(notificationSubscriptionStatus='SUBSCRIBED')
            team.stop()
            team.start(flags)
            sdk = team.client('artifact')
            assert [r['id'] for r in sdk.list_reports(maxResults=2, nextToken=first['nextToken'])['reports']] == [REPORT_C]
            assert sdk.get_account_settings()['accountSettings']['notificationSubscriptionStatus'] == 'SUBSCRIBED'
            # Without the file nothing is served, and the stored setting stays.
            team.stop()
            team.start()
            sdk = team.client('artifact')
            assert sdk.list_reports()['reports'] == [] and sdk.list_customer_agreements()['customerAgreements'] == []
            refused(lambda: sdk.list_reports(nextToken=first['nextToken']), 'ValidationException', 400)
            assert sdk.put_account_settings(notificationSubscriptionStatus='NOT_SUBSCRIBED')['accountSettings']['notificationSubscriptionStatus'] == 'NOT_SUBSCRIBED'
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('Artifact synthetic reports and agreements: SDK pages, metadata, IAM allow and deny, second team, console, restart with and without the file passed.')


if __name__ == '__main__':
    main()
