"""S2-12 native EC2 operations, including route tables, ACLs and EBS."""
from contextlib import closing
from pathlib import Path
import sys
import tempfile

from botocore.config import Config

sys.path.insert(0, str(Path("test/e2e").resolve()))
from aws_catalog import Team, refused

POLICY = "/_simulator/v1/iam/principals/parity-ec2/policy"


def block(call, saved, label):
    if not saved:
        volume = call("create_volume", AvailabilityZone="us-east-1a", Size=2,
                      VolumeType="gp3", ClientToken="parity-volume")["VolumeId"]
        call("modify_volume", VolumeId=volume, Size=3)
        snap = call("create_snapshot", VolumeId=volume, Description=label)["SnapshotId"]
        copy = call("copy_snapshot", SourceSnapshotId=snap, SourceRegion="us-east-1",
                    # Copy is internal. Supply a fixed unused URL so botocore
                    # does not embed a second signature in the Query body.
                    PresignedUrl="http://127.0.0.1/unused", DestinationRegion="us-east-1",
                    Description="copy " + label)["SnapshotId"]
        return volume, snap, copy
    volume, snap, copy = saved
    assert call("describe_volumes", VolumeIds=[volume])["Volumes"][0]["Size"] == 3
    for key, description in [(snap, label), (copy, "copy " + label)]:
        assert call("describe_snapshots", SnapshotIds=[key])["Snapshots"][0]["Description"] == description
    call("delete_snapshot", SnapshotId=copy)
    call("delete_snapshot", SnapshotId=snap)
    call("delete_volume", VolumeId=volume)
    assert not call("describe_snapshots")["Snapshots"]
    assert not call("describe_volumes")["Volumes"]


def network(call, saved, label):
    tags = [dict(Key="team", Value=label)]
    destination = "0.0.0.0/0"
    if not saved:
        vpc = call("create_vpc", CidrBlock="10.45.0.0/16")["Vpc"]["VpcId"]
        call("modify_vpc_attribute", VpcId=vpc, EnableDnsHostnames=dict(Value=True))
        call("create_tags", Resources=[vpc], Tags=tags)
        subnet = call("create_subnet", VpcId=vpc, CidrBlock="10.45.1.0/24")["Subnet"]["SubnetId"]
        call("modify_subnet_attribute", SubnetId=subnet, MapPublicIpOnLaunch=dict(Value=True))
        group = call("create_security_group", GroupName="web", Description=label, VpcId=vpc)["GroupId"]
        gateway = call("create_internet_gateway")["InternetGateway"]["InternetGatewayId"]
        call("attach_internet_gateway", InternetGatewayId=gateway, VpcId=vpc)
        tables = [call("create_route_table", VpcId=vpc, ClientToken=f"parity-table-{i}")["RouteTable"]["RouteTableId"]
                  for i in range(2)]
        first = call("associate_route_table", RouteTableId=tables[0], SubnetId=subnet)["AssociationId"]
        assoc = call("replace_route_table_association", AssociationId=first,
                     RouteTableId=tables[1])["NewAssociationId"]
        route = dict(RouteTableId=tables[1], DestinationCidrBlock=destination, GatewayId=gateway)
        call("create_route", **route)
        call("replace_route", **route)
        default = call("describe_network_acls")["NetworkAcls"][0]
        acl = call("create_network_acl", VpcId=vpc, ClientToken="parity-acl")["NetworkAcl"]["NetworkAclId"]
        entry = dict(NetworkAclId=acl, RuleNumber=101, Protocol="-1", CidrBlock="192.0.2.0/24", Egress=False)
        call("create_network_acl_entry", **entry, RuleAction="allow")
        call("replace_network_acl_entry", **entry, RuleAction="deny")
        old = default["Associations"][0]["NetworkAclAssociationId"]
        binding = call("replace_network_acl_association", AssociationId=old, NetworkAclId=acl)["NewAssociationId"]
        return vpc, subnet, group, gateway, tables, assoc, default["NetworkAclId"], acl, binding
    vpc, subnet, group, gateway, tables, assoc, default, acl, binding = saved
    assert not call("describe_instances")["Reservations"]
    assert call("describe_vpcs", VpcIds=[vpc])["Vpcs"][0]["Tags"] == tags
    assert call("describe_vpc_attribute", VpcId=vpc, Attribute="enableDnsHostnames")["EnableDnsHostnames"]["Value"]
    assert call("describe_subnets", SubnetIds=[subnet])["Subnets"][0]["MapPublicIpOnLaunch"]
    assert call("describe_security_groups", GroupIds=[group])["SecurityGroups"][0]["Description"] == label
    assert call("describe_internet_gateways", InternetGatewayIds=[gateway])["InternetGateways"][0]["Attachments"][0]["VpcId"] == vpc
    table = call("describe_route_tables", RouteTableIds=[tables[1]])["RouteTables"][0]
    assert table["Associations"][0]["RouteTableAssociationId"] == assoc
    assert any(r["GatewayId"] == gateway for r in table["Routes"])
    view = call("describe_network_acls", NetworkAclIds=[acl])["NetworkAcls"][0]
    assert view["Associations"][0]["NetworkAclAssociationId"] == binding
    assert any(e["RuleNumber"] == 101 and e["RuleAction"] == "deny" for e in view["Entries"])
    call("replace_network_acl_association", NetworkAclId=default, AssociationId=binding)
    call("delete_network_acl_entry", NetworkAclId=acl, RuleNumber=101, Egress=False)
    call("delete_network_acl", NetworkAclId=acl)
    call("delete_route", RouteTableId=tables[1], DestinationCidrBlock=destination)
    call("disassociate_route_table", AssociationId=assoc)
    for table_id in tables:
        call("delete_route_table", RouteTableId=table_id)
    call("detach_internet_gateway", InternetGatewayId=gateway, VpcId=vpc)
    call("delete_internet_gateway", InternetGatewayId=gateway)
    call("delete_security_group", GroupId=group)
    call("delete_subnet", SubnetId=subnet)
    call("delete_tags", Resources=[vpc], Tags=tags)
    call("delete_vpc", VpcId=vpc)
    assert not call("describe_vpcs")["Vpcs"]


def run(team, suite, saved, label):
    team.start()
    try:
        if not saved:
            team.control("PUT", POLICY, {"Version": "2012-10-17", "Statement": [
                {"Effect": "Allow", "Action": "sts:GetCallerIdentity", "Resource": "*"}]})
        token = team.control("POST", "/_simulator/v1/access", {"Principal": "parity-ec2"})["AccessToken"]
        cfg = Config(proxies={})
        with closing(team.client("ec2", config=cfg)) as operator, closing(team.client("ec2", token, config=cfg)) as denied:
            def call(method, **kwargs):
                refused("UnauthorizedOperation", lambda: getattr(denied, method)(**kwargs), 403)
                return getattr(operator, method)(**kwargs)
            result = suite(call, saved, label)
        if saved:
            team.control("DELETE", POLICY)
        return result
    finally:
        team.stop()


with tempfile.TemporaryDirectory() as a, tempfile.TemporaryDirectory() as b:
    suite = {"block": block, "network": network}[sys.argv[1]]
    teams = [(Team(a), "alpha"), (Team(b), "beta")]
    records = [run(team, suite, None, label) for team, label in teams]
    for (team, label), state in zip(teams, records):
        run(team, suite, state, label)
