"""Drive Data Lifecycle Manager policies and the simulator schedule read against the built binary.

No slot passes while it runs: the script checks policies, refusals, the schedule
evaluation against the real clock, a restart, and cleanup.
"""
from datetime import datetime, timedelta, timezone
import json
import tempfile
import urllib.error
import urllib.request

from botocore.exceptions import ClientError
from aws_catalog import Team

ROLE = 'arn:aws:iam::000000000000:role/AWSDataLifecycleManagerDefaultRole'


def details(create):
    return {'PolicyType': 'EBS_SNAPSHOT_MANAGEMENT', 'ResourceTypes': ['VOLUME'],
            'TargetTags': [{'Key': 'backup', 'Value': 'daily'}],
            'Schedules': [{'Name': 'daily', 'CreateRule': create, 'RetainRule': {'Count': 7}}]}


def evaluate(team, policy, region='us-east-1', count=3):
    url = f"{team.endpoint}/_simulator/v1/dlm/schedules?region={region}&policy={policy}&count={count}"
    request = urllib.request.Request(url, headers={'X-Simulator-Token': team.token})
    with urllib.request.urlopen(request, timeout=5) as response:
        return json.loads(response.read())


def status_of(team, policy, region='us-east-1'):
    try:
        evaluate(team, policy, region)
    except urllib.error.HTTPError as error:
        return error.code
    return 200


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            dlm = team.client('dlm')
            start = datetime.now(timezone.utc) + timedelta(minutes=90)
            clock = start.strftime('%H:%M')
            policy = dlm.create_lifecycle_policy(ExecutionRoleArn=ROLE, Description='daily', State='ENABLED',
                PolicyDetails=details({'Interval': 24, 'IntervalUnit': 'HOURS', 'Times': [clock]}))['PolicyId']
            cron = dlm.create_lifecycle_policy(ExecutionRoleArn=ROLE, Description='weekdays', State='ENABLED',
                PolicyDetails=details({'CronExpression': 'cron(30 18 ? * MON-FRI *)'}))['PolicyId']
            for refused in (
                {'Interval': 24, 'IntervalUnit': 'HOURS'},
                {'CronExpression': 'cron(0/30 * * * ? *)'},
                {'Interval': 5, 'IntervalUnit': 'HOURS', 'Times': [clock]},
            ):
                try:
                    dlm.create_lifecycle_policy(ExecutionRoleArn=ROLE, Description='refused', State='ENABLED', PolicyDetails=details(refused))
                except ClientError as error:
                    assert error.response['Error']['Code'] == 'InvalidRequestException', error
                else:
                    raise AssertionError('accepted a schedule the simulator cannot evaluate')
            assert len(dlm.get_lifecycle_policies()['Policies']) == 2

            now = datetime.now(timezone.utc)
            view = evaluate(team, policy)
            assert view['executes'] is True and view['state'] == 'ENABLED' and view['schedules'][0]['windowMinutes'] == 60 and not view['schedules'][0]['horizonReached']
            first = [datetime.fromisoformat(t.replace('Z', '+00:00')) for t in view['schedules'][0]['occurrences']]
            assert len(first) == 3 and first[0] > now - timedelta(seconds=5) and first[0] <= now + timedelta(hours=24, seconds=5), first
            assert all(t.strftime('%H:%M') == clock for t in first) and first[1] - first[0] == timedelta(days=1)
            weekdays = [datetime.fromisoformat(t.replace('Z', '+00:00')) for t in evaluate(team, cron)['schedules'][0]['occurrences']]
            assert all(t.weekday() < 5 and t.strftime('%H:%M') == '18:30' for t in weekdays), weekdays

            dlm.update_lifecycle_policy(PolicyId=policy, State='DISABLED')
            assert evaluate(team, policy)['schedules'] == []
            dlm.update_lifecycle_policy(PolicyId=policy, State='ENABLED')
            assert status_of(team, policy, 'ap-northeast-1') == 404

            team.stop()
            team.start()
            dlm = team.client('dlm')
            assert evaluate(team, policy)['schedules'][0]['occurrences'][0].endswith('Z')
            assert dlm.get_lifecycle_policy(PolicyId=policy)['Policy']['PolicyDetails']['Schedules'][0]['CreateRule']['Times'] == [clock]

            dlm.delete_lifecycle_policy(PolicyId=policy)
            assert status_of(team, policy) == 404 and status_of(team, cron) == 200
            dlm.delete_lifecycle_policy(PolicyId=cron)
            assert dlm.get_lifecycle_policies()['Policies'] == []
        finally:
            if team.process:
                team.stop()
    print('DLM policies, refusals, schedule evaluation, Region isolation, restart and cleanup passed.')


if __name__ == '__main__':
    main()
