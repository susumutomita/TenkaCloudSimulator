"""Read three native security changes from the CloudTrail event history of the built simulator.

A local identity changes Lambda code, an IAM access key and an S3 public access
setting with boto3. The SDK and the console then read the same events, also
after a restart. So does an SDK that only signs, with the operator's profile or
a role session. Another team and an identity without permission read none.
"""
import io
import json
import os
import re
import shutil
import tempfile
import zipfile

from botocore.config import Config
from playwright.sync_api import expect, sync_playwright

from aws_catalog import Team, refused

REGION = 'us-east-1'
CODE = "def handler(event, context):\n    return 'code-stays-out-of-the-history'\n"
SETTINGS = {'BlockPublicAcls': True, 'IgnorePublicAcls': True, 'BlockPublicPolicy': False, 'RestrictPublicBuckets': False}


def archive(source):
    data = io.BytesIO()
    with zipfile.ZipFile(data, 'w') as package:
        package.writestr('index.py', source)
    return data.getvalue()


def identity(team, name, *actions):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': list(actions), 'Resource': '*'}]})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def s3(team, token=None):
    return team.client('s3', token, config=Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required',
                                                    response_checksum_validation='when_required'))


def history(team, token):
    return read(team.client('cloudtrail', token))


def read(client):
    """The native events, oldest first, without the lookups themselves."""
    pages = client.get_paginator('lookup_events').paginate(PaginationConfig={'PageSize': 2})
    events = [event for page in pages for event in page['Events']]
    return [event for event in reversed(events) if event['EventSource'] != 'cloudtrail.amazonaws.com']


def signed(team, name, key, secret, session=None):
    """An SDK client as the AWS CLI is one: its signature is all that identifies it."""
    return team.sdk.client(name, endpoint_url=team.endpoint, region_name=REGION, aws_access_key_id=key, aws_secret_access_key=secret,
                           aws_session_token=session, config=Config(retries={'max_attempts': 0}))


