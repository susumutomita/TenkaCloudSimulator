"""Opt-in DNS Firewall acceptance using an unmodified, local AWS Emulator."""
import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import socket
import subprocess
from tempfile import TemporaryDirectory
import time
from urllib.parse import urlparse

import botocore.session
from botocore.config import Config
from botocore.exceptions import ClientError

REGION = "us-east-1"
STACK = "resolver-acceptance"
NAMES = ("allowed", "alert", "blocked", "after-stop", "direct-api-update", "control-vpc")
ZONE = "resolver-acceptance.invalid"
IP = "192.0.2.42"


def local_endpoint(endpoint):
    url = urlparse(endpoint)
    if url.scheme != "https" or url.hostname != "127.0.0.1" or not url.port or url.path not in ("", "/") or url.username or url.password or url.query or url.fragment:
        raise ValueError("expected a numeric loopback HTTPS endpoint")
    return endpoint


@contextmanager
def process(command, home, log):
    with log.open("wb") as output:
        child = subprocess.Popen(command, env={"PATH": os.environ["PATH"], "HOME": str(home)},
                                 stdout=output, stderr=subprocess.STDOUT)
        try:
            yield child
        finally:
            if child.poll() is None:
                child.terminate()
                try:
                    child.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    child.kill()
                    child.wait(timeout=10)


def await_file(path, child):
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        if child.poll() is not None:
            raise RuntimeError("local test process stopped before SDK profile was ready")
        if path.is_file() and path.stat().st_size:
            return
        time.sleep(0.1)
    raise TimeoutError("local test profile was not ready")


def client(profile, endpoint, service):
    endpoint = local_endpoint(endpoint)
    session = botocore.session.Session()
    session.set_config_variable("config_file", str(profile / "config"))
    session.set_config_variable("credentials_file", str(profile / "emulator_credentials"))
    return session.create_client(service, region_name=REGION, endpoint_url=endpoint,
                                 verify=str(profile / "ca.pem"),
                                 config=Config(connect_timeout=3, read_timeout=20,
                                               retries={"max_attempts": 0}))


def resource(kind, **properties):
    return {"Type": kind, "Properties": properties}


def ref(name):
    return {"Ref": name}


def attr(name, key):
    return {"Fn::GetAtt": [name, key]}


def template(mode, domain_list, network="10.41"):
    resources = {
        "Vpc": resource("AWS::EC2::VPC", CidrBlock=f"{network}.0.0/16",
                        EnableDnsSupport=True, EnableDnsHostnames=True),
        "Subnet": resource("AWS::EC2::Subnet", VpcId=ref("Vpc"), CidrBlock=f"{network}.1.0/24",
                           AvailabilityZone=REGION + "a"),
        "SecurityGroup": resource("AWS::EC2::SecurityGroup", VpcId=ref("Vpc"),
                                  GroupDescription="Resolver acceptance"),
        "Zone": resource("AWS::Route53::HostedZone", Name=ZONE,
                         VPCs=[{"VPCId": ref("Vpc"), "VPCRegion": REGION}]),
        "Role": resource("AWS::IAM::Role", AssumeRolePolicyDocument={
            "Version": "2012-10-17", "Statement": [{"Effect": "Allow",
                "Principal": {"Service": "lambda.amazonaws.com"}, "Action": "sts:AssumeRole"}]},
            ManagedPolicyArns=["arn:aws:iam::aws:policy/service-role/AWSLambdaVPCAccessExecutionRole"]),
        "Function": resource("AWS::Lambda::Function", Runtime="python3.12", Handler="index.handler",
                             Role=attr("Role", "Arn"), Timeout=10,
                             VpcConfig={"SubnetIds": [ref("Subnet")],
                                        "SecurityGroupIds": [attr("SecurityGroup", "GroupId")]},
                             Code={"ZipFile": "import socket\ndef handler(event, context):\n"
                                  "    try:\n        return {'resolved': socket.gethostbyname(event['name'])}\n"
                                  "    except socket.gaierror:\n        return {'resolved': None}\n"}),
    }
    for index, name in enumerate(NAMES):
        resources["Record" + str(index)] = resource("AWS::Route53::RecordSet",
            HostedZoneId=ref("Zone"), Name=f"{name}.{ZONE}.", Type="A", TTL="1", ResourceRecords=[IP])
    outputs = {"FunctionName": {"Value": ref("Function")}}
    if mode != "DEFAULT":
        resources["QueryLogs"] = resource("AWS::Logs::LogGroup", RetentionInDays=1)
        outputs["LogGroup"] = {"Value": ref("QueryLogs")}
    if mode in ("ALERT", "BLOCK"):
        rule = {"FirewallDomainListId": domain_list, "Priority": 100, "Action": mode}
        if mode == "BLOCK":
            rule["BlockResponse"] = "NXDOMAIN"
        resources["Group"] = resource("AWS::Route53Resolver::FirewallRuleGroup",
                                      Name="resolver-acceptance", FirewallRules=[rule])
        resources["QueryLogging"] = resource("AWS::Route53Resolver::ResolverQueryLoggingConfig",
                                             Name="resolver-acceptance", DestinationArn=attr("QueryLogs", "Arn"))
        resources["QueryAssociation"] = resource("AWS::Route53Resolver::ResolverQueryLoggingConfigAssociation",
                                                 ResolverQueryLogConfigId=attr("QueryLogging", "Id"), ResourceId=ref("Vpc"))
        resources["Association"] = {
            **resource("AWS::Route53Resolver::FirewallRuleGroupAssociation", Name="resolver-acceptance",
                       FirewallRuleGroupId=attr("Group", "Id"), VpcId=ref("Vpc"), Priority=101),
            "DependsOn": ["QueryAssociation"],
        }
    return json.dumps({"AWSTemplateFormatVersion": "2010-09-09", "Resources": resources, "Outputs": outputs})


