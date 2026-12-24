"""Drive Entity Resolution record matching and matching jobs through boto3, the
console, Scalar, a client that gives up, a second team and a restart.

Run by hand against dist/tenkacloud-simulator (CI does not run this script; the
catalog fixture runs through aws_catalog_fixtures.py). Needs boto3, playwright
and a Chromium binary (CHROMIUM_EXECUTABLE; CHROMIUM_NO_SANDBOX=1 when running as root).
"""
import csv
import io
import json
import os
from pathlib import Path
import re
import tempfile
import time
from urllib.parse import urlsplit

from botocore.config import Config
from botocore.exceptions import ClientError, ReadTimeoutError
from playwright.sync_api import expect, sync_playwright
from aws_catalog import Team

TABLE = 'arn:aws:glue:us-east-1:000000000000:table/crm/customers'
ROLE = 'arn:aws:iam::000000000000:role/entity-resolution'


def choose(page, label, option, exact=True):
    page.get_by_role('button', name=re.compile('^' + re.escape(label))).click()
    name = option if exact else re.compile('^' + re.escape(option))
    page.get_by_role('option', name=name, exact=exact or None).first.click()


S3 = Config(request_checksum_calculation='when_required', response_checksum_validation='when_required')
ROWS = 'id,email,phone\nt1, a@example.com ,\nt2,b@example.com,555 0199\nt3,,555-0199\n,missing@example.com,\n'


