"""Drive AWS Network Firewall firewalls with boto3 against the built binary, including a restart.

Run by hand: python3 -B test/e2e/network_firewall_firewalls.py (needs dist/tenkacloud-simulator).
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team


def refused(code, call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return error.response
    raise AssertionError(f'{call.__name__} succeeded; expected {code}')


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            nf = team.client('network-firewall')
            policy = nf.create_firewall_policy(FirewallPolicyName='edge', FirewallPolicy={
                'StatelessDefaultActions': ['aws:forward_to_sfe'], 'StatelessFragmentDefaultActions': ['aws:drop']})['FirewallPolicyResponse']['FirewallPolicyArn']
            other = nf.create_firewall_policy(FirewallPolicyName='strict', FirewallPolicy={
                'StatelessDefaultActions': ['aws:drop'], 'StatelessFragmentDefaultActions': ['aws:drop']})['FirewallPolicyResponse']['FirewallPolicyArn']
            created = nf.create_firewall(FirewallName='edge-fw', FirewallPolicyArn=policy, VpcId='vpc-0a1b2c3d',
                SubnetMappings=[{'SubnetId': 'subnet-0a1'}], Description='lab', Tags=[{'Key': 'team', 'Value': 'blue'}])
            firewall = created['Firewall']
            arn = firewall['FirewallArn']
            assert arn.endswith(':firewall/edge-fw'), arn
            assert firewall['DeleteProtection'] and firewall['SubnetChangeProtection'] and firewall['FirewallPolicyChangeProtection'], firewall
            assert created['FirewallStatus'] == {'Status': 'PROVISIONING', 'ConfigurationSyncStateSummary': 'PENDING'}, created['FirewallStatus']
            refused('InvalidRequestException', nf.create_firewall, FirewallName='tgw', FirewallPolicyArn=policy, TransitGatewayId='tgw-0a',
                AvailabilityZoneMappings=[{'AvailabilityZone': 'us-east-1a'}])
            token = nf.describe_firewall(FirewallName='edge-fw')['UpdateToken']
            refused('InvalidOperationException', nf.associate_firewall_policy, FirewallName='edge-fw', FirewallPolicyArn=other)
            refused('InvalidOperationException', nf.delete_firewall_policy, FirewallPolicyArn=policy)
            refused('InvalidTokenException', nf.update_firewall_description, FirewallName='edge-fw',
                UpdateToken='00000000-0000-4000-8000-000000000000', Description='lost')
            token = nf.update_firewall_policy_change_protection(FirewallArn=arn, UpdateToken=token, FirewallPolicyChangeProtection=False)['UpdateToken']
            token = nf.associate_firewall_policy(FirewallArn=arn, UpdateToken=token, FirewallPolicyArn=other)['UpdateToken']
            assert nf.describe_firewall_policy(FirewallPolicyArn=other)['FirewallPolicyResponse']['NumberOfAssociations'] == 1
            assert nf.describe_firewall_policy(FirewallPolicyArn=policy)['FirewallPolicyResponse']['NumberOfAssociations'] == 0
            nf.update_subnet_change_protection(FirewallName='edge-fw', SubnetChangeProtection=False)
            mappings = nf.associate_subnets(FirewallName='edge-fw', SubnetMappings=[{'SubnetId': 'subnet-0b2'}])['SubnetMappings']
            assert [m['SubnetId'] for m in mappings] == ['subnet-0a1', 'subnet-0b2'], mappings
            page = nf.list_firewalls(MaxResults=1)
            assert [f['FirewallName'] for f in page['Firewalls']] == ['edge-fw'] and 'NextToken' not in page, page
            refused('UnknownOperationException', nf.describe_firewall_metadata, FirewallArn=arn)
            # Another Region sees nothing.
            assert team.client('network-firewall', region='ap-northeast-1').list_firewalls()['Firewalls'] == []

            team.stop()
            team.start()
            nf = team.client('network-firewall')
            after = nf.describe_firewall(FirewallArn=arn)
            assert after['Firewall']['FirewallPolicyArn'] == other and len(after['Firewall']['SubnetMappings']) == 2, after
            assert after['Firewall']['Tags'] == [{'Key': 'team', 'Value': 'blue'}], after
            refused('InvalidOperationException', nf.delete_firewall, FirewallArn=arn)
            nf.update_firewall_delete_protection(FirewallArn=arn, DeleteProtection=False)
            assert nf.delete_firewall(FirewallArn=arn)['FirewallStatus']['Status'] == 'DELETING'
            refused('ResourceNotFoundException', nf.describe_firewall, FirewallArn=arn)
            nf.delete_firewall_policy(FirewallPolicyArn=other)
            nf.delete_firewall_policy(FirewallPolicyArn=policy)
            assert nf.list_firewalls()['Firewalls'] == []
        finally:
            team.stop()
    print('network firewall firewalls: ok')


if __name__ == '__main__':
    main()
