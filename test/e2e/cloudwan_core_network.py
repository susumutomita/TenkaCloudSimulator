"""Drive AWS Cloud WAN core networks with boto3 against the built simulator.

Creates a global network, a core network with a policy spanning two Regions,
executes it, attaches VPCs created through the EC2 API in both Regions, maps
them to segments by tag, accepts one, reads the routes each segment would
hold, refuses a policy that would drop a used edge location, restarts the
process, checks that a second team sees nothing, and cleans up. No AWS
account or network is used; the SDK is held to the loopback origin. No
traffic flows: routes are evaluated from the LIVE policy on read.
"""
import json
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

ACCOUNT = '000000000000'


def refused(call, code, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'expected {code}')


def policy(edges):
    return json.dumps({
        'version': '2021.12',
        'core-network-configuration': {'asn-ranges': ['64512-64520'], 'edge-locations': [{'location': e} for e in edges]},
        'segments': [
            {'name': 'prod', 'require-attachment-acceptance': False},
            {'name': 'dev'},
            {'name': 'shared', 'isolate-attachments': True, 'require-attachment-acceptance': False},
        ],
        'attachment-policies': [{'rule-number': 100, 'conditions': [{'type': 'tag-exists', 'key': 'segment'}],
                                 'action': {'association-method': 'tag', 'tag-value-of-key': 'segment'}}],
        'segment-actions': [
            {'action': 'share', 'mode': 'attachment-route', 'segment': 'shared', 'share-with': '*'},
            {'action': 'create-route', 'segment': 'prod', 'destination-cidr-blocks': ['192.0.2.0/24'], 'destinations': 'blackhole'},
        ],
    })


def vpc(team, region, cidr, zone):
    ec2 = team.client('ec2', region=region)
    vpc_id = ec2.create_vpc(CidrBlock=cidr)['Vpc']['VpcId']
    subnet = ec2.create_subnet(VpcId=vpc_id, CidrBlock=cidr.replace('.0.0/16', '.1.0/24'), AvailabilityZone=zone)['Subnet']['SubnetId']
    return (f'arn:aws:ec2:{region}:{ACCOUNT}:vpc/{vpc_id}', f'arn:aws:ec2:{region}:{ACCOUNT}:subnet/{subnet}', ec2, vpc_id, subnet)


def routes(nm, global_id, core, segment, edge):
    out = nm.get_network_routes(GlobalNetworkId=global_id, RouteTableIdentifier={
        'CoreNetworkSegmentEdge': {'CoreNetworkId': core, 'SegmentName': segment, 'EdgeLocation': edge}})
    return sorted((r['DestinationCidrBlock'], r['Type'], r['State']) for r in out['NetworkRoutes'])


