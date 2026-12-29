"""S2-06 native SDK lifecycle on two isolated local simulator states."""
from contextlib import ExitStack
from datetime import datetime, timedelta, timezone
from pathlib import Path
import sys
import tempfile

from botocore.config import Config

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused


POLICY = "/_simulator/v1/iam/principals/parity-metrics/policy"
TABLE = "practice-units"
PLAN = dict(ScalingPlanName="training", ScalingPlanVersion=1)
GROUP = dict(logGroupName="practice")
STREAM = dict(**GROUP, logStreamName="worker")
METRIC = dict(Namespace="Parity/Training", MetricName="Work", Unit="Count")


def instructions(n):
    return [dict(ServiceNamespace="dynamodb", ResourceId="table/" + TABLE,
                 ScalableDimension="dynamodb:table:ReadCapacityUnits",
                 MinCapacity=n, MaxCapacity=20, TargetTrackingConfigurations=[dict(
                     PredefinedScalingMetricSpecification=dict(
                         PredefinedScalingMetricType="DynamoDBReadCapacityUtilization"),
                     TargetValue=70.0)])]


def setup(call, ddb, start, n):
    ddb.create_table(TableName=TABLE, AttributeDefinitions=[dict(AttributeName="id", AttributeType="S")],
                     KeySchema=[dict(AttributeName="id", KeyType="HASH")], BillingMode="PROVISIONED",
                     ProvisionedThroughput=dict(ReadCapacityUnits=1, WriteCapacityUnits=2))
    response = call("autoscaling-plans", "create_scaling_plan", ScalingPlanName=PLAN["ScalingPlanName"],
                    ApplicationSource=dict(TagFilters=[dict(Key="app", Values=["training"])]),
                    ScalingInstructions=instructions(2))
    assert response["ScalingPlanVersion"] == 1
    assert capacity(ddb) == 2
    call("autoscaling-plans", "update_scaling_plan", **PLAN, ScalingInstructions=instructions(n))
    assert capacity(ddb) == n

    call("logs", "create_log_group", **GROUP)
    call("logs", "create_log_stream", **STREAM)
    call("logs", "put_log_events", **STREAM, logEvents=[
        dict(timestamp=int(start.timestamp()) * 1000 + i, message=f"{n}: task {i}") for i in range(2)])
    call("cloudwatch", "put_metric_data", Namespace=METRIC["Namespace"], MetricData=[
        dict(MetricName="Work", Unit="Count", Value=n + i, Timestamp=start + timedelta(seconds=i))
        for i in range(2)])
    # An inactive metric gives a deterministic missing-data evaluation, even
    # when different replay processes start on opposite sides of a minute.
    call("cloudwatch", "put_metric_alarm", AlarmName="waiting", AlarmDescription=f"team {n}",
         Namespace=METRIC["Namespace"], MetricName="Idle", Unit="Count", Statistic="Sum",
         Period=60, EvaluationPeriods=1, Threshold=2, ComparisonOperator="GreaterThanThreshold")


def capacity(ddb):
    return ddb.describe_table(TableName=TABLE)["Table"]["ProvisionedThroughput"]["ReadCapacityUnits"]


def read(call, ddb, start, n, reopen):
    assert capacity(ddb) == n
    plan, = call("autoscaling-plans", "describe_scaling_plans")["ScalingPlans"]
    assert plan["ScalingPlanName"] == "training" and plan["ScalingInstructions"][0]["MinCapacity"] == n
    resource, = call("autoscaling-plans", "describe_scaling_plan_resources", **PLAN)["ScalingPlanResources"]
    assert resource["ResourceId"] == "table/" + TABLE and resource["ScalingStatusCode"] == "PartiallyActive"

    group, = call("logs", "describe_log_groups")["logGroups"]
    assert group["logGroupName"] == GROUP["logGroupName"]
    stream, = call("logs", "describe_log_streams", **GROUP)["logStreams"]
    assert stream["logStreamName"] == STREAM["logStreamName"]
    page = call("logs", "get_log_events", **STREAM, startFromHead=True)
    assert [e["message"] for e in page["events"]] == [f"{n}: task {i}" for i in range(2)]
    assert stream["lastIngestionTime"] == page["events"][-1]["ingestionTime"]
    assert page["nextForwardToken"] and page["nextBackwardToken"]

    result = call("cloudwatch", "get_metric_statistics", **METRIC, StartTime=start,
                  EndTime=start + timedelta(minutes=1), Period=60, Statistics=["Sum", "SampleCount"])
    point, = result["Datapoints"]
    assert point["Timestamp"] == start and point["Sum"] == 2 * n + 1 and point["SampleCount"] == 2
    if not reopen:
        return
    alarm, = call("cloudwatch", "describe_alarms", AlarmNames=["waiting"])["MetricAlarms"]
    assert alarm["AlarmDescription"] == f"team {n}" and alarm["StateValue"] == "INSUFFICIENT_DATA"


def cleanup(call, ddb):
    call("cloudwatch", "delete_alarms", AlarmNames=["waiting"])
    assert not call("cloudwatch", "describe_alarms")["MetricAlarms"]
    call("logs", "delete_log_stream", **STREAM)
    call("logs", "delete_log_group", **GROUP)
    assert not call("logs", "describe_log_groups")["logGroups"]
    call("autoscaling-plans", "delete_scaling_plan", **PLAN)
    assert not call("autoscaling-plans", "describe_scaling_plans")["ScalingPlans"]
    ddb.delete_table(TableName=TABLE)


def run(team, start, n, reopen):
    team.start()
    try:
        if not reopen:
            team.control("PUT", POLICY, {"Version": "2012-10-17", "Statement": [
                {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
        token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-metrics"})["AccessToken"]
        with ExitStack() as stack:
            config = Config(proxies={}, disable_request_compression=True)

            def client(name, principal=None):
                sdk = team.client(name, principal, config=config)
                stack.callback(sdk.close)
                return sdk

            ddb = client("dynamodb")
            clients = {name: (client(name), client(name, token))
                       for name in ("cloudwatch", "logs", "autoscaling-plans")}

            def call(name, method, **kwargs):
                operator, denied = clients[name]
                code = "AccessDenied" if name == "cloudwatch" else "AccessDeniedException"
                refused(code, lambda: getattr(denied, method)(**kwargs), 403)
                return getattr(operator, method)(**kwargs)
            if not reopen:
                setup(call, ddb, start, n)
            read(call, ddb, start, n, reopen)
            if reopen:
                cleanup(call, ddb)
                team.control("DELETE", POLICY)
    finally:
        team.stop()


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    start = datetime.now(timezone.utc).replace(second=0, microsecond=0) - timedelta(minutes=5)
    teams = [(Team(a), 5), (Team(b), 8)]
    for reopen in (False, True):
        for team, n in teams:
            run(team, start, n, reopen)