def stack_status(cfn, name=STACK):
    deadline = time.monotonic() + 90
    while time.monotonic() < deadline:
        stack = cfn.describe_stacks(StackName=name)["Stacks"][0]
        status = stack["StackStatus"]
        if status.endswith(("_COMPLETE", "_FAILED")) and not status.endswith("CLEANUP_COMPLETE"):
            return stack
        time.sleep(0.25)
    raise TimeoutError("stack did not reach a terminal state")


def output(stack, name):
    return next(row["OutputValue"] for row in stack["Outputs"] if row["OutputKey"] == name)


def change(cfn, mode, list_id, expected="UPDATE_COMPLETE"):
    cfn.update_stack(StackName=STACK, TemplateBody=template(mode, list_id), Capabilities=["CAPABILITY_IAM"])
    stack = stack_status(cfn)
    if expected is not None and stack["StackStatus"] != expected:
        raise AssertionError(f"{mode}: expected {expected}, received {stack['StackStatus']}")
    return stack


def query(lam, function, name, expected):
    answer = lam.invoke(FunctionName=function, Payload=json.dumps({"name": f"{name}.{ZONE}"}).encode())
    if answer.get("FunctionError"):
        raise AssertionError("synthetic Lambda failed")
    value = json.load(answer["Payload"])
    if value != {"resolved": expected}:
        raise AssertionError(f"{name}: unexpected synthetic DNS result")
    print(f"PASS: {name} resolved={expected}")


def await_associations(resolver):
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        firewall = resolver.list_firewall_rule_group_associations()["FirewallRuleGroupAssociations"]
        logging = resolver.list_resolver_query_log_config_associations()["ResolverQueryLogConfigAssociations"]
        if len(firewall) == len(logging) == 1 and firewall[0]["Status"] == "COMPLETE" and logging[0]["Status"] == "ACTIVE":
            return
        time.sleep(0.25)
    raise TimeoutError("Firewall and log associations did not become ready")


def matched_logs(logs, group, name, action):
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        records = [json.loads(event["message"]) for event in
                   logs.filter_log_events(logGroupName=group)["events"]]
        if any(r.get("firewall_rule_action") == action and
               r.get("query_name", "").rstrip(".") == f"{name}.{ZONE}" for r in records):
            print(f"PASS: {action} query log")
            return
        time.sleep(0.2)
    raise AssertionError(f"{action} query log not recorded")



