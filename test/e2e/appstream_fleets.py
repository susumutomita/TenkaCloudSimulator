"""Amazon WorkSpaces Applications fleets, stacks and the user pool through the
real binary and pinned boto3: Elastic fleet provisioning, fleet-stack and
user-stack associations, PassRole and tag authorization of a participant, two
teams and a restart. A start fails and no streaming session is created. Run by hand: no CI step
runs this script.
"""
import tempfile

from aws_catalog import Team, refused

ROLE = 'arn:aws:iam::000000000000:role/fleet-role'


def fleet(name, **extra):
    return {'Name': name, 'FleetType': 'ELASTIC', 'InstanceType': 'stream.standard.small', 'Platform': 'AMAZON_LINUX2',
            'MaxConcurrentSessions': 2, 'VpcConfig': {'SubnetIds': ['subnet-0a', 'subnet-0b']}, **extra}


def main():
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            ws = a.client('appstream')
            created = ws.create_fleet(**fleet('kiosk', IamRoleArn=ROLE, Tags={'team': 'a'}))['Fleet']
            assert created['State'] == 'STOPPED' and created['ComputeCapacityStatus']['Running'] == 0, created
            ws.create_stack(Name='front')
            ws.associate_fleet(FleetName='kiosk', StackName='front')
            ws.create_user(UserName='ana@example.com', AuthenticationType='USERPOOL', MessageAction='SUPPRESS')
            result = ws.batch_associate_user_stack(UserStackAssociations=[
                {'StackName': 'front', 'UserName': 'ana@example.com', 'AuthenticationType': 'USERPOOL'}])
            assert result['errors'] == [], result
            assert ws.describe_sessions(StackName='front', FleetName='kiosk')['Sessions'] == []
            ws.start_fleet(Name='kiosk')
            failed = ws.describe_fleets(Names=['kiosk'])['Fleets'][0]
            assert failed['State'] == 'STOPPED' and failed['FleetErrors'][0]['ErrorCode'] == 'FLEET_INSTANCE_PROVISIONING_FAILURE', failed
            refused('ResourceNotAvailableException', lambda: ws.create_streaming_url(StackName='front', FleetName='kiosk', UserId='user1'), 400)
            refused('ResourceNotFoundException', lambda: ws.expire_session(SessionId='s'), 400)
            refused('ResourceInUseException', lambda: ws.delete_stack(Name='front'), 400)

            # The other team's process, database and token see nothing.
            peer = b.client('appstream')
            assert peer.describe_fleets()['Fleets'] == []
            assert peer.describe_users(AuthenticationType='USERPOOL')['Users'] == []

            # A participant needs appstream:CreateFleet, iam:PassRole on the
            # role and appstream:TagResource for tags.
            def policy(*statements):
                a.control('PUT', '/_simulator/v1/iam/principals/builder/policy', {'Version': '2012-10-17', 'Statement': list(statements)})
            create = {'Effect': 'Allow', 'Action': 'appstream:CreateFleet', 'Resource': '*'}
            policy(create)
            token = a.control('POST', '/_simulator/v1/access', {'Principal': 'builder'})['AccessToken']
            builder = a.client('appstream', token)
            refused('AccessDeniedException', lambda: builder.create_fleet(**fleet('lab', IamRoleArn=ROLE)), 403)
            policy(create, {'Effect': 'Allow', 'Action': 'iam:PassRole', 'Resource': ROLE},
                   {'Effect': 'Deny', 'Action': 'iam:PassRole', 'Resource': ROLE})
            refused('AccessDeniedException', lambda: builder.create_fleet(**fleet('lab', IamRoleArn=ROLE)), 403)
            policy(create, {'Effect': 'Allow', 'Action': 'iam:PassRole', 'Resource': ROLE})
            refused('AccessDeniedException', lambda: builder.create_fleet(**fleet('lab', IamRoleArn=ROLE, Tags={'a': 'b'})), 403)
            assert [f['Name'] for f in ws.describe_fleets()['Fleets']] == ['kiosk']
            assert builder.create_fleet(**fleet('lab', IamRoleArn=ROLE))['Fleet']['IamRoleArn'] == ROLE

            a.stop()
            a.start()
            ws = a.client('appstream')
            assert sorted(f['Name'] for f in ws.describe_fleets()['Fleets']) == ['kiosk', 'lab']
            assert ws.list_associated_fleets(StackName='front')['Names'] == ['kiosk']
            assert ws.describe_user_stack_associations(StackName='front')['UserStackAssociations'][0]['UserName'] == 'ana@example.com'
            assert ws.list_tags_for_resource(ResourceArn=created['Arn'])['Tags'] == {'team': 'a'}

            ws.disassociate_fleet(FleetName='kiosk', StackName='front')
            ws.delete_stack(Name='front')
            assert ws.describe_user_stack_associations(UserName='ana@example.com', AuthenticationType='USERPOOL')['UserStackAssociations'] == []
            for name in ('kiosk', 'lab'):
                ws.delete_fleet(Name=name)
            ws.delete_user(UserName='ana@example.com', AuthenticationType='USERPOOL')
            assert ws.describe_fleets()['Fleets'] == [] and ws.describe_users(AuthenticationType='USERPOOL')['Users'] == []
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()
    print('appstream fleets e2e passed')


if __name__ == '__main__':
    main()
