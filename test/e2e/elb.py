"""Elastic Load Balancing v2 native SDK acceptance against authenticated CLI processes.

Application load balancer -> HTTP listener -> Lambda target group -> saved-role
Python Lambda, with periodic health checks, participant IAM, two separate team
processes, native EC2 placement, restart persistence and cleanup. All clients use
their own simulator process and its numeric loopback endpoint.
"""
from contextlib import contextmanager
import io
import json
import os
import re
import shutil
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
import zipfile
from pathlib import Path

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError



@contextmanager
def running(directory):
    binary = Path(os.environ.get("SIMULATOR_BINARY", "dist/tenkacloud-simulator")).resolve(strict=True)
    directory.mkdir(exist_ok=True)
    # Preserve the original standalone Lambda regression: a copied executable
    # runs away from the repository with no runtime executables on PATH.
    with tempfile.TemporaryDirectory(prefix="elb-cli-") as scratch:
        standalone = Path(scratch) / "simulator"
        shutil.copyfile(binary, standalone)
        standalone.chmod(0o700)
        token_file = Path(scratch) / "token"
        args = [str(standalone), "--listen", "127.0.0.1:0", "--state", str(directory / "state.db"),
                "--token-file", str(token_file)]
        log_path = Path(scratch) / "cli.log"
        with log_path.open("w") as log, log_path.open() as readiness:
            process = subprocess.Popen(args, cwd=scratch, stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                                       env={**os.environ, "PATH": "/nonexistent"})
            try:
                deadline = time.monotonic() + 25
                while time.monotonic() < deadline and process.poll() is None:
                    readiness.seek(0)
                    match = re.search(r"^AWS simulation endpoint (http://127\.0\.0\.1:[1-9][0-9]{0,4})$",
                                      readiness.read(32768), re.M)
                    if match and token_file.is_file():
                        break
                    time.sleep(.05)
                else:
                    raise AssertionError("Owned ALB fixture CLI did not become ready")
                token = token_file.read_text().strip()
                assert token
                yield match[1], token
            finally:
                if process.poll() is None:
                    process.terminate()
                try:
                    assert process.wait(timeout=10) == 0
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()
                    raise


counts = {"calls": 0, "sends": 0, "responses": 0}
operations = set()


def client(service, endpoint, token, region="us-east-1", credentials=None):
    keys = ("TCSIMLOCAL", "dummy", None) if credentials is None else (
        credentials["AccessKeyId"], credentials["SecretAccessKey"], credentials.get("SessionToken"))
    c = boto3.client(service, endpoint_url=endpoint, region_name=region,
        aws_access_key_id=keys[0], aws_secret_access_key=keys[1], aws_session_token=keys[2],
        config=Config(proxies={}, retries={"max_attempts": 0}))

    def before_call(model, **kwargs):
        counts["calls"] += 1
        operations.add((service, model.name))

    def before_send(request, **kwargs):
        assert request.url.startswith(endpoint + "/"), "SDK escaped the local endpoint"
        counts["sends"] += 1

    def after_call(**kwargs):
        counts["responses"] += 1

    c.meta.events.register("before-call", before_call)
    if credentials is None:
        c.meta.events.register("before-sign", lambda request, **kwargs: request.headers.add_header("X-Simulator-Token", token))
    c.meta.events.register("before-send", before_send)
    c.meta.events.register("after-call", after_call)
    return c


def error(code, call):
    try:
        call()
    except ClientError as exc:
        assert exc.response["Error"]["Code"] == code, exc.response["Error"]
    else:
        raise AssertionError("Expected " + code)


def http(endpoint, token, path, method="GET", body=None, source=None):
    request = urllib.request.Request(endpoint + path, data=body, method=method,
        headers={"X-Simulator-Token": token, "Cookie": "console=must-not-reach-guest",
                 **({"X-Simulator-Source-Address": source} if source else {})})
    try:
        with urllib.request.urlopen(request, timeout=40) as response:
            return response.status, dict(response.headers), response.read()
    except urllib.error.HTTPError as exc:
        return exc.code, dict(exc.headers), exc.read()