def check_rule_update(resolver, lam, logs, function, group, domain_list):
    """Diagnose the local SDK operation independently of stack ownership."""
    associations = resolver.list_firewall_rule_group_associations()["FirewallRuleGroupAssociations"]
    assert len(associations) == 1
    group_id = associations[0]["FirewallRuleGroupId"]
    association_id = associations[0]["Id"]
    try:
        rule = resolver.update_firewall_rule(FirewallRuleGroupId=group_id,
            FirewallDomainListId=domain_list, Action="BLOCK", BlockResponse="NXDOMAIN")["FirewallRule"]
        assert rule["Action"] == "BLOCK"
        current = resolver.list_firewall_rule_group_associations()["FirewallRuleGroupAssociations"]
        assert len(current) == 1 and current[0]["Id"] == association_id
        query(lam, function, "direct-api-update", None)
        matched_logs(logs, group, "direct-api-update", "BLOCK")
        print("PASS: local direct SDK rule update with unchanged association")
    finally:
        # Restore the synthetic rule before CloudFormation resumes managing it.
        restored = resolver.update_firewall_rule(FirewallRuleGroupId=group_id,
            FirewallDomainListId=domain_list, Action="ALERT")["FirewallRule"]
        assert restored["Action"] == "ALERT"


def check_invalid_local_auth(profile, endpoint):
    session = botocore.session.Session()
    session.set_config_variable("config_file", str(profile / "config"))
    session.set_config_variable("credentials_file", str(profile / "emulator_credentials"))
    invalid = session.create_client("route53resolver", region_name=REGION,
        endpoint_url=local_endpoint(endpoint), verify=str(profile / "ca.pem"),
        aws_access_key_id="invalid-local-identity", aws_secret_access_key="invalid-local-signature",
        config=Config(connect_timeout=3, read_timeout=10, retries={"max_attempts": 0}))
    try:
        invalid.list_firewall_domain_lists()
    except ClientError as error:
        status = error.response["ResponseMetadata"]["HTTPStatusCode"]
        assert status in (401, 403), "unexpected status for invalid local authentication"
        print("PASS: invalid local authentication rejected")
    else:
        raise AssertionError("invalid local authentication was accepted")


def exercise(official, combined, endpoint1, endpoint2):
    check_invalid_local_auth(combined, endpoint2)
    resolver = client(combined, endpoint2, "route53resolver")
    direct = client(official, endpoint1, "route53resolver")
    expected = sorted(r["Id"] for r in direct.list_firewall_domain_lists()["FirewallDomainLists"])
    actual = sorted(r["Id"] for r in resolver.list_firewall_domain_lists()["FirewallDomainLists"])
    assert expected and expected == actual, "delegated list differs"
    print("PASS: Resolver list via ordinary local SDK")
    cf = client(combined, endpoint2, "cloudformation")
    lam = client(combined, endpoint2, "lambda")
    logs = client(combined, endpoint2, "logs")
    domain_list = resolver.create_firewall_domain_list(Name="resolver-acceptance",
                    CreatorRequestId="resolver-acceptance")["FirewallDomainList"]["Id"]
    stack_id = None
    control_id = None
    unsupported = False
    try:
        resolver.update_firewall_domains(FirewallDomainListId=domain_list, Operation="REPLACE",
                                        Domains=[f"{name}.{ZONE}" for name in NAMES if name != "allowed"])
        stack_id = cf.create_stack(StackName=STACK, TemplateBody=template("DEFAULT", domain_list),
                        Capabilities=["CAPABILITY_IAM"])["StackId"]
        stack = stack_status(cf)
        assert stack["StackStatus"] == "CREATE_COMPLETE"
        function = output(stack, "FunctionName")
        query(lam, function, "allowed", IP)
        control_id = cf.create_stack(StackName=STACK + "-control",
            TemplateBody=template("DEFAULT", domain_list, network="10.42"),
            Capabilities=["CAPABILITY_IAM"])["StackId"]
        control = stack_status(cf, control_id)
        assert control["StackStatus"] == "CREATE_COMPLETE"
        control_function = output(control, "FunctionName")
        stack = change(cf, "ALERT", domain_list)
        group = output(stack, "LogGroup")
        await_associations(resolver)
        query(lam, function, "alert", IP)
        matched_logs(logs, group, "alert", "ALERT")
        stack = change(cf, "BLOCK", domain_list, expected=None)
        if stack["StackStatus"] != "UPDATE_COMPLETE":
            events = cf.describe_stack_events(StackName=STACK)["StackEvents"]
            unsupported = (stack["StackStatus"] == "UPDATE_ROLLBACK_COMPLETE" and
                any(e["ResourceType"] == "AWS::Route53Resolver::FirewallRuleGroup" and
                    e["ResourceStatus"] == "UPDATE_FAILED" and
                    "NotImplemented" in e.get("ResourceStatusReason", "") for e in events))
            if not unsupported:
                raise AssertionError("unexpected failure updating FirewallRuleGroup")
            print("FAIL: official CloudFormation does not support in-place ALERT to BLOCK")
            check_rule_update(resolver, lam, logs, function, group, domain_list)
            stack = change(cf, "OFF", domain_list)
            assert output(stack, "LogGroup") == group
            matched_logs(logs, group, "alert", "ALERT")
            # This only isolates the supported behavior; it is not a production workaround.
            change(cf, "BLOCK", domain_list)
        await_associations(resolver)
        query(lam, function, "blocked", None)
        query(lam, function, "allowed", IP)
        matched_logs(logs, group, "blocked", "BLOCK")
        # A fresh name in the same synthetic domain must behave differently in
        # the control VPC that has no firewall association.
        query(lam, function, "control-vpc", None)
        query(lam, control_function, "control-vpc", IP)
        print("PASS: unrelated VPC remained unchanged")
        stack = change(cf, "OFF", domain_list)
        assert output(stack, "LogGroup") == group
        query(lam, function, "after-stop", IP)
        matched_logs(logs, group, "blocked", "BLOCK")
    finally:
        if stack_id is not None:
            cf.delete_stack(StackName=stack_id)
            stack = stack_status(cf, stack_id)
            assert stack["StackStatus"] == "DELETE_COMPLETE", "stack cleanup failed"
            assert not resolver.list_firewall_rule_group_associations()["FirewallRuleGroupAssociations"]
            print("PASS: stack deleted; no rule group associations remain")
        if control_id is not None:
            cf.delete_stack(StackName=control_id)
            control = stack_status(cf, control_id)
            assert control["StackStatus"] == "DELETE_COMPLETE", "control VPC cleanup failed"
            print("PASS: control VPC stack deleted")
        resolver.delete_firewall_domain_list(FirewallDomainListId=domain_list)
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            if domain_list not in {r["Id"] for r in resolver.list_firewall_domain_lists()["FirewallDomainLists"]}:
                break
            time.sleep(0.25)
        else:
            raise AssertionError("synthetic domain list cleanup failed")
        print("PASS: synthetic domain list deleted")
    if unsupported:
        raise AssertionError("in-place CloudFormation update remains unsupported")


