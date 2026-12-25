"""Drive the configuration of AWS Security Agent with boto3 against the built binary.

The boto3 of scripts/requirements-test.txt has no Security Agent client. The
service-scripts job of a manual CI run starts this with the newer SDK of
test/e2e/requirements-newer-models.txt.
"""
import base64
from pathlib import Path
import sqlite3
import tempfile

from aws_catalog import Team, call, refused
from devops_agent_spaces import allow, invalid, signed_in

ARN = 'arn:aws:securityagent:us-east-1:000000000000:'


def requirement(name, **more):
    return {'name': name, 'description': 'Data is encrypted.', 'domain': 'Every store', 'evaluation': 'Encryption is on.', **more}


def fill(agent):
    """One application, agent space and pack with their content; returns the IDs."""
    application = call(agent, 'create_application', roleArn='arn:aws:iam::000000000000:role/web', tags={'team': 'red'})['applicationId']
    invalid(lambda: agent.create_application(defaultKmsKeyId='alias/a'))
    invalid(lambda: agent.create_application(idcInstanceArn='arn:aws:sso:::instance/ssoins-0123456789abcdef'))
    call(agent, 'update_application', applicationId=application, roleArn='arn:aws:iam::000000000000:role/other')
    got = call(agent, 'get_application', applicationId=application)
    assert got['roleArn'].endswith('role/other') and got['domain'].endswith('.simulator.invalid'), got
    assert [a['applicationId'] for a in call(agent, 'list_applications')['applicationSummaries']] == [application]

    bucket = {'s3Buckets': ['arn:aws:s3:::source']}
    space = call(agent, 'create_agent_space', name='shop', awsResources=bucket, tags={'team': 'red'},
                 codeReviewSettings={'controlsScanning': True, 'generalPurposeScanning': False})['agentSpaceId']
    invalid(lambda: agent.create_agent_space(name='shop', targetDomainIds=['d']))
    call(agent, 'update_agent_space', agentSpaceId=space, name='store')
    batch = call(agent, 'batch_get_agent_spaces', agentSpaceIds=[space, 'unknown'])
    assert batch['notFound'] == ['unknown'] and batch['agentSpaces'][0]['name'] == 'store' and batch['agentSpaces'][0]['awsResources'] == bucket, batch
    assert [s['name'] for s in call(agent, 'list_agent_spaces')['agentSpaceSummaries']] == ['store']
    here = {'agentSpaceId': space}
    for resource in ('application/' + application, 'agent-space/' + space):
        call(agent, 'tag_resource', resourceArn=ARN + resource, tags={'extra': 'x'})
        call(agent, 'untag_resource', resourceArn=ARN + resource, tagKeys=['extra'])
        assert call(agent, 'list_tags_for_resource', resourceArn=ARN + resource)['tags'] == {'team': 'red'}

    member = {**here, 'applicationId': application}
    call(agent, 'create_membership', **member, membershipId='ana', memberType='USER', config={'user': {'role': 'MEMBER'}})
    call(agent, 'create_membership', **member, membershipId='admins', memberType='GROUP')
    refused('ConflictException', lambda: agent.create_membership(**member, membershipId='ana', memberType='USER'), 409)
    listed = call(agent, 'list_memberships', **member, memberType='ALL')['membershipSummaries']
    assert [m['membershipId'] for m in listed] == ['ana', 'admins'] and listed[0]['createdBy'].startswith('arn:aws:iam::'), listed
    call(agent, 'delete_membership', **member, membershipId='admins', memberType='GROUP')
    assert [m['membershipId'] for m in agent.list_memberships(**member)['membershipSummaries']] == ['ana']

    pack = call(agent, 'create_security_requirement_pack', name='baseline', description='ours')
    assert pack['status'] == 'ENABLED', pack
    pack = {'packId': pack['packId']}
    refused('ConflictException', lambda: agent.create_security_requirement_pack(name='baseline'), 409)
    made = call(agent, 'batch_create_security_requirements', **pack, securityRequirements=[requirement('encrypt'), requirement('encrypt'), requirement('x' * 81), requirement('log')])
    assert [r['name'] for r in made['securityRequirements']] == ['encrypt', 'log'], made
    assert [(e['securityRequirementName'], e['code']) for e in made['errors']] == [('encrypt', 'ConflictException'), ('x' * 81, 'ValidationException')], made
    refused('ServiceQuotaExceededException', lambda: agent.batch_create_security_requirements(**pack, securityRequirements=[requirement(f'r{i}') for i in range(29)]), 402)
    changed = call(agent, 'batch_update_security_requirements', **pack, securityRequirements=[{'name': 'encrypt', 'remediation': 'Turn it on.'}, {'name': 'none', 'domain': 'x'}])
    assert changed['updatedSecurityRequirementNames'] == ['encrypt'] and changed['errors'][0]['code'] == 'ResourceNotFoundException', changed
    deleted = call(agent, 'batch_delete_security_requirements', **pack, securityRequirementNames=['log', 'none'])
    assert deleted['deletedSecurityRequirementNames'] == ['log'] and len(deleted['errors']) == 1, deleted
    got = call(agent, 'batch_get_security_requirements', **pack, securityRequirementNames=['encrypt'])['securityRequirements'][0]
    assert got['remediation'] == 'Turn it on.' and got['domain'] == 'Every store', got
    assert [r['name'] for r in call(agent, 'list_security_requirements', **pack)['securityRequirementSummaries']] == ['encrypt']
    call(agent, 'update_security_requirement_pack', **pack, status='DISABLED')
    got = call(agent, 'get_security_requirement_pack', **pack)
    assert (got['name'], got['status'], got['managementType']) == ('baseline', 'DISABLED', 'CUSTOMER_MANAGED'), got
    assert len(call(agent, 'list_security_requirement_packs', filter={'status': 'DISABLED'})['securityRequirementPackSummaries']) == 1
    assert agent.list_security_requirement_packs(filter={'managementType': 'AWS_MANAGED'})['securityRequirementPackSummaries'] == []

    note = call(agent, 'add_artifact', **here, artifactContent='# Entwürfe'.encode(), artifactType='MD', fileName='design.md')['artifactId']
    # A file far above the 256 KiB of an ordinary request.
    big = bytes(range(256)) * 8192
    picture = agent.add_artifact(**here, artifactContent=big, artifactType='PNG', fileName='x.png')['artifactId']
    assert call(agent, 'get_artifact', **here, artifactId=note)['artifact'] == {'contents': '# Entwürfe', 'type': 'MD'}
    assert base64.b64decode(agent.get_artifact(**here, artifactId=picture)['artifact']['contents']) == big
    invalid(lambda: agent.add_artifact(**here, artifactContent=big + b'x', artifactType='PNG', fileName='x.png'))
    invalid(lambda: agent.add_artifact(**here, artifactContent=b'x', artifactType='MD', fileName='../x.md'))
    assert [a['fileName'] for a in call(agent, 'list_artifacts', **here)['artifactSummaries']] == ['design.md', 'x.png']
    assert len(call(agent, 'batch_get_artifact_metadata', **here, artifactIds=[note, 'unknown'])['artifactMetadataList']) == 1
    call(agent, 'delete_artifact', **here, artifactId=picture)

    # No assessment exists, and none can be started.
    refused('UnknownOperationException', lambda: agent.list_findings(**here), 501)
    refused('UnknownOperationException', lambda: agent.create_pentest(**here, title='all'), 501)
    return application, space, pack['packId'], note


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            application, space, pack, note = fill(team.client('securityagent'))
            reader = signed_in(team, 'securityagent', 'security-reader', allow(['securityagent:Get*', 'securityagent:BatchGet*'], ARN + 'agent-space/' + space),
                               allow(['securityagent:CreateApplication', 'securityagent:UpdateAgentSpace']))
            assert reader.get_artifact(agentSpaceId=space, artifactId=note)['fileName'] == 'design.md'
            for denied in (lambda: reader.delete_artifact(agentSpaceId=space, artifactId=note), lambda: reader.list_agent_spaces(),
                           lambda: reader.batch_get_agent_spaces(agentSpaceIds=[space, 'unknown']), lambda: reader.get_security_requirement_pack(packId=pack),
                           lambda: reader.create_application(roleArn='arn:aws:iam::000000000000:role/web'),
                           lambda: reader.update_agent_space(agentSpaceId=space, awsResources={'iamRoles': ['arn:aws:iam::000000000000:role/web']})):
                refused('AccessDeniedException', denied, 403)
            stranger = other.client('securityagent')
            assert stranger.list_agent_spaces()['agentSpaceSummaries'] == [] and stranger.list_applications()['applicationSummaries'] == []
            refused('ResourceNotFoundException', lambda: stranger.get_artifact(agentSpaceId=space, artifactId=note), 404)
            assert team.client('securityagent', region='ap-northeast-1').list_agent_spaces()['agentSpaceSummaries'] == []

            team.stop()
            team.start()
            agent = team.client('securityagent')
            assert agent.get_artifact(agentSpaceId=space, artifactId=note)['artifact']['contents'] == '# Entwürfe'
            assert agent.batch_get_security_requirements(packId=pack, securityRequirementNames=['encrypt'])['errors'] == []
            assert len(agent.list_memberships(agentSpaceId=space, applicationId=application)['membershipSummaries']) == 1
            call(agent, 'delete_agent_space', agentSpaceId=space)
            call(agent, 'delete_application', applicationId=application)
            call(agent, 'delete_security_requirement_pack', packId=pack)
            refused('ResourceNotFoundException', lambda: agent.get_artifact(agentSpaceId=space, artifactId=note), 404)
            refused('ResourceNotFoundException', lambda: agent.get_application(applicationId=application), 404)
            team.stop()
            with sqlite3.connect(team.database) as state:
                for table in ('aws_security_agent_artifacts', "aws_catalog_resources WHERE service='securityagent'"):
                    assert state.execute('SELECT count(*) FROM ' + table).fetchone() == (0,), table
        finally:
            for simulator in (team, other):
                if simulator.process:
                    simulator.stop()
    print('AWS Security Agent configuration: ok')


if __name__ == '__main__':
    main()
