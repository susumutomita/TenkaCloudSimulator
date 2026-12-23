"""AWS CodeBuild builds through the real binary and boto3.

Two teams (separate processes, databases and tokens) run the bounded build
fixture in real time: a succeeding build, a failing one, a stop, a restart of
the owning process, participant identities with allow, implicit deny and
explicit deny (also on iam:PassRole for CreateProject and UpdateProject),
and cleanup. The five-minute minimum build timeout, the
one-year retention and the 1000-build cap are not waited for here; the Go
tests drive them on the engine clock. No AWS account or network.

Run by hand: SIMULATOR_BINARY=dist/tenkacloud-simulator python3 -B test/e2e/codebuild_builds.py
"""
import re
import tempfile
import time

from botocore.exceptions import ClientError
from aws_catalog import Team
from aws_catalog_console import expect_record
from scalar_reference import Reference

ROLE = 'arn:aws:iam::000000000000:role/codebuild-e2e'
ENVIRONMENT = {'type': 'LINUX_CONTAINER', 'image': 'aws/codebuild/standard:7.0', 'computeType': 'BUILD_GENERAL1_SMALL'}
LOGS = {'cloudWatchLogs': {'status': 'DISABLED'}}


def buildspec(**phases):
    text = 'version: 0.2\nphases:\n'
    for name, commands in phases.items():
        text += f'  {name}:\n    commands:\n' + ''.join(f'      - "{command}"\n' for command in commands)
    return text


def refused(code, function, status):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return
    raise AssertionError(f'expected {code}')


def settle(sdk, build_id, seconds=20):
    deadline = time.monotonic() + seconds
    while True:
        [build] = sdk.batch_get_builds(ids=[build_id])['builds']
        if build['buildComplete']:
            return build
        assert build['buildStatus'] == 'IN_PROGRESS', build['buildStatus']
        assert time.monotonic() < deadline, 'build did not finish'
        time.sleep(0.2)


def phases(build):
    return [(phase['phaseType'], phase.get('phaseStatus')) for phase in build['phases']]