def main():
    if not __debug__:
        raise RuntimeError("Run acceptance without Python optimization")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("simulator", type=Path)
    parser.add_argument("emulator", type=Path, help="verified official executable")
    args = parser.parse_args()
    simulator = args.simulator.resolve(strict=True)
    emulator = args.emulator.resolve(strict=True)
    print(subprocess.check_output([str(emulator), "--version"], text=True).strip())
    # A separate home and clean environment prevent use of a real credential chain.
    path = os.environ.get("PATH", "")
    with TemporaryDirectory(prefix="resolver-local-") as tmp:
        root = Path(tmp)
        aws_home, tenka_home = root / "official", root / "simulator"
        aws_home.mkdir(mode=0o700)
        tenka_home.mkdir(mode=0o700)
        os.environ.clear()
        os.environ.update(PATH=path, HOME=tmp, AWS_EC2_METADATA_DISABLED="true",
                          NO_PROXY="127.0.0.1", HTTPS_PROXY="http://127.0.0.1:1",
                          HTTP_PROXY="http://127.0.0.1:1")
        with socket.socket() as port_socket:
            port_socket.bind(("127.0.0.1", 0))
            port = port_socket.getsockname()[1]
        official = aws_home / ".aws/emulator" / str(port)
        combined = tenka_home / "sdk"
        with process([str(emulator), "-b", "127.0.0.1", "-p", str(port), "--telemetry", "off"],
                     aws_home, root / "official.log") as aws_process:
            await_file(official / "emulator_credentials", aws_process)
            # SDK credentials are generated by these disposable local processes, not by AWS.
            with process([str(simulator), "--listen", "127.0.0.1:0", "--state", ":memory:",
                          "--token-file", str(tenka_home / "operator"),
                          "--aws-sdk-dir", str(combined), "--ssm-key-file", str(tenka_home / "ssm.key"),
                          "--aws-emulator-dir", str(official), "--aws-route=*=aws-emulator",
                          "--aws-route=cloudformation.resources=tenka"],
                         tenka_home, root / "simulator.log") as tenka_process:
                await_file(combined / "endpoint", tenka_process)
                exercise(official, combined, f"https://127.0.0.1:{port}",
                         (combined / "endpoint").read_text().strip())


if __name__ == "__main__":
    main()