def assumed(team, role, *actions):
    """The CloudTrail client of a role session, started with the operator's profile."""
    iam = signed(team, 'iam', 'TCSIMOPERATOR', team.token)
    trust = {'Version': '2012-10-17', 'Statement': {'Effect': 'Allow', 'Action': 'sts:AssumeRole', 'Principal': {'AWS': 'arn:aws:iam::999999999999:root'}}}
    arn = iam.create_role(RoleName=role, AssumeRolePolicyDocument=json.dumps(trust))['Role']['Arn']
    iam.put_role_policy(RoleName=role, PolicyName='exercise', PolicyDocument=json.dumps(
        {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': list(actions), 'Resource': '*'}]}))
    session = signed(team, 'sts', 'TCSIMOPERATOR', team.token).assume_role(RoleArn=arn, RoleSessionName='drill')['Credentials']
    return signed(team, 'cloudtrail', session['AccessKeyId'], session['SecretAccessKey'], session['SessionToken'])


def check_signed(team, other, token):
    """A signature is enough to look events up, and for nothing else in CloudTrail."""
    operator = signed(team, 'cloudtrail', 'TCSIMOPERATOR', team.token)
    responder = assumed(team, 'responder', 'cloudtrail:*')
    events = history(team, token)
    for client in (operator, responder):
        assert read(client) == events
        refused('UnsupportedOperation', lambda: client.describe_trails(), 400)
    refused('AccessDeniedException', lambda: assumed(team, 'outsider', 's3:*').lookup_events(), 403)
    refused('UnrecognizedClientException', lambda: signed(other, 'cloudtrail', 'TCSIMOPERATOR', team.token).lookup_events(), 403)


def prepare(team):
    team.control('PUT', '/_simulator/v1/iam/principals/executor/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'ssm:GetParameter', 'Resource': '*'}]})
    team.client('lambda').create_function(FunctionName='checkout', Runtime='python3.12', Handler='index.handler',
                                          Role='arn:aws:iam::000000000000:role/executor', Code={'ZipFile': archive("def handler(event, context):\n    return 1\n")})
    s3(team).create_bucket(Bucket='practice-records')
    team.client('iam').create_user(UserName='deployer')
    return team.client('iam').create_access_key(UserName='deployer')['AccessKey']


def change(team, token, key):
    """The three changes, each with the request ID and the values its event has to hold."""
    code = team.client('lambda', token).update_function_code(FunctionName='checkout', ZipFile=archive(CODE))
    status = team.client('iam', token).update_access_key(UserName='deployer', AccessKeyId=key['AccessKeyId'], Status='Inactive')
    public = s3(team, token).put_public_access_block(Bucket='practice-records', PublicAccessBlockConfiguration=SETTINGS)
    return [
        (code, 'lambda.amazonaws.com', 'UpdateFunctionCode20150331v2', {'functionName': 'checkout'}, {'AWS::Lambda::Function': 'checkout'}),
        (status, 'iam.amazonaws.com', 'UpdateAccessKey', {'userName': 'deployer', 'accessKeyId': key['AccessKeyId'], 'status': 'Inactive'},
         {'AWS::IAM::User': 'deployer', 'AWS::IAM::AccessKey': key['AccessKeyId']}),
        (public, 's3.amazonaws.com', 'PutBucketPublicAccessBlock', {'bucketName': 'practice-records', 'PublicAccessBlockConfiguration': SETTINGS},
         {'AWS::S3::Bucket': 'practice-records'}),
    ]


def check_events(events, changes):
    assert len(events) == len(changes), [event['EventName'] for event in events]
    for event, (response, source, name, parameters, resources) in zip(events, changes):
        record = json.loads(event['CloudTrailEvent'])
        assert (event['EventSource'], event['EventName'], event['Username'], event['ReadOnly']) == (source, name, 'defender', 'false'), event
        assert {item['ResourceType']: item['ResourceName'] for item in event['Resources']} == resources, event
        assert record['requestParameters'] == parameters and record['awsRegion'] == REGION and record['eventID'] == event['EventId'], record
        assert record['requestID'] == response['ResponseMetadata']['RequestId'], (record, response['ResponseMetadata'])
        assert record['userIdentity']['type'] == 'Unknown' and 'arn' not in record['userIdentity'] and 'errorCode' not in record, record


def check_console(team, token, events, trails):
    """Read the events in a browser that is signed in with the given token only."""
    with sync_playwright() as playwright:
        browser = playwright.chromium.launch(executable_path=os.environ.get('CHROMIUM_EXECUTABLE') or shutil.which('chromium'), args=['--no-sandbox'])
        try:
            page = browser.new_page(viewport={'width': 1680, 'height': 1000})
            page.route('**/*', lambda route: route.continue_() if route.request.url.startswith(team.endpoint + '/') else route.abort())
            page.goto(team.endpoint + '/_simulator/console/')
            page.get_by_label('Access token', exact=True).fill(token)
            page.get_by_role('button', name='Open sandbox', exact=True).click()
            page.get_by_role('button', name='Services', exact=True).click()
            page.get_by_role('menuitem', name='CloudTrail', exact=True).click()
            table = page.get_by_role('table', name='Event history', exact=True)
            for event in events:
                row = table.get_by_role('row').filter(has_text=event['EventId'])
                expect(row).to_have_count(1)
                for value in (event['EventName'], event['EventSource'], event['Username'], *(item['ResourceName'] for item in event['Resources']),
                              *(item['ResourceType'] for item in event['Resources'])):
                    expect(row.get_by_text(value, exact=True)).to_be_visible()
            # The identity that may only look up events is told that it cannot list trails.
            expect(page.get_by_text('Could not load trails', exact=True)).to_have_count(0 if trails else 1)
            page.get_by_role('button', name=re.compile('^Lookup attribute')).click()
            page.get_by_role('option', name='EventName', exact=True).click()
            page.get_by_label('Attribute value', exact=True).fill('PutBucketPublicAccessBlock')
            page.get_by_role('button', name='Look up events', exact=True).click()
            expect(table.get_by_role('row')).to_have_count(2)
            expect(table.get_by_role('row').nth(1)).to_contain_text(events[-1]['EventId'])
            page.get_by_role('region', name='Event history', exact=True).or_(table).first.scroll_into_view_if_needed()
            if os.environ.get('SCREENSHOT'):
                page.screenshot(path=os.environ['SCREENSHOT'], full_page=True)
        finally:
            browser.close()


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            key = prepare(team)
            auditor = identity(team, 'auditor', 'cloudtrail:LookupEvents')
            defender = identity(team, 'defender', 'lambda:UpdateFunctionCode', 'iam:UpdateAccessKey', 's3:PutBucketPublicAccessBlock')
            assert history(team, auditor) == [], 'the preparation is not recorded'
            changes = change(team, defender, key)
            events = history(team, auditor)
            check_events(events, changes)

            # Object requests are data events. They are in no event history.
            storage = s3(team)
            storage.put_object(Bucket='practice-records', Key='report.txt', Body=b'object-content')
            assert storage.get_object(Bucket='practice-records', Key='report.txt')['Body'].read() == b'object-content'
            storage.delete_object(Bucket='practice-records', Key='report.txt')
            assert history(team, auditor) == events

            stored = json.dumps(events, default=str)
            for secret in ('code-stays-out-of-the-history', key['SecretAccessKey'], 'object-content', defender, team.token, 'Signature='):
                assert secret not in stored, 'the event history holds a value that must stay out'

            refused('AccessDeniedException', lambda: team.client('cloudtrail', defender).lookup_events(), 403)
            foreign = identity(other, 'auditor', 'cloudtrail:LookupEvents')
            assert history(other, foreign) == [], 'another team reads its own history only'
            refused('401', lambda: other.client('cloudtrail', auditor).lookup_events(), 401)

            # A refused change is one more event, and changes nothing.
            refused('AccessDeniedException', lambda: team.client('lambda', auditor).update_function_code(FunctionName='checkout', ZipFile=archive(CODE)), 403)
            denied = history(team, auditor)
            assert denied[:3] == events and len(denied) == 4 and denied[3]['Username'] == 'auditor'
            assert json.loads(denied[3]['CloudTrailEvent'])['errorCode'] == 'AccessDeniedException'

            check_console(team, team.token, events, trails=True)
            check_console(team, auditor, events, trails=False)
            team.stop()
            team.start()
            auditor = team.control('POST', '/_simulator/v1/access', {'Principal': 'auditor'})['AccessToken']
            assert history(team, auditor) == denied, 'the event history survives a restart'
            check_console(team, auditor, events, trails=False)
            check_signed(team, other, auditor)
        finally:
            other.stop()
            team.stop()
    print('CloudTrail native events: three changes, one refusal, SDK, signed SDK and console, secrets, S3 data events, two teams and restart passed.')


if __name__ == '__main__':
    main()
