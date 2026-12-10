"""Drive the CloudTrail event history and trail logging state of the built simulator with boto3."""
import datetime
import json
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team


def code(call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        return error.response['Error']['Code']
    raise AssertionError('the call was not refused')


def names(events):
    return [event['EventName'] for event in events]


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            trail = team.client('cloudtrail')
            assert trail.lookup_events()['Events'] == [], 'a new team starts with an empty event history'
            arn = trail.create_trail(Name='e2e-audit', S3BucketName='e2e-audit-logs')['TrailARN']
            created = trail.get_trail_status(Name='e2e-audit')
            assert created['IsLogging'] is False and 'StartLoggingTime' not in created
            trail.start_logging(Name='e2e-audit')
            status = trail.get_trail_status(Name=arn)
            assert status['IsLogging'] is True and isinstance(status['StartLoggingTime'], datetime.datetime) and 'StopLoggingTime' not in status
            assert code(trail.create_trail, Name='e2e-audit', S3BucketName='e2e-audit-logs') == 'TrailAlreadyExistsException'
            assert code(trail.start_logging, Name='missing-trail') == 'TrailNotFoundException'
            # Another catalog service of the same team is recorded too.
            team.client('config').list_stored_queries()

            events = trail.lookup_events()['Events']
            assert names(events) == ['ListStoredQueries', 'StartLogging', 'CreateTrail', 'GetTrailStatus', 'StartLogging', 'GetTrailStatus', 'CreateTrail', 'LookupEvents'], names(events)
            failed = [event for event in events if event['EventName'] == 'CreateTrail']
            assert len(failed) == 2
            record = json.loads(failed[0]['CloudTrailEvent'])
            assert record['errorCode'] == 'TrailAlreadyExistsException' and record['requestParameters'] is None and record['responseElements'] is None
            assert record['eventSource'] == 'cloudtrail.amazonaws.com' and record['awsRegion'] == 'us-east-1' and record['userIdentity']['accessKeyId'] == 'TCSIMCATALOG'
            assert 'Boto3' in record['userAgent'] and record['sourceIPAddress'] == '127.0.0.1'
            assert 'e2e-audit-logs' not in json.dumps(events, default=str), 'request parameters are not recorded'
            assert isinstance(failed[0]['EventTime'], datetime.datetime) and failed[0]['AccessKeyId'] == 'TCSIMCATALOG' and failed[0]['Resources'] == []

            def attribute(key, value):
                return trail.lookup_events(LookupAttributes=[{'AttributeKey': key, 'AttributeValue': value}])['Events']
            assert names(attribute('EventName', 'StartLogging')) == ['StartLogging', 'StartLogging']
            assert names(attribute('EventSource', 'config.amazonaws.com')) == ['ListStoredQueries']
            assert names(attribute('EventId', failed[0]['EventId'])) == ['CreateTrail']
            assert set(names(attribute('ReadOnly', 'false'))) == {'CreateTrail', 'StartLogging'}
            assert code(trail.lookup_events, LookupAttributes=[{'AttributeKey': 'ResourceName', 'AttributeValue': 'e2e-audit'}]) == 'InvalidLookupAttributesException'
            now = datetime.datetime.now(datetime.timezone.utc)
            assert code(trail.lookup_events, StartTime=now, EndTime=now - datetime.timedelta(hours=1)) == 'InvalidTimeRangeException'
            assert trail.lookup_events(EndTime=now - datetime.timedelta(days=1))['Events'] == []
            assert trail.lookup_events(StartTime=now - datetime.timedelta(hours=1), EndTime=now + datetime.timedelta(hours=1))['Events']

            # Pagination through the SDK paginator returns every event once.
            pages = list(trail.get_paginator('lookup_events').paginate(PaginationConfig={'PageSize': 3}))
            listed = [event['EventId'] for page in pages for event in page['Events']]
            assert len(pages) > 2 and len(listed) == len(set(listed)) and all(len(page['Events']) <= 3 for page in pages)
            assert code(trail.lookup_events, NextToken='not-a-token') == 'InvalidNextTokenException'

            # Regions and teams are isolated.
            tokyo = team.client('cloudtrail', region='ap-northeast-1')
            assert tokyo.lookup_events()['Events'] == []
            assert code(tokyo.get_trail_status, Name='e2e-audit') == 'TrailNotFoundException'
            assert names(tokyo.lookup_events()['Events']) == ['GetTrailStatus', 'LookupEvents']
            assert other.client('cloudtrail').lookup_events()['Events'] == []
            assert other.client('cloudtrail').list_trails()['Trails'] == []

            before = [event['EventId'] for event in attribute('EventName', 'CreateTrail')]
            team.stop()
            team.start()
            trail = team.client('cloudtrail')
            assert trail.get_trail_status(Name='e2e-audit')['IsLogging'] is True
            after = trail.lookup_events(LookupAttributes=[{'AttributeKey': 'EventName', 'AttributeValue': 'CreateTrail'}])['Events']
            assert [event['EventId'] for event in after] == before, 'the event history survives a restart'
            trail.stop_logging(Name=arn)
            status = trail.get_trail_status(Name='e2e-audit')
            assert status['IsLogging'] is False and status['StopLoggingTime'] >= status['StartLoggingTime']
            trail.delete_trail(Name='e2e-audit')
            assert trail.list_trails()['Trails'] == []
            assert code(trail.get_trail_status, Name=arn) == 'TrailNotFoundException'
        finally:
            other.stop()
            team.stop()
    print('CloudTrail event capture, lookup attributes, time range, pagination, logging state, Region and team isolation, restart and cleanup passed.')


if __name__ == '__main__':
    main()
