"""Drive an AWS Firewall Manager Shield Advanced policy with boto3 against the built simulator.

Creates the local organization, the Shield Advanced subscription, the default
administrator and a real local Application Load Balancer, then audits and
remediates it with a Firewall Manager policy, across a process restart and for
a second team that shares nothing. No AWS account or network is used; the SDK
is held to the loopback origin.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

ACCOUNT = '000000000000'
LOAD_BALANCER = 'AWS::ElasticLoadBalancingV2::LoadBalancer'


def refused(call, code, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'expected {code}')


def load_balancer(team, name):
    ec2, elb = team.client('ec2'), team.client('elbv2')
    vpc = ec2.create_vpc(CidrBlock='10.93.0.0/16')['Vpc']['VpcId']
    subnets = [ec2.create_subnet(VpcId=vpc, CidrBlock=f'10.93.{i}.0/24', AvailabilityZone='us-east-1' + zone)['Subnet']['SubnetId']
               for i, zone in enumerate('ab')]
    group = ec2.create_security_group(GroupName=name, Description='Firewall Manager target', VpcId=vpc)['GroupId']
    return elb.create_load_balancer(Name=name, Subnets=subnets, SecurityGroups=[group])['LoadBalancers'][0]['LoadBalancerArn']


def policy(name, remediate):
    return {'PolicyName': name, 'SecurityServicePolicyData': {'Type': 'SHIELD_ADVANCED'}, 'ResourceType': LOAD_BALANCER,
            'ExcludeResourceTags': False, 'RemediationEnabled': remediate}


def result(fms, policy_id):
    [status] = fms.list_compliance_status(PolicyId=policy_id)['PolicyComplianceStatusList']
    assert status['MemberAccount'] == ACCOUNT and status['PolicyOwner'] == ACCOUNT, status
    [evaluation] = status['EvaluationResults']
    return evaluation['ComplianceStatus'], evaluation['ViolatorCount']


def main():
    with tempfile.TemporaryDirectory() as directory, tempfile.TemporaryDirectory() as other_directory:
        team, other = Team(directory), Team(other_directory)
        team.start()
        other.start()
        try:
            fms, shield, organizations = team.client('fms'), team.client('shield'), team.client('organizations')
            # Nothing works before the prerequisites exist.
            refused(fms.get_admin_account, 'ResourceNotFoundException')
            refused(lambda: fms.associate_admin_account(AdminAccount=ACCOUNT), 'InvalidOperationException')
            organizations.create_organization()
            refused(lambda: fms.put_policy(Policy=policy('early', False)), 'InvalidOperationException')
            fms.associate_admin_account(AdminAccount=ACCOUNT)
            assert fms.get_admin_account()['RoleStatus'] == 'READY'
            refused(lambda: fms.put_policy(Policy=policy('no-subscription', False)), 'InvalidOperationException')
            shield.create_subscription()

            first = load_balancer(team, 'fms-first')
            created = fms.put_policy(Policy=policy('edge', False), TagList=[{'Key': 'team', 'Value': 'a'}])
            current, arn = created['Policy'], created['PolicyArn']
            policy_id = current['PolicyId']
            assert arn == f'arn:aws:fms:us-east-1:{ACCOUNT}:policy/{policy_id}' and current['PolicyStatus'] == 'ACTIVE', created
            assert result(fms, policy_id) == ('NON_COMPLIANT', 1)
            detail = fms.get_compliance_detail(PolicyId=policy_id, MemberAccount=ACCOUNT)['PolicyComplianceDetail']
            assert detail['Violators'] == [{'ResourceId': first, 'ViolationReason': 'RESOURCE_MISSING_SHIELD_PROTECTION', 'ResourceType': LOAD_BALANCER}], detail
            assert not shield.list_protections()['Protections']

            # A stale update token changes nothing; the current one turns remediation on.
            stale = dict(current, PolicyUpdateToken='1:stale', RemediationEnabled=True)
            refused(lambda: fms.put_policy(Policy=stale), 'InvalidInputException')
            current = fms.put_policy(Policy=dict(current, RemediationEnabled=True))['Policy']
            [protection] = shield.list_protections()['Protections']
            assert protection['ResourceArn'] == first and protection['Name'] == 'FMManagedShieldProtection-' + policy_id, protection
            assert result(fms, policy_id) == ('COMPLIANT', 0)

            # A load balancer created later is found on read and protected by the next PutPolicy.
            second = load_balancer(team, 'fms-second')
            assert result(fms, policy_id) == ('NON_COMPLIANT', 1)
            assert fms.get_compliance_detail(PolicyId=policy_id, MemberAccount=ACCOUNT)['PolicyComplianceDetail']['Violators'][0]['ResourceId'] == second

            # Another Region and another team see neither the policy nor the resources.
            assert not team.client('fms', region='ap-northeast-1').list_policies()['PolicyList']
            refused(lambda: team.client('fms', region='ap-northeast-1').get_policy(PolicyId=policy_id), 'ResourceNotFoundException')
            refused(other.client('fms').get_admin_account, 'ResourceNotFoundException')
            refused(other.client('fms').list_policies, 'InvalidOperationException')

            # A participant may read compliance but not change the policy.
            team.control('PUT', '/_simulator/v1/iam/principals/auditor/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['fms:ListComplianceStatus', 'fms:GetPolicy'], 'Resource': arn},
                {'Effect': 'Deny', 'Action': 'fms:DeletePolicy', 'Resource': '*'}]})
            auditor = team.client('fms', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'auditor'})['AccessToken'])
            assert result(auditor, policy_id) == ('NON_COMPLIANT', 1)
            refused(lambda: auditor.delete_policy(PolicyId=policy_id), 'AccessDeniedException', 403)
            refused(lambda: auditor.put_policy(Policy=current), 'AccessDeniedException', 403)
            refused(auditor.list_policies, 'AccessDeniedException', 403)

            # Unbound official operations are refused, not simulated.
            refused(fms.list_member_accounts, 'UnknownOperationException', 501)
            refused(lambda: fms.put_policy(Policy=dict(policy('waf', False), SecurityServicePolicyData={'Type': 'WAFV2'})), 'InvalidInputException')

            team.stop()
            team.start()
            fms, shield = team.client('fms'), team.client('shield')
            assert fms.get_admin_account()['AdminAccount'] == ACCOUNT
            stored = fms.get_policy(PolicyId=policy_id)
            assert stored['Policy'] == current and stored['PolicyArn'] == arn, stored
            assert fms.list_tags_for_resource(ResourceArn=arn)['TagList'] == [{'Key': 'team', 'Value': 'a'}]
            assert result(fms, policy_id) == ('NON_COMPLIANT', 1)
            fms.put_policy(Policy=stored['Policy'])
            assert {p['ResourceArn'] for p in shield.list_protections()['Protections']} == {first, second}
            assert result(fms, policy_id) == ('COMPLIANT', 0)

            # Cleanup: the policy goes, the protections stay until Shield deletes them.
            fms.delete_policy(PolicyId=policy_id, DeleteAllPolicyResources=True)
            refused(lambda: fms.get_policy(PolicyId=policy_id), 'ResourceNotFoundException')
            assert len(shield.list_protections()['Protections']) == 2
            for protection in shield.list_protections()['Protections']:
                shield.delete_protection(ProtectionId=protection['Id'])
            fms.disassociate_admin_account()
            refused(fms.get_admin_account, 'ResourceNotFoundException')
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('Firewall Manager administrator, Shield Advanced policy audit and remediation of real local load balancers, '
          'participant IAM, Region and team isolation, restart and cleanup passed.')


if __name__ == '__main__':
    main()
