"""Drive AWS Mainframe Modernization applications, versions and environments with boto3 against the built binary.

Two teams run as separate simulator processes with their own SQLite file and
token authority. Each team creates a VPC, two subnets and a security group in
native EC2, creates a runtime environment on them, creates an application from
an inline definition and two further versions, reads every version back with
its definition, pages the version list, checks Region isolation and the refusal
of a subnet that native EC2 does not have, checks a participant identity with
allow, explicit deny and default deny (including iam:PassRole and
m2:TagResource on create), confirms that a version without batch settings is not
deployed, restarts both teams, reads the same state back, and deletes everything.
m2_batch.py deploys an application and runs its batch jobs.

Run by hand against dist/tenkacloud-simulator (CI does not run this script).
Needs boto3 and botocore at the versions pinned in scripts/requirements-test.txt.
"""
import os
import tempfile

from aws_catalog import Team, call, refused

ROLE = 'arn:aws:iam::000000000000:role/m2-runtime'


def network(team):
    ec2 = team.client('ec2')
    vpc = call(ec2, 'create_vpc', CidrBlock='10.40.0.0/16')['Vpc']['VpcId']
    subnets = [call(ec2, 'create_subnet', VpcId=vpc, CidrBlock=f'10.40.{i}.0/24', AvailabilityZone=f'us-east-1{zone}')['Subnet']['SubnetId']
               for i, zone in ((1, 'a'), (2, 'b'))]
    group = call(ec2, 'create_security_group', GroupName='m2-runtime', Description='m2 runtime', VpcId=vpc)['GroupId']
    return {'vpc': vpc, 'subnets': subnets, 'group': group}


def setup(team, name):
    net = network(team)
    m2 = team.client('m2')
    env = call(m2, 'create_environment', name=name + '-env', engineType='microfocus', engineVersion='8.0.6', instanceType='M2.m5.large',
               subnetIds=net['subnets'], securityGroupIds=[net['group']], preferredMaintenanceWindow='sun:23:45-mon:00:15',
               highAvailabilityConfig={'desiredCapacity': 2}, tags={'team': name})['environmentId']
    app = call(m2, 'create_application', name=name + '-app', engineType='microfocus', roleArn=ROLE,
               definition={'content': '{"template-version":"2.0","team":"%s"}' % name}, tags={'team': name})['applicationId']
    call(m2, 'update_application', applicationId=app, currentApplicationVersion=1, definition={'content': '{"template-version":"2.0","v":2}'})
    call(m2, 'update_application', applicationId=app, currentApplicationVersion=2, description='third')
    return {'net': net, 'env': env, 'app': app}


def versions(m2, app):
    out, token = [], None
    while True:
        page = call(m2, 'list_application_versions', applicationId=app, maxResults=2, **({'nextToken': token} if token else {}))
        out += [v['applicationVersion'] for v in page['applicationVersions']]
        token = page.get('nextToken')
        if not token:
            return out


def readback(team, scene):
    m2 = team.client('m2')
    env = call(m2, 'get_environment', environmentId=scene['env'])
    definitions = [call(m2, 'get_application_version', applicationId=scene['app'], applicationVersion=v)['definitionContent']
                   for v in versions(m2, scene['app'])]
    return (env['status'], env['vpcId'], sorted(env['subnetIds']), env['securityGroupIds'], env['preferredMaintenanceWindow'],
            env['highAvailabilityConfig'], definitions, call(m2, 'get_application', applicationId=scene['app'])['latestVersion']['applicationVersion'])


def denial(team, scene):
    app_arn = 'arn:aws:m2:us-east-1:000000000000:app/' + scene['app']
    team.control('PUT', '/_simulator/v1/iam/principals/reader/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['m2:Get*', 'm2:List*', 'm2:CreateApplication'], 'Resource': '*'},
        {'Effect': 'Deny', 'Action': 'm2:GetApplicationVersion', 'Resource': app_arn}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'reader'})['AccessToken']
    reader = team.client('m2', token=token)
    m2 = team.client('m2')
    before = (call(m2, 'list_applications')['applications'], call(m2, 'list_environments')['environments'])
    assert call(reader, 'get_application', applicationId=scene['app'])['name'].endswith('-app')
    refused('AccessDeniedException', lambda: reader.get_application_version(applicationId=scene['app'], applicationVersion=1), 403)  # explicit deny
    refused('AccessDeniedException', lambda: reader.create_environment(name='intruder', engineType='microfocus', engineVersion='8.0.6',
            instanceType='M2.m5.large', subnetIds=scene['net']['subnets'], securityGroupIds=[scene['net']['group']]), 403)  # no allow
    refused('AccessDeniedException', lambda: reader.create_application(name='intruder', engineType='microfocus', roleArn=ROLE,
            definition={'content': '{}'}), 403)  # no iam:PassRole
    refused('AccessDeniedException', lambda: reader.create_application(name='intruder', engineType='microfocus',
            definition={'content': '{}'}, tags={'t': '1'}), 403)  # no m2:TagResource
    assert (call(m2, 'list_applications')['applications'], call(m2, 'list_environments')['environments']) == before