def control(endpoint, token, path, body):
    request = urllib.request.Request(endpoint + path, data=json.dumps(body).encode(),
        headers={"Content-Type": "application/json", "X-Simulator-Token": token},
        method="POST" if path.endswith("/access") else "PUT")
    with urllib.request.urlopen(request, timeout=5) as response:
        return json.load(response)


def app(health_status):
    code = io.BytesIO()
    with zipfile.ZipFile(code, "w") as archive:
        archive.writestr("app.py", f"""import json, boto3
def handler(event, context):
    if event['path'] == '/health':
        return {{'statusCode': {health_status}, 'isBase64Encoded': False, 'headers': {{}}}}
    if event['path'] == '/fail':
        raise RuntimeError('guest failure')
    team = boto3.client('ssm').get_parameter(Name='/elb/team')['Parameter']['Value']
    return {{'statusCode': 200, 'isBase64Encoded': False, 'headers': {{'X-App-Team': team}},
             'body': json.dumps({{'path': event['path'], 'query': event['queryStringParameters'],
                                 'headers': sorted(event['headers']), 'group': event['requestContext']['elb']['targetGroupArn']}})}}
""")
    return code.getvalue()


def wait_health(elb, group, state, reason=None, seconds=75):
    deadline = time.monotonic() + seconds
    while True:
        health = elb.describe_target_health(TargetGroupArn=group)["TargetHealthDescriptions"][0]["TargetHealth"]
        if health["State"] == state and health.get("Reason") == reason:
            return health
        if time.monotonic() > deadline:
            raise AssertionError(f"health stayed {health}, expected {state}/{reason}")
        time.sleep(0.5)


