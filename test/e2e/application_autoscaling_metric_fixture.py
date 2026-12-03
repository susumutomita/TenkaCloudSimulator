"""Feed a registered target two real CloudWatch samples after policy creation."""
from datetime import datetime, timedelta, timezone
import time


def future_schedule():
    tomorrow = datetime.now(timezone.utc) + timedelta(days=1)
    return tomorrow.strftime('at(%Y-%m-%dT%H:%M:%S)')


def observe_target_tracking(team, table, table_id, namespace, name):
    cloudwatch, dynamo = team.client('cloudwatch'), team.client('dynamodb')

    def sample():
        observed = datetime.now(timezone.utc)
        cloudwatch.put_metric_data(Namespace=namespace, MetricData=[{
            'MetricName': name, 'Dimensions': [{'Name': 'TableName', 'Value': table}],
            'Timestamp': observed, 'Unit': 'Percent', 'Value': 100.0,
        }])
        return observed.replace(second=0, microsecond=0)

    def capacity():
        row = dynamo.describe_table(TableName=table)['Table']
        assert row['TableId'] == table_id
        assert row['ProvisionedThroughput']['WriteCapacityUnits'] == 6
        return row['ProvisionedThroughput']['ReadCapacityUnits']

    assert capacity() == 5
    # Send only observations made after the actual policy was registered. Wait
    # for the next UTC minute before sending a second independent observation.
    first = sample()
    boundary = first + timedelta(minutes=1, seconds=1)
    time.sleep(max(0, (boundary - datetime.now(timezone.utc)).total_seconds()))
    assert capacity() == 5
    second = sample()
    assert second == first + timedelta(minutes=1)
    deadline = time.monotonic() + 70
    while time.monotonic() < deadline:
        units = capacity()
        if units == 8:
            return
        assert units == 5, units
        time.sleep(1)
    raise AssertionError('Native DynamoDB capacity did not reach 8 after two completed metric minutes.')
