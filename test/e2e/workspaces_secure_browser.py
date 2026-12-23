"""Drive WorkSpaces Secure Browser portal associations through the real binary.

boto3 creates a VPC, two subnets in two Availability Zones and a security
group in native EC2, network settings and user settings over them, and two
portals that share the user settings. It checks association, refusal of
replacement and of deleting settings in use, IAM denial, release on portal
deletion, Region isolation and a restart. No AWS account, credentials or
network.
"""
import sys
import tempfile

from aws_catalog import Team, refused


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            ec2 = team.client('ec2')
            web = team.client('workspaces-web')
            vpc = ec2.create_vpc(CidrBlock='10.146.0.0/16')['Vpc']['VpcId']
            subnets = [ec2.create_subnet(VpcId=vpc, CidrBlock=f'10.146.{i}.0/24', AvailabilityZone=zone)['Subnet']['SubnetId']
                       for i, zone in ((1, 'us-east-1a'), (2, 'us-east-1b'), (3, 'us-east-1a'))]
            group = ec2.create_security_group(GroupName='secure-browser', Description='streaming', VpcId=vpc)['GroupId']

            # Network settings name native EC2 resources of this Region only.
            refused('ValidationException', lambda: web.create_network_settings(
                vpcId='vpc-0a1b2c3d', subnetIds=subnets[:2], securityGroupIds=[group]), 400)
            refused('ValidationException', lambda: web.create_network_settings(
                vpcId=vpc, subnetIds=[subnets[0], subnets[2]], securityGroupIds=[group]), 400)
            network = web.create_network_settings(vpcId=vpc, subnetIds=subnets[:2], securityGroupIds=[group])['networkSettingsArn']
            refused('ValidationException', lambda: web.update_network_settings(networkSettingsArn=network, subnetIds=[subnets[0], subnets[2]]), 400)

            user = web.create_user_settings(copyAllowed='Enabled', pasteAllowed='Enabled', downloadAllowed='Disabled',
                                            uploadAllowed='Disabled', printAllowed='Disabled')['userSettingsArn']
            other = web.create_user_settings(copyAllowed='Disabled', pasteAllowed='Disabled', downloadAllowed='Disabled',
                                             uploadAllowed='Disabled', printAllowed='Disabled')['userSettingsArn']
            front = web.create_portal(displayName='Front desk')['portalArn']
            lab = web.create_portal(displayName='Lab')['portalArn']

            answer = web.associate_user_settings(portalArn=front, userSettingsArn=user)
            assert answer['portalArn'] == front and answer['userSettingsArn'] == user, answer
            web.associate_user_settings(portalArn=lab, userSettingsArn=user)
            web.associate_network_settings(portalArn=front, networkSettingsArn=network)
            shared = web.get_user_settings(userSettingsArn=user)['userSettings']['associatedPortalArns']
            assert sorted(shared) == sorted([front, lab]), shared
            portal = web.get_portal(portalArn=front)['portal']
            assert portal['userSettingsArn'] == user and portal['networkSettingsArn'] == network and portal['portalStatus'] == 'Incomplete', portal
            refused('ConflictException', lambda: web.associate_user_settings(portalArn=front, userSettingsArn=other), 409)
            refused('ConflictException', lambda: web.delete_user_settings(userSettingsArn=user), 409)
            refused('ConflictException', lambda: web.delete_network_settings(networkSettingsArn=network), 409)

            # A principal allowed on the portal only cannot associate settings.
            team.control('PUT', '/_simulator/v1/iam/principals/browser-admin/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'workspaces-web:AssociateUserSettings', 'Resource': lab},
                {'Effect': 'Allow', 'Action': 'workspaces-web:DisassociateUserSettings', 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 'workspaces-web:DisassociateUserSettings', 'Resource': front}]})
            limited = team.client('workspaces-web', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'browser-admin'})['AccessToken'])
            refused('AccessDeniedException', lambda: limited.associate_user_settings(portalArn=lab, userSettingsArn=other), 403)
            refused('AccessDeniedException', lambda: limited.disassociate_user_settings(portalArn=front), 403)
            limited.disassociate_user_settings(portalArn=lab)
            refused('ResourceNotFoundException', lambda: web.disassociate_user_settings(portalArn=lab), 404)
            assert web.get_user_settings(userSettingsArn=user)['userSettings']['associatedPortalArns'] == [front]

            # Another Region does not see these resources.
            tokyo = team.client('workspaces-web', region='ap-northeast-1')
            refused('ResourceNotFoundException', lambda: tokyo.associate_user_settings(portalArn=lab, userSettingsArn=user), 404)
            assert tokyo.list_portals()['portals'] == []

            team.stop()
            team.start()
            web = team.client('workspaces-web')
            portal = web.get_portal(portalArn=front)['portal']
            assert portal['userSettingsArn'] == user and portal['networkSettingsArn'] == network, portal
            assert web.get_network_settings(networkSettingsArn=network)['networkSettings']['associatedPortalArns'] == [front]

            # Deleting the portal releases both settings, which can then go.
            web.delete_portal(portalArn=front)
            assert web.get_user_settings(userSettingsArn=user)['userSettings']['associatedPortalArns'] == []
            assert web.get_network_settings(networkSettingsArn=network)['networkSettings']['associatedPortalArns'] == []
            for delete in (lambda: web.delete_user_settings(userSettingsArn=user), lambda: web.delete_user_settings(userSettingsArn=other),
                           lambda: web.delete_network_settings(networkSettingsArn=network), lambda: web.delete_portal(portalArn=lab)):
                delete()
            assert web.list_portals()['portals'] == [] and web.list_user_settings()['userSettings'] == []
            # Browser settings associations stay unimplemented.
            refused('UnknownOperationException', lambda: web.disassociate_browser_settings(portalArn=lab), 501)
            ec2 = team.client('ec2')
            ec2.delete_security_group(GroupId=group)
            for subnet in subnets:
                ec2.delete_subnet(SubnetId=subnet)
            ec2.delete_vpc(VpcId=vpc)
        finally:
            if team.process:
                team.stop()
    print('workspaces secure browser e2e passed')


if __name__ == '__main__':
    sys.exit(main())
