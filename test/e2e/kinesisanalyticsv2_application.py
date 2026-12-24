"""Drive the Managed Service for Apache Flink application workflow with the real SDK.

Run by hand (no CI step runs it): make build, then
  <venv>/bin/python -B test/e2e/kinesisanalyticsv2_application.py
It covers create, describe, paginated list, versions, an in-place runtime
upgrade, tags, documented refusals,
the operations that need a running application, a participant policy, a restart, a second
team and cleanup. test/e2e/aws_catalog_fixtures.py kinesisanalyticsv2 runs the
fixture form of the same operations in CI.
"""
import tempfile

from aws_catalog import Team, refused

ROLE = 'arn:aws:iam::000000000000:role/flink-service'


def application(name, **extra):
    return {'ApplicationName': name, 'RuntimeEnvironment': 'FLINK-1_20', 'ServiceExecutionRole': ROLE, **extra}


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-flink-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-flink-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            sdk = a.client('kinesisanalyticsv2')
            detail = sdk.create_application(**application('orders', Tags=[{'Key': 'team', 'Value': 'a'}]))['ApplicationDetail']
            arn = 'arn:aws:kinesisanalytics:us-east-1:000000000000:application/orders'
            assert detail['ApplicationARN'] == arn and detail['ApplicationStatus'] == 'READY' and detail['ApplicationVersionId'] == 1, detail
            for name in ('b', 'c', 'd'):
                sdk.create_application(**application(name))
            names, token = [], None
            while True:
                page = sdk.list_applications(Limit=2, **({'NextToken': token} if token else {}))
                names += [s['ApplicationName'] for s in page['ApplicationSummaries']]
                token = page.get('NextToken')
                if not token:
                    break
            assert sorted(names) == ['b', 'c', 'd', 'orders'] and len(names) == 4, names

            updated = sdk.update_application(ApplicationName='orders', CurrentApplicationVersionId=1, ServiceExecutionRoleUpdate=ROLE + '-2')['ApplicationDetail']
            assert updated['ApplicationVersionId'] == 2 and updated['ApplicationVersionUpdatedFrom'] == 1, updated
            first = sdk.describe_application_version(ApplicationName='orders', ApplicationVersionId=1)['ApplicationVersionDetail']
            assert first['ServiceExecutionRole'] == ROLE, first
            assert [v['ApplicationVersionId'] for v in sdk.list_application_versions(ApplicationName='orders')['ApplicationVersionSummaries']] == [1, 2]

            refused('ResourceInUseException', lambda: sdk.create_application(**application('orders')), 400)
            refused('UnsupportedOperationException', lambda: sdk.create_application(**application('x', ApplicationConfiguration={})), 400)
            refused('ConcurrentModificationException', lambda: sdk.update_application(ApplicationName='orders', CurrentApplicationVersionId=1), 400)
            # The documented in-place upgrade of a READY application to another Flink runtime.
            upgraded = sdk.update_application(ApplicationName='orders', CurrentApplicationVersionId=2, RuntimeEnvironmentUpdate='FLINK-1_19')['ApplicationDetail']
            assert upgraded['RuntimeEnvironment'] == 'FLINK-1_19' and upgraded['ApplicationVersionId'] == 3 and upgraded['ApplicationStatus'] == 'READY', upgraded
            assert sdk.describe_application_version(ApplicationName='orders', ApplicationVersionId=2)['ApplicationVersionDetail']['RuntimeEnvironment'] == 'FLINK-1_20'
            for target in ('ZEPPELIN-FLINK-3_0', 'SQL-1_0', 'FLINK-1_11'):
                refused('InvalidArgumentException', lambda: sdk.update_application(ApplicationName='orders', CurrentApplicationVersionId=3, RuntimeEnvironmentUpdate=target), 400)
            sdk.create_application(**application('studio', RuntimeEnvironment='ZEPPELIN-FLINK-3_0', ApplicationMode='INTERACTIVE'))
            refused('InvalidArgumentException', lambda: sdk.update_application(ApplicationName='studio', CurrentApplicationVersionId=1, RuntimeEnvironmentUpdate='FLINK-1_20'), 400)
            sdk.delete_application(ApplicationName='studio', CreateTimestamp=sdk.describe_application(ApplicationName='studio')['ApplicationDetail']['CreateTimestamp'])
            refused('ConcurrentModificationException', lambda: sdk.delete_application(ApplicationName='orders', CreateTimestamp=detail['CreateTimestamp'].replace(year=2001)), 400)
            refused('InvalidApplicationConfigurationException', lambda: sdk.start_application(ApplicationName='orders'), 400)
            refused('ResourceInUseException', lambda: sdk.stop_application(ApplicationName='orders', Force=True), 400)
            refused('InvalidApplicationConfigurationException', lambda: sdk.create_application_snapshot(ApplicationName='orders', SnapshotName='s'), 400)
            assert sdk.list_application_operations(ApplicationName='orders')['ApplicationOperationInfoList'] == []
            assert sdk.describe_application(ApplicationName='orders')['ApplicationDetail']['ApplicationStatus'] == 'READY'

            sdk.tag_resource(ResourceARN=arn, Tags=[{'Key': 'stage', 'Value': 'dev'}])
            assert {t['Key'] for t in sdk.list_tags_for_resource(ResourceARN=arn)['Tags']} == {'team', 'stage'}

            # A participant without permissions is refused before anything is disclosed.
            a.control('PUT', '/_simulator/v1/iam/principals/flink-nobody/policy',
                      {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = a.client('kinesisanalyticsv2', token=a.control('POST', '/_simulator/v1/access', {'Principal': 'flink-nobody'})['AccessToken'])
            refused('AccessDeniedException', lambda: nobody.describe_application(ApplicationName='orders'), 403)
            refused('AccessDeniedException', lambda: nobody.describe_application(ApplicationName='missing'), 403)
            refused('AccessDeniedException', lambda: nobody.create_application(**application('denied')), 403)

            # A second team has its own process, database and token authority.
            assert b.client('kinesisanalyticsv2').list_applications()['ApplicationSummaries'] == []
            refused('ResourceNotFoundException', lambda: b.client('kinesisanalyticsv2').describe_application(ApplicationName='orders'), 400)

            a.stop()
            a.start()
            sdk = a.client('kinesisanalyticsv2')
            again = sdk.describe_application(ApplicationName='orders')['ApplicationDetail']
            assert again['ApplicationVersionId'] == 3 and again['RuntimeEnvironment'] == 'FLINK-1_19' and again['CreateTimestamp'] == detail['CreateTimestamp'], again
            assert sdk.describe_application_version(ApplicationName='orders', ApplicationVersionId=1)['ApplicationVersionDetail']['RuntimeEnvironment'] == 'FLINK-1_20'
            assert [v['ApplicationVersionId'] for v in sdk.list_application_versions(ApplicationName='orders')['ApplicationVersionSummaries']] == [1, 2, 3]
            for name in ('b', 'c', 'd', 'orders'):
                stamp = sdk.describe_application(ApplicationName=name)['ApplicationDetail']['CreateTimestamp']
                sdk.delete_application(ApplicationName=name, CreateTimestamp=stamp)
            assert sdk.list_applications()['ApplicationSummaries'] == []
        finally:
            for team in (a, b):
                if team.process is not None:
                    team.stop()


if __name__ == '__main__':
    main()
    print('Flink application create, paginated list, versions, runtime upgrade, tags, documented refusals, participant policy, team isolation, restart and cleanup passed.')