def main():
    with tempfile.TemporaryDirectory() as root:
        teams = {}
        for name in ('a', 'b'):
            os.mkdir(f'{root}/{name}')
            teams[name] = Team(f'{root}/{name}')
            teams[name].start()
        try:
            scenes = {name: setup(team, 'team-' + name) for name, team in teams.items()}
            ma, mb = teams['a'].client('m2'), teams['b'].client('m2')
            a, b = scenes['a'], scenes['b']
            env = call(ma, 'get_environment', environmentId=a['env'])
            assert env['status'] == 'Available' and env['vpcId'] == a['net']['vpc'] and env['engineVersion'] == '8.0.6', env
            assert versions(ma, a['app']) == [1, 2, 3]
            third = call(ma, 'get_application_version', applicationId=a['app'], applicationVersion=3)
            assert third['definitionContent'] == '{"template-version":"2.0","v":2}' and third['description'] == 'third', third
            assert [e['name'] for e in call(mb, 'list_environments')['environments']] == ['team-b-env']
            refused('ResourceNotFoundException', lambda: mb.get_application(applicationId=a['app']), 404)

            west = teams['a'].client('m2', region='us-west-2')
            assert call(west, 'list_environments')['environments'] == []
            refused('ValidationException', lambda: west.create_environment(name='west-env', engineType='microfocus', engineVersion='8.0.6',
                    instanceType='M2.m5.large', subnetIds=a['net']['subnets'], securityGroupIds=[a['net']['group']]), 400)
            refused('ValidationException', lambda: ma.create_environment(name='bad-env', engineType='microfocus', engineVersion='8.0.6',
                    instanceType='M2.m5.large', subnetIds=['subnet-00000000'], securityGroupIds=[a['net']['group']]), 400)
            refused('ConflictException', lambda: west.create_environment(name='team-a-env', engineType='microfocus', engineVersion='8.0.6',
                    instanceType='M2.m5.large', subnetIds=['subnet-00000000'], securityGroupIds=['sg-00000000']), 409)
            assert len(call(ma, 'list_environments')['environments']) == 1

            denial(teams['a'], a)
            refused('ValidationException', lambda: ma.create_deployment(applicationId=a['app'], applicationVersion=3, environmentId=a['env']), 400)
            refused('ConflictException', lambda: ma.start_application(applicationId=a['app']), 409)

            expected = {name: readback(team, scenes[name]) for name, team in teams.items()}
            for team in teams.values():
                team.stop()
                team.start()
            for name, team in teams.items():
                assert readback(team, scenes[name]) == expected[name], name

            for name, team in teams.items():
                m2, ec2, scene = team.client('m2'), team.client('ec2'), scenes[name]
                call(m2, 'delete_application', applicationId=scene['app'])
                call(m2, 'delete_environment', environmentId=scene['env'])
                assert call(m2, 'list_applications')['applications'] == [] and call(m2, 'list_environments')['environments'] == []
                call(ec2, 'delete_security_group', GroupId=scene['net']['group'])
                for subnet in scene['net']['subnets']:
                    call(ec2, 'delete_subnet', SubnetId=subnet)
                call(ec2, 'delete_vpc', VpcId=scene['net']['vpc'])
        finally:
            for team in teams.values():
                if team.process is not None:
                    team.stop()
    print('AWS Mainframe Modernization: two teams, native EC2 networking, environments, application versions with definitions, '
          'version pages, Region isolation, identity allow and deny, refused deployments, restart readback and cleanup passed.')


if __name__ == '__main__':
    main()