def participant(team, name, statements):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy', {'Version': '2012-10-17', 'Statement': statements})
    return team.client('codebuild', team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken'])


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-codebuild-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-codebuild-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            sdk = a.client('codebuild')
            project = sdk.create_project(name='e2e-build', source={'type': 'NO_SOURCE', 'buildspec': buildspec(install=['true'], build=['sleep 2'], post_build=['true'])},
                                         artifacts={'type': 'NO_ARTIFACTS'}, environment=ENVIRONMENT, serviceRole=ROLE, logsConfig=LOGS)['project']
            started = sdk.start_build(projectName='e2e-build')['build']
            assert started['buildStatus'] == 'IN_PROGRESS' and started['buildNumber'] == 1 and not started['buildComplete']
            assert started['arn'] == project['arn'].replace(':project/', ':build/').replace('e2e-build', started['id'])
            done = settle(sdk, started['id'])
            assert done['buildStatus'] == 'SUCCEEDED' and done['currentPhase'] == 'COMPLETED'
            assert phases(done) == [('SUBMITTED', 'SUCCEEDED'), ('INSTALL', 'SUCCEEDED'), ('PRE_BUILD', 'SUCCEEDED'), ('BUILD', 'SUCCEEDED'),
                                    ('POST_BUILD', 'SUCCEEDED'), ('COMPLETED', None)], phases(done)
            assert 2 <= (done['endTime'] - done['startTime']).total_seconds() < 2.001 and done['phases'][3]['durationInSeconds'] == 2

            # A failing pre_build ends the buildspec phases; a failing build still runs post_build.
            failed = settle(sdk, sdk.start_build(projectName='e2e-build', buildspecOverride=buildspec(pre_build=['false'], build=['sleep 30']))['build']['id'])
            assert failed['buildStatus'] == 'FAILED' and phases(failed)[2:] == [('PRE_BUILD', 'FAILED'), ('COMPLETED', None)], phases(failed)
            assert failed['phases'][2]['contexts'][0]['statusCode'] == 'COMMAND_EXECUTION_ERROR'
            late = settle(sdk, sdk.start_build(projectName='e2e-build', buildspecOverride=buildspec(build=['false'], post_build=['sleep 1']))['build']['id'])
            assert late['buildStatus'] == 'FAILED' and phases(late)[3:] == [('BUILD', 'FAILED'), ('POST_BUILD', 'SUCCEEDED'), ('COMPLETED', None)], phases(late)

            # The API reference and the console read the same builds.
            with Reference(a) as reference:
                [seen] = reference.target('codebuild', 'BatchGetBuilds', {'ids': [failed['id']]})['builds']
                assert (seen['id'], seen['buildStatus']) == (failed['id'], 'FAILED') and phases(seen) == phases(failed), seen
                with reference.console('AWS CodeBuild') as page:
                    page.get_by_role('button', name=re.compile('^Build project')).click()
                    page.get_by_role('option', name='e2e-build', exact=True).click()
                    expect_record(page, {'Build': '#1', 'Status': 'SUCCEEDED', 'Current phase': 'COMPLETED'})
                    expect_record(page, {'Build': '#2', 'Status': 'FAILED', 'Current phase': 'COMPLETED'})

            # Nothing outside the fixture starts, and nothing is stored for it.
            refused('InvalidInputException', lambda: sdk.start_build(projectName='e2e-build', buildspecOverride=buildspec(build=['make test'])), 400)
            refused('InvalidInputException', lambda: sdk.start_build(projectName='e2e-build', environmentVariablesOverride=[{'name': 'A', 'value': 'b'}]), 400)
            refused('ResourceNotFoundException', lambda: sdk.start_build(projectName='e2e-missing'), 400)
            refused('UnknownOperationException', lambda: sdk.retry_build(id=done['id']), 501)
            assert len(sdk.list_builds_for_project(projectName='e2e-build')['ids']) == 3

            # A long build is stopped, and a running one is not deleted.
            running = sdk.start_build(projectName='e2e-build', buildspecOverride=buildspec(build=['sleep 600']), idempotencyToken='e2e-token')['build']
            assert sdk.start_build(projectName='e2e-build', buildspecOverride=buildspec(build=['sleep 600']), idempotencyToken='e2e-token')['build']['id'] == running['id']
            kept = sdk.batch_delete_builds(ids=[running['id']])
            assert kept['buildsNotDeleted'] == [{'id': running['arn'], 'statusCode': 'BUILD_IN_PROGRESS'}] and not kept.get('buildsDeleted')

            # Participants: implicit deny, allow on one project, explicit deny on one action.
            arn = project['arn']
            nobody = participant(a, 'codebuild-nobody', [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}])
            refused('AccessDeniedException', lambda: nobody.start_build(projectName='e2e-build'), 403)
            refused('AccessDeniedException', lambda: nobody.batch_get_builds(ids=[running['id']]), 403)
            refused('AccessDeniedException', lambda: nobody.list_builds(), 403)
            builder = participant(a, 'codebuild-builder', [
                {'Effect': 'Allow', 'Action': ['codebuild:StartBuild', 'codebuild:BatchGetBuilds', 'codebuild:StopBuild', 'codebuild:ListBuildsForProject'], 'Resource': arn},
                {'Effect': 'Deny', 'Action': 'codebuild:StopBuild', 'Resource': arn}])
            assert builder.batch_get_builds(ids=[running['id']])['builds'][0]['buildStatus'] == 'IN_PROGRESS'
            refused('AccessDeniedException', lambda: builder.stop_build(id=running['id']), 403)
            refused('AccessDeniedException', lambda: builder.list_builds(), 403)
            refused('AccessDeniedException', lambda: builder.batch_delete_builds(ids=[done['id']]), 403)
            assert [b['buildStatus'] for b in sdk.batch_get_builds(ids=[running['id'], done['id']])['builds']] == ['IN_PROGRESS', 'SUCCEEDED']
            own = builder.start_build(projectName='e2e-build', buildspecOverride=buildspec(build=['true']))['build']
            assert own['buildNumber'] == 5 and own['id'] in builder.list_builds_for_project(projectName='e2e-build')['ids']

            # CreateProject and UpdateProject need iam:PassRole on the service role they name.
            maker = participant(a, 'codebuild-maker', [
                {'Effect': 'Allow', 'Action': ['codebuild:CreateProject', 'codebuild:UpdateProject', 'codebuild:DeleteProject'], 'Resource': '*'},
                {'Effect': 'Allow', 'Action': 'iam:PassRole', 'Resource': 'arn:aws:iam::000000000000:role/codebuild-*'},
                {'Effect': 'Deny', 'Action': 'iam:PassRole', 'Resource': 'arn:aws:iam::000000000000:role/codebuild-denied'}])
            definition = {'source': {'type': 'NO_SOURCE', 'buildspec': buildspec(build=['true'])}, 'artifacts': {'type': 'NO_ARTIFACTS'},
                          'environment': ENVIRONMENT, 'logsConfig': LOGS}
            refused('AccessDeniedException', lambda: maker.create_project(name='e2e-pass', serviceRole='arn:aws:iam::000000000000:role/other', **definition), 403)
            refused('AccessDeniedException', lambda: maker.create_project(name='e2e-pass', serviceRole='arn:aws:iam::000000000000:role/codebuild-denied', **definition), 403)
            assert 'e2e-pass' not in sdk.list_projects()['projects']
            assert maker.create_project(name='e2e-pass', serviceRole=ROLE, **definition)['project']['serviceRole'] == ROLE
            refused('AccessDeniedException', lambda: maker.update_project(name='e2e-pass', serviceRole='codebuild-denied'), 403)
            assert sdk.batch_get_projects(names=['e2e-pass'])['projects'][0]['serviceRole'] == ROLE
            maker.update_project(name='e2e-pass', description='no role passed')
            maker.delete_project(name='e2e-pass')

            stopped = sdk.stop_build(id=running['id'])['build']
            assert stopped['buildStatus'] == 'STOPPED' and stopped['buildComplete'] and phases(stopped)[3:] == [('BUILD', 'STOPPED'), ('COMPLETED', None)], phases(stopped)

            # The other team has its own process, database and token: it sees nothing.
            other = b.client('codebuild')
            assert other.list_builds()['ids'] == [] and other.list_projects()['projects'] == []
            assert other.batch_get_builds(ids=[done['id']]) ['buildsNotFound'] == [done['id']]
            refused('ResourceNotFoundException', lambda: other.stop_build(id=done['id']), 400)

            # Restart the owning process: every build reads as before and numbering continues.
            before = sdk.batch_get_builds(ids=[done['id'], failed['id'], late['id'], running['id'], own['id']])['builds']
            a.stop()
            a.start()
            sdk = a.client('codebuild')
            after = sdk.batch_get_builds(ids=[b['id'] for b in before])['builds']
            assert after == before, 'builds changed across a restart'
            assert sdk.start_build(projectName='e2e-build', buildspecOverride=buildspec(build=['true']))['build']['buildNumber'] == 6
            listed = sdk.list_builds(sortOrder='ASCENDING')['ids']
            assert listed == sorted(listed) and len(listed) == 6

            # DeleteProject keeps the builds; cleanup removes them by ID.
            sdk.delete_project(name='e2e-build')
            refused('ResourceNotFoundException', lambda: sdk.list_builds_for_project(projectName='e2e-build'), 400)
            deadline = time.monotonic() + 10
            while any(not b['buildComplete'] for b in sdk.batch_get_builds(ids=listed)['builds']):
                assert time.monotonic() < deadline
                time.sleep(0.1)
            deleted = sdk.batch_delete_builds(ids=listed)
            assert len(deleted['buildsDeleted']) == 6 and not deleted.get('buildsNotDeleted')
            assert sdk.list_builds()['ids'] == [] and sdk.list_projects()['projects'] == []
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()
    print('CodeBuild fixture builds: success, failures, stop, idempotency, participants, two teams, restart and cleanup passed.')


if __name__ == '__main__':
    main()
