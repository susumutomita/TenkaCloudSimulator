"""Drive Amazon Elastic VMware Service environments against the built binary.

The script creates environments through boto3, checks the documented refusals
for hosts and VLANs of an environment that never leaves CREATING, and the VLAN
subnets and failed hosts of a self-deployed one, which EC2 sees too. It denies a
participant without the evs actions, restarts the process, and checks that a
second team (its own process, database and token authority) sees nothing.
Licence keys are generated per run. It needs the SDK of
requirements-newer-models.txt. Run by hand:
python3 -B test/e2e/evs_environment.py
"""
import secrets
import string
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

VLANS = ['vmkManagement', 'vmManagement', 'vMotion', 'vSan', 'vTep', 'edgeVTep', 'nsxUplink', 'hcx', 'expansionVlan1', 'expansionVlan2']
APPLIANCES = ['vCenter', 'nsx', 'nsxManager1', 'nsxManager2', 'nsxManager3', 'nsxEdge1', 'nsxEdge2', 'sddcManager', 'cloudBuilder']


def licence_key():
    """A key of the documented five-by-five form, generated per run."""
    alphabet = string.ascii_uppercase + string.digits
    return '-'.join(''.join(secrets.choice(alphabet) for _ in range(5)) for _ in range(5))


def request(name, octet):
    return {
        'environmentName': name, 'vpcId': 'vpc-0123456789abcdef0', 'serviceAccessSubnetId': 'subnet-0123456789abcdef0',
        'vcfVersion': 'VCF-5.2.1', 'termsAccepted': True, 'siteId': 'site-1',
        'licenseInfo': [{'solutionKey': licence_key(), 'vsanKey': licence_key()}],
        'initialVlans': {member: {'cidr': f'10.{octet}.{i}.0/24'} for i, member in enumerate(VLANS)},
        'hosts': [{'hostName': f'{name}-esx{i}', 'keyName': 'ops-key', 'instanceType': 'i4i.metal'} for i in range(1, 5)],
        'connectivityInfo': {'privateRouteServerPeerings': ['rsp-0a1', 'rsp-0b2']},
        'vcfHostnames': {member: f'{name}-{member.lower()}' for member in APPLIANCES},
    }