def job_inputs(team):
    """A role that trusts the service, the input table's data and the output bucket."""
    iam, s3, glue = team.client('iam'), team.client('s3', config=S3), team.client('glue')
    iam.create_role(RoleName='entity-resolution', AssumeRolePolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Principal': {'Service': 'entityresolution.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}))
    iam.put_role_policy(RoleName='entity-resolution', PolicyName='s3', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': 's3:ListBucket', 'Resource': 'arn:aws:s3:::crm-data'},
        {'Effect': 'Allow', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::crm-data/customers/*'},
        {'Effect': 'Allow', 'Action': 's3:PutObject', 'Resource': 'arn:aws:s3:::results/out/*'}]}))
    s3.create_bucket(Bucket='crm-data')
    s3.create_bucket(Bucket='results')
    s3.put_object(Bucket='crm-data', Key='customers/part-1.csv', Body=ROWS.encode())
    glue.create_database(DatabaseInput={'Name': 'crm'})
    glue.create_table(DatabaseName='crm', TableInput={'Name': 'customers', 'Parameters': {'skip.header.line.count': '1'},
        'StorageDescriptor': {'Location': 's3://crm-data/customers/', 'Columns': [{'Name': n, 'Type': 'string'} for n in ('id', 'email', 'phone')],
                              'SerdeInfo': {'SerializationLibrary': 'org.apache.hadoop.hive.serde2.lazy.LazySimpleSerDe', 'Parameters': {'field.delim': ','}}}})
    return s3


def output(s3, job_id):
    body = s3.get_object(Bucket='results', Key=f'out/{job_id}/success/part-00000.csv')['Body'].read().decode()
    return list(csv.DictReader(io.StringIO(body)))


def record(sdk, record_id, **attrs):
    return sdk.generate_match_id(workflowName='people', records=[
        {'inputSourceARN': TABLE, 'uniqueId': record_id, 'recordAttributeMap': attrs}])['matchGroups'][0]


def main():
    with tempfile.TemporaryDirectory() as directory, sync_playwright() as pw:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('entityresolution')
            sdk.create_schema_mapping(schemaName='customers', mappedInputFields=[
                {'fieldName': 'id', 'type': 'UNIQUE_ID'},
                {'fieldName': 'email', 'type': 'EMAIL_ADDRESS', 'matchKey': 'email'},
                {'fieldName': 'phone', 'type': 'PHONE_NUMBER', 'matchKey': 'phone'}])
            workflow = sdk.create_matching_workflow(
                workflowName='people', inputSourceConfig=[{'inputSourceARN': TABLE, 'schemaName': 'customers', 'applyNormalization': True}],
                outputSourceConfig=[{'outputS3Path': 's3://results/out', 'output': [{'name': 'email'}]}],
                resolutionTechniques={'resolutionType': 'RULE_MATCHING', 'ruleBasedProperties': {
                    'attributeMatchingModel': 'ONE_TO_ONE', 'rules': [
                        {'ruleName': 'by-email', 'matchingKeys': ['email']},
                        {'ruleName': 'by-phone', 'matchingKeys': ['phone']}]}},
                roleArn=ROLE)['workflowArn']
            first = record(sdk, 'r1', email='A@Example.com', phone='555-0100')
            assert len(first['records']) == 1 and first['matchRule'] == ''
            # A matching job reads the Glue table from S3 with the workflow role.
            s3 = job_inputs(team)
            job = sdk.start_matching_job(workflowName='people')['jobId']
            got = sdk.get_matching_job(workflowName='people', jobId=job)
            assert got['status'] == 'SUCCEEDED' and got['metrics'] == {'inputRecords': 4, 'totalRecordsProcessed': 3, 'recordsNotProcessed': 1,
                                                                       'deleteRecordsProcessed': 0, 'matchIDs': 2}, got
            rows = {row['RecordId']: row for row in output(s3, job)}
            assert set(rows) == {'t1', 't2', 't3'} and rows['t1']['MatchID'] == first['matchId'] and rows['t1']['MatchRule'] == 'by-email', rows
            assert rows['t3']['MatchID'] == rows['t2']['MatchID'] != first['matchId'] and rows['t3']['MatchRule'] == 'by-phone', rows
            looked = sdk.get_match_id(workflowName='people', record={'phone': '(555) 019-9'}, applyNormalization=True)
            assert looked['matchId'] == rows['t2']['MatchID'] and looked['matchRule'] == 'by-phone', looked
            assert 'matchId' not in sdk.get_match_id(workflowName='people', record={'email': 'nobody@example.com'})
            deleted = sdk.batch_delete_unique_id(workflowName='people', inputSource=TABLE, uniqueIds=['t2', 'ghost'])
            # t2 founded its group: t3 keeps the group's match ID, so nothing is disconnected.
            assert deleted['status'] == 'COMPLETED' and deleted['deleted'] == [{'uniqueId': 't2'}] and deleted['disconnectedUniqueIds'] == [], deleted
            assert sdk.get_match_id(workflowName='people', record={'phone': '5550199'})['matchId'] == rows['t3']['MatchID']
            assert deleted['errors'] == [{'uniqueId': 'ghost', 'errorType': 'VALIDATION_ERROR'}], deleted
            # A client that gives up leaves either a finished job with its output or nothing.
            impatient = team.client('entityresolution', config=Config(read_timeout=0.001, retries={'max_attempts': 0}))
            try:
                impatient.start_matching_job(workflowName='people')
            except ReadTimeoutError:
                time.sleep(1)  # the server finishes the job it already received
            jobs = sdk.list_matching_jobs(workflowName='people')['jobs']
            assert all(j['status'] == 'SUCCEEDED' for j in jobs), jobs
            assert len(s3.list_objects_v2(Bucket='results', Prefix='out/')['Contents']) == len(jobs), jobs
            # A role that may not read the table fails the job and writes nothing.
            team.client('iam').delete_role_policy(RoleName='entity-resolution', PolicyName='s3')
            failed = sdk.get_matching_job(workflowName='people', jobId=sdk.start_matching_job(workflowName='people')['jobId'])
            assert failed['status'] == 'FAILED' and 'no policy' in failed['errorDetails']['errorMessage'], failed
            assert len(s3.list_objects_v2(Bucket='results', Prefix='out/')['Contents']) == len(jobs)
            # Another team has its own process, database and token.
            with tempfile.TemporaryDirectory() as other_directory:
                other = Team(other_directory)
                other.start()
                try:
                    assert other.token != team.token
                    assert other.client('entityresolution').list_matching_workflows()['workflowSummaries'] == []
                    try:
                        team.client('entityresolution', token=other.token).list_matching_workflows()
                        raise AssertionError('a token of another team was accepted')
                    except ClientError as error:
                        assert error.response['ResponseMetadata']['HTTPStatusCode'] in (401, 403), error.response
                finally:
                    other.stop()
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
                choose(page, 'Catalog service', 'AWS Entity Resolution', exact=False)
                choose(page, 'Matching workflow', 'people')
                choose(page, 'Input source', TABLE)
                page.get_by_label('Unique ID').fill('r2')
                page.get_by_label('Record attributes').fill('email= a@example.com \nphone=')
                page.get_by_role('button', name='Match record', exact=True).click()
                expect(page.get_by_text('by-email', exact=True).first).to_be_visible()
                expect(page.get_by_role('cell', name='r1', exact=True)).to_be_visible()
                expect(page.get_by_role('cell', name='r2', exact=True)).to_be_visible()
                # The jobs of the workflow, then a job started from the console.
                # The cell that selects a row has the name of the row, too.
                expect(page.get_by_role('cell', name=job, exact=True).filter(has_text=job)).to_be_visible()
                expect(page.get_by_role('cell', name='FAILED', exact=True)).to_be_visible()
                page.get_by_role('button', name='Start matching job', exact=True).click()
                expect(page.get_by_text('has no policy that allows S3 access').first).to_be_visible()
                page.get_by_role('row', name=re.compile(job)).get_by_role('radio').click()
                expect(page.get_by_role('cell', name='totalRecordsProcessed', exact=True)).to_be_visible()
                expect(page.get_by_role('cell', name='3', exact=True)).to_be_visible()
                page.set_viewport_size({'width': 390, 'height': 844})
                assert page.locator('html').evaluate('el=>el.scrollWidth<=window.innerWidth+1')
                reference = ctx.new_page()
                reference.goto(team.endpoint + '/_simulator/docs/catalog.html?api=entityresolution')
                reference.get_by_text('ListMatchingWorkflows', exact=True).first.click()
                reference.get_by_role('button', name='Test Request (get /matchingworkflows)', exact=True).click()
                expect(reference.get_by_text('X-Simulator-Service').first).to_be_visible()
                reference.wait_for_timeout(1000)
                with reference.expect_response(lambda r: urlsplit(r.url).path == '/matchingworkflows' and r.request.method == 'GET') as response:
                    reference.get_by_role('button', name=re.compile('^Send get request to ')).click()
                pending = response.value
                assert pending.status == 200 and any(w['workflowArn'] == workflow for w in pending.json()['workflowSummaries']), (pending.status, pending.request.headers, pending.text())
                assert not outside and not errors, (outside, errors)
                ctx.close()
            # The console record is the same one the SDK reads: it joined the first group, with the job's t1.
            joined = record(sdk, 'r2', email='ignored')
            assert [r['recordId'] for r in joined['records']] == ['r1', 't1', 'r2'] and joined['matchRule'] == 'by-email'
            team.stop()
            team.start()
            sdk = team.client('entityresolution')
            assert sdk.get_matching_job(workflowName='people', jobId=job)['status'] == 'SUCCEEDED'
            again = record(sdk, 'r3', phone='(555) 010-0')
            assert [r['recordId'] for r in again['records']] == ['r1', 't1', 'r2', 'r3'] and again['matchRule'] == 'by-phone'
            assert again['matchId'] == first['matchId']
            sdk.delete_matching_workflow(workflowName='people')
            sdk.delete_schema_mapping(schemaName='customers')
            assert not sdk.list_matching_workflows()['workflowSummaries'] and not sdk.list_schema_mappings()['schemaList']
        finally:
            team.stop()
    print('Entity Resolution schema, workflow, matching jobs, GetMatchId, BatchDeleteUniqueId, a client timeout, '
          'a second team, console match and jobs, Scalar list, restart and cleanup passed.')


if __name__ == '__main__':
    main()