def main():
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            nm = team.client('networkmanager')
            global_id = nm.create_global_network(Description='cloud wan')['GlobalNetwork']['GlobalNetworkId']
            core = nm.create_core_network(GlobalNetworkId=global_id, PolicyDocument=policy(['us-east-1', 'ap-northeast-1']),
                                          ClientToken='core')['CoreNetwork']['CoreNetworkId']
            # The same client token replays the first result.
            again = nm.create_core_network(GlobalNetworkId=global_id, PolicyDocument=policy(['us-east-1', 'ap-northeast-1']), ClientToken='core')
            assert again['CoreNetwork']['CoreNetworkId'] == core
            # Without a LIVE policy no attachment can be created.
            prod_vpc = vpc(team, 'us-east-1', '10.11.0.0/16', 'us-east-1a')
            refused(lambda: nm.create_vpc_attachment(CoreNetworkId=core, VpcArn=prod_vpc[0], SubnetArns=[prod_vpc[1]]), 'ValidationException')
            nm.execute_core_network_change_set(CoreNetworkId=core, PolicyVersionId=1)
            edges = nm.get_core_network(CoreNetworkId=core)['CoreNetwork']['Edges']
            assert sorted((e['EdgeLocation'], e['Asn']) for e in edges) == [('ap-northeast-1', 64513), ('us-east-1', 64512)], edges

            dev_vpc = vpc(team, 'ap-northeast-1', '10.12.0.0/16', 'ap-northeast-1a')
            shared_vpc = vpc(team, 'us-east-1', '10.13.0.0/16', 'us-east-1b')
            prod = nm.create_vpc_attachment(CoreNetworkId=core, VpcArn=prod_vpc[0], SubnetArns=[prod_vpc[1]],
                                            Tags=[{'Key': 'segment', 'Value': 'prod'}])['VpcAttachment']['Attachment']
            dev = nm.create_vpc_attachment(CoreNetworkId=core, VpcArn=dev_vpc[0], SubnetArns=[dev_vpc[1]],
                                           Tags=[{'Key': 'segment', 'Value': 'dev'}])['VpcAttachment']['Attachment']
            shared = nm.create_vpc_attachment(CoreNetworkId=core, VpcArn=shared_vpc[0], SubnetArns=[shared_vpc[1]],
                                              Tags=[{'Key': 'segment', 'Value': 'shared'}])['VpcAttachment']['Attachment']
            assert prod['State'] == 'AVAILABLE' and prod['SegmentName'] == 'prod', prod
            assert dev['State'] == 'PENDING_ATTACHMENT_ACCEPTANCE' and dev['EdgeLocation'] == 'ap-northeast-1', dev
            assert shared['State'] == 'AVAILABLE', shared
            # A pending attachment is not routed until it is accepted.
            assert routes(nm, global_id, core, 'dev', 'ap-northeast-1') == [('10.13.0.0/16', 'PROPAGATED', 'ACTIVE')]
            assert nm.accept_attachment(AttachmentId=dev['AttachmentId'])['Attachment']['State'] == 'AVAILABLE'
            refused(lambda: nm.reject_attachment(AttachmentId=dev['AttachmentId']), 'ConflictException', 409)
            assert routes(nm, global_id, core, 'prod', 'us-east-1') == [
                ('10.11.0.0/16', 'PROPAGATED', 'ACTIVE'), ('10.13.0.0/16', 'PROPAGATED', 'ACTIVE'), ('192.0.2.0/24', 'STATIC', 'BLACKHOLE')]
            # The isolated shared segment receives the other segments, not its own attachments.
            assert routes(nm, global_id, core, 'shared', 'us-east-1') == [
                ('10.11.0.0/16', 'PROPAGATED', 'ACTIVE'), ('10.12.0.0/16', 'PROPAGATED', 'ACTIVE')]

            # A policy without the Tokyo edge cannot be executed while the dev attachment uses it.
            version = nm.put_core_network_policy(CoreNetworkId=core, PolicyDocument=policy(['us-east-1']), LatestVersionId=1)
            number = version['CoreNetworkPolicy']['PolicyVersionId']
            refused(lambda: nm.execute_core_network_change_set(CoreNetworkId=core, PolicyVersionId=number), 'ConflictException', 409)
            refused(lambda: nm.delete_core_network(CoreNetworkId=core), 'ConflictException', 409)
            pages, token = [], None
            while True:
                page = nm.list_attachments(CoreNetworkId=core, MaxResults=1, **({'NextToken': token} if token else {}))
                pages += [a['AttachmentId'] for a in page['Attachments']]
                token = page.get('NextToken')
                if not token:
                    break
            assert len(pages) == 3, pages
            refused(lambda: nm.create_connect_attachment(CoreNetworkId=core, EdgeLocation='us-east-1', TransportAttachmentId=prod['AttachmentId'],
                                                         Options={'Protocol': 'GRE'}), 'UnknownOperationException', 501)

            # The second team has its own database and sees nothing of the first.
            assert other.client('networkmanager').list_core_networks()['CoreNetworks'] == []

            team.stop()
            team.start()
            nm = team.client('networkmanager')
            live = nm.get_core_network_policy(CoreNetworkId=core)['CoreNetworkPolicy']
            assert live['PolicyVersionId'] == 1 and live['Alias'] == 'LIVE', live
            assert nm.get_vpc_attachment(AttachmentId=dev['AttachmentId'])['VpcAttachment']['Attachment']['State'] == 'AVAILABLE'
            assert routes(nm, global_id, core, 'shared', 'us-east-1') == [
                ('10.11.0.0/16', 'PROPAGATED', 'ACTIVE'), ('10.12.0.0/16', 'PROPAGATED', 'ACTIVE')]

            for attachment in (prod, dev, shared):
                assert nm.delete_attachment(AttachmentId=attachment['AttachmentId'])['Attachment']['State'] == 'DELETING'
            assert nm.delete_core_network(CoreNetworkId=core)['CoreNetwork']['State'] == 'DELETING'
            nm.delete_global_network(GlobalNetworkId=global_id)
            for _, _, ec2, vpc_id, subnet in (prod_vpc, dev_vpc, shared_vpc):
                ec2 = team.client('ec2', region=ec2.meta.region_name)
                ec2.delete_subnet(SubnetId=subnet)
                ec2.delete_vpc(VpcId=vpc_id)
            assert nm.list_core_networks()['CoreNetworks'] == []
        finally:
            team.stop()
            other.stop()
    print('Cloud WAN core network workflow passed')


if __name__ == '__main__':
    main()