def self_deployed(team, evs):
    """Create and use an environment whose VLAN subnets are in the team's EC2."""
    ec2 = team.client('ec2')
    vpc = ec2.create_vpc(CidrBlock='10.80.0.0/16')['Vpc']['VpcId']
    access = ec2.create_subnet(VpcId=vpc, CidrBlock='10.80.100.0/24', AvailabilityZone='us-east-1b')['Subnet']['SubnetId']
    ask = {'environmentName': 'self', 'vpcId': vpc, 'serviceAccessSubnetId': access, 'vcfVersion': 'SELF_DEPLOYED', 'termsAccepted': True,
           'initialVlans': {member: {'cidr': f'10.80.{i}.0/24'} for i, member in enumerate(VLANS)}}

    def subnets():
        return {s['SubnetId']: s for s in ec2.describe_subnets()['Subnets'] if s['VpcId'] == vpc}
    refused(lambda: evs.create_environment(**ask, siteId='site-1'), 'ValidationException')
    outside = {**ask, 'initialVlans': {**ask['initialVlans'], 'hcx': {'cidr': '10.81.7.0/24'}}}
    assert 'VPC' in refused(lambda: evs.create_environment(**outside), 'ValidationException')
    taken = {**ask, 'initialVlans': {**ask['initialVlans'], 'hcx': {'cidr': '10.80.100.0/28'}}}
    assert 'overlaps' in refused(lambda: evs.create_environment(**taken), 'ValidationException')
    assert len(subnets()) == 1, 'a refused create left subnets'

    made = evs.create_environment(**ask)['environment']
    name = {'environmentId': made['environmentId']}
    assert made['environmentState'] == 'CREATING', made
    env = evs.get_environment(**name)['environment']
    assert env['environmentState'] == 'CREATED' and env['environmentStatus'] == 'UNKNOWN' and 'checks' not in env, env
    vlans = [v for page in evs.get_paginator('list_environment_vlans').paginate(**name, PaginationConfig={'PageSize': 3}) for v in page['environmentVlans']]
    assert [v['functionName'] for v in vlans] == VLANS and {v['vlanState'] for v in vlans} == {'CREATED'}, vlans
    seen = subnets()
    assert all(seen[v['subnetId']]['CidrBlock'] == v['cidr'] and seen[v['subnetId']]['AvailabilityZone'] == 'us-east-1b' for v in vlans), seen
    for subnet in (vlans[0]['subnetId'], access):
        refused(lambda: ec2.delete_subnet(SubnetId=subnet), 'DependencyViolation')

    # The documented next step: a VLAN subnet gets a route table.
    table = ec2.create_route_table(VpcId=vpc)['RouteTable']['RouteTableId']
    ec2.associate_route_table(RouteTableId=table, SubnetId=vlans[0]['subnetId'])
    refused(lambda: ec2.delete_route_table(RouteTableId=table), 'DependencyViolation')

    # Neither another environment in this VPC nor a caller without ec2:CreateSubnet.
    second = {**ask, 'environmentName': 'second', 'initialVlans': {member: {'cidr': f'10.80.{i + 20}.0/24'} for i, member in enumerate(VLANS)}}
    assert 'already uses this VPC' in refused(lambda: evs.create_environment(**second), 'ValidationException')
    team.control('PUT', '/_simulator/v1/iam/principals/evs-only/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'evs:*', 'Resource': '*'}]})
    limited = team.client('evs', team.control('POST', '/_simulator/v1/access', {'Principal': 'evs-only'})['AccessToken'])
    refused(lambda: limited.create_environment(**{**second, 'vpcId': 'vpc-0123456789abcdef0'}), 'AccessDeniedException', 403)
    assert len(subnets()) == 11, 'a refused create left subnets'

    host = evs.create_environment_host(**name, esxVersion='ESXi-8.0', host={'hostName': 'self-esx1', 'keyName': 'ops-key', 'instanceType': 'r7i.metal-24xl'})['host']
    assert host['hostState'] == 'CREATE_FAILED' and 'bare-metal' in host['stateDetails'] and 'ec2InstanceId' not in host, host
    assert 'host' in refused(lambda: evs.delete_environment(**name), 'ValidationException')
    return name, vlans, vpc, access, table


def refused(call, code, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return error.response['Error']['Message']
    raise AssertionError(f'expected {code}')


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            evs = team.client('evs')
            env = evs.create_environment(**request('lab', 1), tags={'team': 'vmware'})['environment']
            env_id, arn = env['environmentId'], env['environmentArn']
            assert env['environmentState'] == 'CREATING' and 'does not' in env['stateDetails'], env
            for absent in ('environmentStatus', 'checks', 'credentials'):
                assert absent not in env, env
            name, vlans, vpc, access, table = self_deployed(team, evs)
            evs.create_environment(**request('lab2', 2))
            # The fourth environment exceeds the documented default quota of 3.
            assert 'quota' in refused(lambda: evs.create_environment(**request('lab4', 4)), 'ValidationException')
            pages = evs.get_paginator('list_environments').paginate(PaginationConfig={'PageSize': 2})
            listed = [s['environmentId'] for page in pages for s in page['environmentSummaries']]
            assert len(listed) == 3 and listed[0] == env_id, listed
            assert 'still initializing' in refused(lambda: evs.list_environment_hosts(environmentId=env_id), 'ValidationException')
            refused(lambda: evs.list_environment_vlans(environmentId=env_id), 'ValidationException')
            refused(lambda: evs.create_environment_host(environmentId=env_id, host={'hostName': 'lab-esx5', 'keyName': 'ops-key', 'instanceType': 'i4i.metal'}), 'ValidationException')
            refused(lambda: evs.delete_environment_host(environmentId=env_id, hostName='lab-esx1'), 'ValidationException')
            refused(lambda: evs.associate_eip_to_vlan(environmentId=env_id, vlanName='hcx', allocationId='eipalloc-0123456789'), 'UnknownOperationException', 501)
            # An ARN of another Region does not reach this Region's environment,
            # even with the same environment ID.
            foreign = arn.replace(':us-east-1:', ':us-west-2:')
            message = refused(lambda: evs.tag_resource(resourceArn=foreign, tags={'stolen': 'yes'}), 'ResourceNotFoundException')
            assert foreign in message, message
            assert evs.list_tags_for_resource(resourceArn=arn)['tags'] == {'team': 'vmware'}

            # A participant without evs actions learns nothing and changes nothing.
            team.control('PUT', '/_simulator/v1/iam/principals/evs-nobody/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = team.control('POST', '/_simulator/v1/access', {'Principal': 'evs-nobody'})['AccessToken']
            stranger = team.client('evs', nobody)
            refused(lambda: stranger.get_environment(environmentId=env_id), 'AccessDeniedException', 403)
            refused(lambda: stranger.delete_environment(environmentId=env_id), 'AccessDeniedException', 403)

            # Another team's process sees none of it.
            refused(lambda: other.client('evs').get_environment(environmentId=env_id), 'ResourceNotFoundException')
            assert other.client('evs').list_environments()['environmentSummaries'] == []

            team.stop()
            team.start()
            evs = team.client('evs')
            after = evs.get_environment(environmentId=env_id)['environment']
            assert after['environmentState'] == 'CREATING' and after['createdAt'] == env['createdAt'], after
            assert evs.list_tags_for_resource(resourceArn=arn)['tags'] == {'team': 'vmware'}
            assert evs.list_environment_vlans(**name)['environmentVlans'] == vlans
            assert [h['hostState'] for h in evs.list_environment_hosts(**name)['environmentHosts']] == ['CREATE_FAILED']
            assert evs.delete_environment_host(**name, hostName='SELF-ESX1')['host']['hostState'] == 'DELETED'
            for summary in evs.list_environments()['environmentSummaries']:
                deleted = evs.delete_environment(environmentId=summary['environmentId'])['environment']
                assert deleted['environmentState'] == 'DELETED', deleted
            assert evs.list_environments()['environmentSummaries'] == []
            refused(lambda: evs.get_environment(environmentId=env_id), 'ResourceNotFoundException')
            # The VLAN subnets and their route table association are gone.
            ec2 = team.client('ec2')
            ec2.delete_route_table(RouteTableId=table)
            ec2.delete_subnet(SubnetId=access)
            ec2.delete_vpc(VpcId=vpc)
        finally:
            team.stop()
            other.stop()
    print('EVS environments with a VCF version stayed CREATING, a self-deployed one kept its VLAN subnets across a restart, '
          'a participant without access and another team saw nothing, and deletion removed every environment.')


if __name__ == '__main__':
    main()
