"""Operator-supplied synthetic AWS Health events for the end-to-end runs.

The simulator has no events of its own. These are fixture data, not AWS events.
Times are relative to the real clock of the run, so the status the simulator
derives from them is known: OPEN started an hour ago and has not ended,
UPCOMING starts in two days, and FOREIGN belongs to another account.
"""
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import tempfile

ACCOUNT = '000000000000'
OTHER = '111111111111'
OPEN = 'arn:aws:health:us-east-1::event/EC2/AWS_EC2_OPERATIONAL_ISSUE/AWS_EC2_OPERATIONAL_ISSUE_FIXTURE'
UPCOMING = 'arn:aws:health:ap-northeast-1::event/RDS/AWS_RDS_MAINTENANCE_SCHEDULED/AWS_RDS_MAINTENANCE_SCHEDULED_FIXTURE'
FOREIGN = 'arn:aws:health:us-east-1::event/EC2/AWS_EC2_OPERATIONAL_ISSUE/AWS_EC2_OPERATIONAL_ISSUE_FOREIGN'


def stamp(delta):
    return (datetime.now(timezone.utc) + delta).strftime('%Y-%m-%dT%H:%M:%SZ')


def events():
    hour = timedelta(hours=1)
    return {
        'eventTypes': [
            {'service': 'EC2', 'code': 'AWS_EC2_OPERATIONAL_ISSUE', 'category': 'issue', 'actionability': 'INFORMATIONAL', 'personas': ['OPERATIONS']},
            {'service': 'RDS', 'code': 'AWS_RDS_MAINTENANCE_SCHEDULED', 'category': 'scheduledChange', 'actionability': 'ACTION_REQUIRED'},
        ],
        'events': [
            {'arn': OPEN, 'availabilityZone': 'us-east-1a', 'startTime': stamp(-hour), 'lastUpdatedTime': stamp(-hour),
             'eventScopeCode': 'PUBLIC', 'description': 'Synthetic fixture issue', 'metadata': {'fixture': 'yes'},
             'entities': [{'entityValue': 'i-0fixture00000001', 'awsAccountId': ACCOUNT, 'statusCode': 'IMPAIRED', 'lastUpdatedTime': stamp(-hour)},
                          {'entityValue': 'i-0fixture00000002', 'awsAccountId': OTHER, 'statusCode': 'IMPAIRED', 'lastUpdatedTime': stamp(-hour)}]},
            {'arn': UPCOMING, 'startTime': stamp(48 * hour), 'endTime': stamp(50 * hour), 'lastUpdatedTime': stamp(-2 * hour),
             'eventScopeCode': 'ACCOUNT_SPECIFIC', 'affectedAccounts': [ACCOUNT], 'description': 'Synthetic fixture maintenance',
             'entities': [{'entityValue': 'fixture-db', 'awsAccountId': ACCOUNT, 'statusCode': 'PENDING', 'lastUpdatedTime': stamp(-2 * hour)}]},
            {'arn': FOREIGN, 'startTime': stamp(-hour), 'lastUpdatedTime': stamp(-hour),
             'eventScopeCode': 'ACCOUNT_SPECIFIC', 'affectedAccounts': [OTHER]},
        ],
    }


@contextmanager
def events_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-health-') as directory:
        path = Path(directory) / 'events.json'
        path.write_text(json.dumps(events()))
        yield ('--health-events-file', str(path))