with tempfile.TemporaryDirectory(prefix="elb-sdk-") as directory:
    first_directory = Path(directory) / "first"
    with running(first_directory) as (first, token), \
         running(Path(directory) / "second") as (second, token2):
        elb, lambdas, iam, ssm = (client(name, first, token) for name in ("elbv2", "lambda", "iam", "ssm"))
        other = client("elbv2", second, token2)
        role = iam.create_role(RoleName="alb-target-role", AssumeRolePolicyDocument=json.dumps({"Version": "2012-10-17",
            "Statement": [{"Effect": "Allow", "Action": "sts:AssumeRole", "Principal": {"Service": "lambda.amazonaws.com"}}]}))["Role"]
        iam.put_role_policy(RoleName="alb-target-role", PolicyName="ReadTeam", PolicyDocument=json.dumps({"Version": "2012-10-17",
            "Statement": [{"Effect": "Allow", "Action": "ssm:GetParameter", "Resource": "arn:aws:ssm:us-east-1:000000000000:parameter/elb/team"}]}))
        ssm.put_parameter(Name="/elb/team", Value="first team", Type="String")
        lambdas.create_function(FunctionName="alb-app", Runtime="python3.12", Role=role["Arn"], Handler="app.handler", Timeout=10, Code={"ZipFile": app(200)})

        ec2 = client("ec2", first, token)
        vpc = ec2.create_vpc(CidrBlock="10.91.0.0/16")["Vpc"]["VpcId"]
        subnets = [ec2.create_subnet(VpcId=vpc, CidrBlock=f"10.91.{i}.0/24", AvailabilityZone="us-east-1"+zone)["Subnet"]["SubnetId"]
                   for i, zone in [(1, "a"), (2, "b")]]
        security_group = ec2.create_security_group(GroupName="team-web", Description="local ALB group", VpcId=vpc)["GroupId"]
        placement = dict(Subnets=subnets, SecurityGroups=[security_group])
        lb = elb.create_load_balancer(Name="team-web", **placement)["LoadBalancers"][0]
        assert lb["VpcId"] == vpc and lb["SecurityGroups"] == [security_group]
        assert {z["SubnetId"]:z["ZoneName"] for z in lb["AvailabilityZones"]} == dict(zip(subnets, ("us-east-1a", "us-east-1b")))
        error("DependencyViolation", lambda: ec2.delete_subnet(SubnetId=subnets[0]))
        error("DependencyViolation", lambda: ec2.delete_security_group(GroupId=security_group))
        error("SubnetNotFound", lambda: elb.create_load_balancer(Name="absent", Subnets=[subnets[0],"subnet-deadbeef"], SecurityGroups=[security_group]))
        shared = elb.create_load_balancer(Name="shared", **placement)["LoadBalancers"][0]
        elb.delete_load_balancer(LoadBalancerArn=shared["LoadBalancerArn"])
        error("DependencyViolation", lambda: ec2.delete_subnet(SubnetId=subnets[0]))
        error("DependencyViolation", lambda: ec2.delete_security_group(GroupId=security_group))
        west = client("elbv2", first, token, region="us-west-2")
        error("SubnetNotFound", lambda: west.create_load_balancer(Name="wrong-region", **placement))
        assert west.describe_load_balancers()["LoadBalancers"] == []
        west.close()
        assert lb["State"]["Code"] == "active" and lb["Type"] == "application" and lb["DNSName"].endswith(".elb.simulator.invalid")
        assert elb.create_load_balancer(Name="team-web", Subnets=list(reversed(subnets)), SecurityGroups=[security_group])["LoadBalancers"][0]["LoadBalancerArn"] == lb["LoadBalancerArn"]
        error("DuplicateLoadBalancerName", lambda: elb.create_load_balancer(Name="team-web", Scheme="internal", **placement))
        error("InvalidConfigurationRequest", lambda: elb.create_load_balancer(Name="gateway", Type="gateway", **placement))
        error("ValidationError", lambda: elb.create_target_group(Name="instances", Protocol="HTTP", Port=80, VpcId="vpc-12345678"))
        instances = elb.create_target_group(Name="instances", Protocol="HTTP", Port=80, VpcId=vpc, Tags=[{"Key": "Team", "Value": "first"}])["TargetGroups"][0]["TargetGroupArn"]
        error("InvalidTarget", lambda: elb.register_targets(TargetGroupArn=instances, Targets=[{"Id": "i-0123456789abcdef0"}]))
        elb.add_tags(ResourceArns=[instances, lb["LoadBalancerArn"]], Tags=[{"Key": "Stage", "Value": "practice"}])
        elb.remove_tags(ResourceArns=[instances], TagKeys=["Team"])
        assert [item["Tags"] for item in elb.describe_tags(ResourceArns=[instances, lb["LoadBalancerArn"]])["TagDescriptions"]] == [[{"Key": "Stage", "Value": "practice"}]] * 2
        elb.delete_target_group(TargetGroupArn=instances)
        # A generous health timeout keeps slow CI sandboxes from turning a
        # mismatch into a timeout; the native tests cover Target.Timeout.
        group = elb.create_target_group(Name="team-fn", TargetType="lambda", HealthCheckEnabled=True, HealthCheckPath="/health",
            HealthCheckIntervalSeconds=10, HealthCheckTimeoutSeconds=8, HealthyThresholdCount=2, UnhealthyThresholdCount=2)["TargetGroups"][0]
        tg = group["TargetGroupArn"]
        assert group["TargetType"] == "lambda" and group["Matcher"]["HttpCode"] == "200"
        error("AccessDenied", lambda: elb.register_targets(TargetGroupArn=tg, Targets=[{"Id": lambdas.get_function_configuration(FunctionName="alb-app")["FunctionArn"]}]))
        lambdas.add_permission(FunctionName="alb-app", StatementId="alb", Action="lambda:InvokeFunction", Principal="elasticloadbalancing.amazonaws.com", SourceArn=tg)
        function_arn = lambdas.get_function_configuration(FunctionName="alb-app")["FunctionArn"]
        elb.register_targets(TargetGroupArn=tg, Targets=[{"Id": function_arn}])
        assert elb.describe_target_health(TargetGroupArn=tg)["TargetHealthDescriptions"][0]["TargetHealth"]["Reason"] == "Target.NotInUse"
        listener = elb.create_listener(LoadBalancerArn=lb["LoadBalancerArn"], Protocol="HTTP", Port=80,
            DefaultActions=[{"Type": "forward", "TargetGroupArn": tg}])["Listeners"][0]
        elb.create_listener(LoadBalancerArn=lb["LoadBalancerArn"], Protocol="HTTP", Port=8080,
            DefaultActions=[{"Type": "fixed-response", "FixedResponseConfig": {"StatusCode": "503", "ContentType": "text/plain", "MessageBody": "maintenance"}}])
        error("UnsupportedProtocol", lambda: elb.create_listener(LoadBalancerArn=lb["LoadBalancerArn"], Protocol="HTTPS", Port=443,
            DefaultActions=[{"Type": "forward", "TargetGroupArn": tg}], Certificates=[{"CertificateArn": "arn:aws:acm:us-east-1:000000000000:certificate/x"}]))
        error("ResourceInUse", lambda: elb.delete_target_group(TargetGroupArn=tg))
        pages = elb.get_paginator("describe_listeners").paginate(LoadBalancerArn=lb["LoadBalancerArn"], PaginationConfig={"PageSize": 1})
        assert [item["Port"] for page in pages for item in page["Listeners"]] == [80, 8080]
        assert elb.describe_target_groups(LoadBalancerArn=lb["LoadBalancerArn"])["TargetGroups"][0]["LoadBalancerArns"] == [lb["LoadBalancerArn"]]

        # Data plane: the saved execution role reads SSM inside the guest.
        status, headers, body = http(first, token, "/_elb/us-east-1/team-web/80/orders?id=7&id=8")
        event = json.loads(body)
        assert status == 200 and headers["X-App-Team"] == "first team" and headers["Content-Type"] == "application/octet-stream", (status, headers, body)
        assert event["path"] == "/orders" and event["query"] == {"id": "8"} and event["group"] == tg
        assert "cookie" not in event["headers"] and "x-simulator-token" not in event["headers"] and "x-forwarded-for" in event["headers"]
        assert http(first, token, "/_elb/us-east-1/team-web/80/fail")[0] == 502
        assert http(first, token, "/_elb/us-east-1/team-web/8080/")[:3:2] == (503, b"maintenance")
        assert http(first, token, "/_elb/us-east-1/team-web/81/")[0] == 404
        assert http(second, token2, "/_elb/us-east-1/team-web/80/")[0] == 404

        # A web ACL limits how often one client address may ask. The rate is
        # checked every 10 seconds, so the refusal begins with the next check.
        policy = {"Version": "2012-10-17", "Statement": [
            {"Effect": "Allow", "Action": "wafv2:*", "Resource": "arn:aws:wafv2:us-east-1:000000000000:regional/webacl/*"},
            {"Effect": "Allow", "Action": ["elasticloadbalancing:SetWebACL", "elasticloadbalancing:GetLoadBalancerWebACL",
                                           "elasticloadbalancing:DescribeLoadBalancers"], "Resource": "*"}]}
        operator = client("sts", first, token, credentials={"AccessKeyId": "TCSIMOPERATOR", "SecretAccessKey": token})
        player_role = iam.create_role(RoleName="player", AssumeRolePolicyDocument=json.dumps({"Version": "2012-10-17",
            "Statement": [{"Effect": "Allow", "Action": "sts:AssumeRole", "Principal": {"AWS": operator.get_caller_identity()["Arn"]}}]}))["Role"]
        iam.put_role_policy(RoleName="player", PolicyName="Protect", PolicyDocument=json.dumps(policy))
        session = operator.assume_role(RoleArn=player_role["Arn"], RoleSessionName="player")["Credentials"]
        player, waf = (client(name, first, token, credentials=session) for name in ("elbv2", "wafv2"))
        assert player.describe_load_balancers(Names=["team-web"])["LoadBalancers"][0]["LoadBalancerArn"] == lb["LoadBalancerArn"]
        error("AccessDenied", lambda: player.delete_load_balancer(LoadBalancerArn=lb["LoadBalancerArn"]))
        visibility = dict(SampledRequestsEnabled=False, CloudWatchMetricsEnabled=False, MetricName="web")
        acl = client("wafv2", first, token).create_web_acl(Name="web", Scope="REGIONAL", DefaultAction={"Allow": {}}, VisibilityConfig=visibility, Rules=[
            {"Name": "rate", "Priority": 0, "Action": {"Block": {}}, "VisibilityConfig": visibility,
             "Statement": {"RateBasedStatement": {"Limit": 10, "EvaluationWindowSec": 60, "AggregateKeyType": "IP"}}}])["Summary"]
        waf.associate_web_acl(WebACLArn=acl["ARN"], ResourceArn=lb["LoadBalancerArn"])
        assert waf.list_resources_for_web_acl(WebACLArn=acl["ARN"])["ResourceArns"] == [lb["LoadBalancerArn"]]
        assert waf.get_web_acl_for_resource(ResourceArn=lb["LoadBalancerArn"])["WebACL"]["Name"] == "web"
        page = "/_elb/us-east-1/team-web/8080/"
        for _ in range(11):
            assert http(first, token, page, source="192.0.2.7:50000")[0] == 503
        deadline = time.monotonic() + 25
        while http(first, token, page, source="192.0.2.7:50000")[0] != 403:
            assert time.monotonic() < deadline, "the rate limit never applied"
            time.sleep(1)
        assert http(first, token, page, source="192.0.2.8:50000")[0] == 503
        assert waf.get_rate_based_statement_managed_keys(Scope="REGIONAL", WebACLName="web", WebACLId=acl["Id"],
            RuleName="rate")["ManagedKeysIPV4"]["Addresses"] == ["192.0.2.7/32"]
        waf.disassociate_web_acl(ResourceArn=lb["LoadBalancerArn"])
        assert http(first, token, page, source="192.0.2.7:50000")[0] == 503
        waf.associate_web_acl(WebACLArn=acl["ARN"], ResourceArn=lb["LoadBalancerArn"])
        error("WAFAssociatedItemException", lambda: waf.delete_web_acl(Name="web", Scope="REGIONAL", Id=acl["Id"], LockToken=acl["LockToken"]))
        for c in (player, waf, operator):
            c.close()

        # Real-time periodic health checks: healthy, then failing codes.
        wait_health(elb, tg, "healthy")
        lambdas.update_function_code(FunctionName="alb-app", ZipFile=app(500))
        unhealthy = wait_health(elb, tg, "unhealthy", "Target.ResponseCodeMismatch")
        assert unhealthy["Description"] == "Health checks failed with these codes: [500]", unhealthy
        assert http(first, token, "/_elb/us-east-1/team-web/80/still-routed")[0] == 200
        elb.modify_target_group(TargetGroupArn=tg, HealthCheckEnabled=False)
        assert elb.describe_target_health(TargetGroupArn=tg)["TargetHealthDescriptions"][0]["TargetHealth"]["State"] == "unavailable"

        # Participant identity: explicit describe only, mutation denied.
        policy = {"Version": "2012-10-17", "Statement": [{"Effect": "Allow", "Action": ["elasticloadbalancing:DescribeLoadBalancers", "elasticloadbalancing:DescribeTargetHealth"], "Resource": "*"}]}
        control(first, token, "/_simulator/v1/iam/principals/alb-reader/policy", policy)
        participant = control(first, token, "/_simulator/v1/access", {"Principal": "alb-reader"})["AccessToken"]
        limited = client("elbv2", first, participant)
        assert limited.describe_load_balancers()["LoadBalancers"][0]["LoadBalancerName"] == "team-web"
        error("AccessDenied", lambda: limited.delete_load_balancer(LoadBalancerArn=lb["LoadBalancerArn"]))
        error("AccessDenied", lambda: limited.describe_listeners(LoadBalancerArn=lb["LoadBalancerArn"]))
        error("AccessDenied", lambda: limited.deregister_targets(TargetGroupArn=tg, Targets=[{"Id": function_arn}]))
        error("SubnetNotFound", lambda: other.create_load_balancer(Name="foreign", **placement))
        assert other.describe_load_balancers()["LoadBalancers"] == [] and other.describe_target_groups()["TargetGroups"] == []
        try:
            urllib.request.urlopen(urllib.request.Request(second + "/_simulator/health", headers={"X-Simulator-Token": token}), timeout=5)
        except urllib.error.HTTPError as exc:
            assert exc.code == 401
        else:
            raise AssertionError("Token crossed team authorities")
        caps = json.load(urllib.request.urlopen(urllib.request.Request(first + "/_simulator/v1/capabilities", headers={"X-Simulator-Token": token}), timeout=5))
        assert len(caps["services"]["elasticloadbalancing"]["operations"]) == 16
        for c in (elb, lambdas, iam, ssm, other, limited, ec2):
            c.close()

    with running(first_directory) as (restarted, new_token):
        elb, lambdas = client("elbv2", restarted, new_token), client("lambda", restarted, new_token)
        assert elb.describe_listeners(ListenerArns=[listener["ListenerArn"]])["Listeners"][0]["Port"] == 80
        assert http(restarted, new_token, "/_elb/us-east-1/team-web/80/after-restart")[0] == 200
        # The association outlives the process; the
        # load balancer takes the association with it.
        waf = client("wafv2", restarted, new_token)
        assert waf.get_web_acl_for_resource(ResourceArn=lb["LoadBalancerArn"])["WebACL"]["Id"] == acl["Id"]
        elb.delete_listener(ListenerArn=listener["ListenerArn"])
        error("ListenerNotFound", lambda: elb.delete_listener(ListenerArn=listener["ListenerArn"]))
        elb.deregister_targets(TargetGroupArn=tg, Targets=[{"Id": function_arn}])
        elb.delete_target_group(TargetGroupArn=tg)
        reopened = elb.describe_load_balancers(LoadBalancerArns=[lb["LoadBalancerArn"]])["LoadBalancers"][0]
        assert reopened["VpcId"] == vpc and reopened["AvailabilityZones"] == lb["AvailabilityZones"]
        elb.delete_load_balancer(LoadBalancerArn=lb["LoadBalancerArn"])
        waf.delete_web_acl(Name="web", Scope="REGIONAL", Id=acl["Id"], LockToken=acl["LockToken"])
        waf.close()
        ec2 = client("ec2", restarted, new_token)
        for subnet_id in subnets:
            ec2.delete_subnet(SubnetId=subnet_id)
        ec2.delete_security_group(GroupId=security_group)
        ec2.delete_vpc(VpcId=vpc)
        ec2.close()
        assert elb.describe_load_balancers()["LoadBalancers"] == [] and elb.describe_target_groups()["TargetGroups"] == []
        assert http(restarted, new_token, "/_elb/us-east-1/team-web/80/")[0] == 404
        lambdas.delete_function(FunctionName="alb-app")
        elb.close()
        lambdas.close()

assert counts["calls"] == counts["sends"] == counts["responses"] > 0
assert {"CreateVpc", "CreateSubnet", "CreateSecurityGroup", "DeleteVpc", "DeleteSubnet", "DeleteSecurityGroup"} <= {
    operation for service, operation in operations if service == "ec2"}
assert {"CreateLoadBalancer", "DescribeLoadBalancers", "DeleteLoadBalancer"} <= {
    operation for service, operation in operations if service == "elbv2"}
print(json.dumps({"elbNativeSDK": True, "counts": counts, "operations": sorted(operations),
    "placement": {"sameVpc": True, "distinctZones": 2, "explicitGroups": 1, "sharedOwnerDeleteProtected": True,
                  "crossRegionRejected": True, "crossTeamRejected": True, "restartVerified": True}, "lambdaTargetDataPlane": True, "periodicHealthChecks": True,
    "webACLRateLimit": True, "roleSession": True,
    "twoAuthenticatedProcesses": True, "copiedStandaloneWithoutExecutablesOnPath": True, "actualCLIReopen": True, "participantIAM": True,
    "teardown": "DELETED", "ec2Networking": False, "realAWS": False}))
