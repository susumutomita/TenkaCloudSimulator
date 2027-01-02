"""S2-13. Real SDK calls on two isolated simulator databases across restart."""
from contextlib import closing
from pathlib import Path
import sys
import tempfile

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused

POLICY = "/_simulator/v1/iam/principals/parity-denied/policy"


def client(team, name, token=None):
    return closing(team.client(name, token))


def deny(team, name, token, cases):
    with client(team, name, token) as limited:
        for method, kwargs in cases:
            refused("AccessDenied", lambda: getattr(limited, method)(**kwargs), 403)


def dns(team, token, label):
    zone = dict(Name="routing.test", CallerReference="parity-" + label)
    with client(team, "route53") as sdk:
        key = sdk.create_hosted_zone(**zone)["HostedZone"]["Id"]
        record = dict(Name="local.routing.test.", Type="A", TTL=60,
                      ResourceRecords=[dict(Value="192.0.2." + label)])
        batch = dict(HostedZoneId=key, ChangeBatch=dict(Changes=[
            dict(Action="CREATE", ResourceRecordSet=record)]))
        change = sdk.change_resource_record_sets(**batch)["ChangeInfo"]
        test = dict(HostedZoneId=key, RecordName=record["Name"], RecordType="A")
        deny(team, "route53", token, [
            ("create_hosted_zone", zone), ("get_hosted_zone", dict(Id=key)),
            ("list_hosted_zones", {}), ("change_resource_record_sets", batch),
            ("get_change", dict(Id=change["Id"])),
            ("list_resource_record_sets", dict(HostedZoneId=key)),
            ("test_dns_answer", test), ("delete_hosted_zone", dict(Id=key))])
    return key, record, change, test


def dns_cleanup(team, key, record, change, test):
    with client(team, "route53") as sdk:
        assert sdk.get_change(Id=change["Id"])["ChangeInfo"] == change
        assert sdk.get_hosted_zone(Id=key)["HostedZone"]["Id"] == key
        assert [z["Id"] for z in sdk.list_hosted_zones()["HostedZones"]] == [key]
        assert record in sdk.list_resource_record_sets(HostedZoneId=key)["ResourceRecordSets"]
        assert sdk.test_dns_answer(**test)["RecordData"] == [record["ResourceRecords"][0]["Value"]]
        sdk.change_resource_record_sets(HostedZoneId=key, ChangeBatch=dict(Changes=[
            dict(Action="DELETE", ResourceRecordSet=record)]))
        sdk.delete_hosted_zone(Id=key)
        assert not sdk.list_hosted_zones()["HostedZones"]


def elb(team, token, label):
    with client(team, "ec2") as ec, client(team, "elbv2") as sdk:
        vpc = ec.create_vpc(CidrBlock="10.91.0.0/16")["Vpc"]["VpcId"]
        subnets = [ec.create_subnet(VpcId=vpc, CidrBlock=f"10.91.{i}.0/24",
                                    AvailabilityZone="us-east-1" + az)["Subnet"]["SubnetId"]
                   for i, az in enumerate("ab")]
        group = ec.create_security_group(GroupName="web", Description="parity", VpcId=vpc)["GroupId"]
        placement = dict(Name="parity-web", Subnets=subnets, SecurityGroups=[group],
                         Tags=[dict(Key="team", Value=label)])
        lb = sdk.create_load_balancer(**placement)["LoadBalancers"][0]
        arn = lb["LoadBalancerArn"]
        listener = dict(LoadBalancerArn=arn, Port=80, Protocol="HTTP", DefaultActions=[
            dict(Type="fixed-response", FixedResponseConfig=dict(StatusCode="200", ContentType="text/plain",
                                                                 MessageBody="team " + label))])
        key = sdk.create_listener(**listener)["Listeners"][0]["ListenerArn"]
        create = dict(Name="parity-tg", TargetType="alb", Protocol="TCP", Port=80, VpcId=vpc)
        tg = sdk.create_target_group(**create)["TargetGroups"][0]["TargetGroupArn"]
        target = dict(TargetGroupArn=tg, Targets=[dict(Id=arn)])
        update = dict(TargetGroupArn=tg, HealthCheckPath="/ready")
        sdk.modify_target_group(**update)
        sdk.register_targets(**target)
        deny(team, "elbv2", token, [
            ("create_load_balancer", placement), ("describe_load_balancers", {}),
            ("delete_load_balancer", dict(LoadBalancerArn=arn)), ("create_listener", listener),
            ("describe_listeners", dict(LoadBalancerArn=arn)), ("delete_listener", dict(ListenerArn=key)),
            ("create_target_group", create), ("modify_target_group", update), ("describe_target_groups", {}),
            ("delete_target_group", dict(TargetGroupArn=tg)), ("describe_target_health", dict(TargetGroupArn=tg)),
            ("register_targets", target), ("deregister_targets", target)])
        return vpc, subnets, group, lb, key, tg, target


def elb_cleanup(team, vpc, subnets, group, lb, key, tg, target):
    with client(team, "ec2") as ec, client(team, "elbv2") as sdk:
        assert sdk.describe_load_balancers()["LoadBalancers"] == [lb]
        assert sdk.describe_listeners(ListenerArns=[key])["Listeners"][0]["ListenerArn"] == key
        assert sdk.describe_target_groups(TargetGroupArns=[tg])["TargetGroups"][0]["HealthCheckPath"] == "/ready"
        health = sdk.describe_target_health(TargetGroupArn=tg)["TargetHealthDescriptions"]
        assert len(health) == 1 and health[0]["Target"]["Id"] == lb["LoadBalancerArn"]
        assert health[0]["TargetHealth"]["Reason"] == "Target.NotInUse"
        sdk.deregister_targets(**target)
        assert not sdk.describe_target_health(TargetGroupArn=tg)["TargetHealthDescriptions"]
        sdk.delete_target_group(TargetGroupArn=tg)
        sdk.delete_listener(ListenerArn=key)
        sdk.delete_load_balancer(LoadBalancerArn=lb["LoadBalancerArn"])
        assert not sdk.describe_load_balancers()["LoadBalancers"]
        ec.delete_security_group(GroupId=group)
        for subnet in subnets:
            ec.delete_subnet(SubnetId=subnet)
        ec.delete_vpc(VpcId=vpc)


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    saved = []
    for team, label in [(Team(a), "1"), (Team(b), "2")]:
        team.start()
        try:
            team.control("PUT", POLICY, {"Version": "2012-10-17", "Statement": [
                {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
            token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-denied"})["AccessToken"]
            saved.append((team, dns(team, token, label), elb(team, token, label)))
        finally:
            team.stop()
    for team, zone, placement in saved:
        team.start()
        try:
            dns_cleanup(team, *zone)
            elb_cleanup(team, *placement)
            team.control("DELETE", POLICY)
        finally:
            team.stop()
