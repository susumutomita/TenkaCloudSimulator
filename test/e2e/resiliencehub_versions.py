"""Store a local topology, publish and list application versions through the SDK across a restart.

Run by hand against the built binary (dist/tenkacloud-simulator); no CI step runs it.
Assessments stay refused: the simulator has no engine that estimates recovery times.
The console panel is checked separately in a browser.
"""
from datetime import datetime, timezone
import json
import tempfile

from aws_catalog import Team, refused

TOPOLOGY = json.dumps({
    'resources': [
        {'logicalResourceId': {'identifier': 'orders', 'logicalStackName': 'shop'}, 'type': 'AWS::DynamoDB::Table', 'name': 'orders'},
        {'logicalResourceId': {'identifier': 'api', 'logicalStackName': 'shop'}, 'type': 'AWS::Lambda::Function', 'name': 'api'},
    ],
    'appComponents': [
        {'name': 'data', 'type': 'AWS::ResilienceHub::DatabaseAppComponent', 'resourceNames': ['orders']},
        {'name': 'compute', 'type': 'AWS::ResilienceHub::ComputeAppComponent', 'resourceNames': ['api']},
    ],
    'excludedResources': {'logicalResourceIds': []},
    'version': 2.0,
})


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            sdk = team.client('resiliencehub')
            targets = {'rtoInSecs': 3600, 'rpoInSecs': 900}
            policy = sdk.create_resiliency_policy(policyName='e2e-gold', tier='Critical',
                                                  policy={'Software': targets, 'Hardware': targets, 'AZ': targets})['policy']['policyArn']
            arn = sdk.create_app(name='e2e-shop', policyArn=policy)['app']['appArn']
            refused('ResourceNotFoundException', lambda: sdk.describe_app_version_template(appArn=arn, appVersion='draft'), 404)
            refused('ValidationException', lambda: sdk.publish_app_version(appArn=arn), 400)
            refused('ValidationException', lambda: sdk.put_draft_app_version_template(appArn=arn, appTemplateBody='{"resources":{}}'), 400)
            assert sdk.put_draft_app_version_template(appArn=arn, appTemplateBody=TOPOLOGY)['appVersion'] == 'draft'
            first_version = sdk.publish_app_version(appArn=arn, versionName='v1')
            assert (first_version['appVersion'], first_version['identifier'], first_version['versionName']) == ('release', 1, 'v1'), first_version
            changed = json.dumps({'resources': [], 'appComponents': [], 'version': 2.0})
            sdk.put_draft_app_version_template(appArn=arn, appTemplateBody=changed)
            assert sdk.describe_app_version_template(appArn=arn, appVersion='release')['appTemplateBody'] == TOPOLOGY
            second_version = sdk.publish_app_version(appArn=arn)
            assert second_version['identifier'] == 2 and 'versionName' not in second_version, second_version
            refused('ResourceNotFoundException', lambda: other.client('resiliencehub').list_app_versions(appArn=arn), 404)
            refused('ResourceNotFoundException', lambda: team.client('resiliencehub', region='ap-northeast-1').list_app_versions(appArn=arn), 404)
            for operation, arguments in {'start_app_assessment': dict(appArn=arn, appVersion='release', assessmentName='first'),
                                         'list_app_assessments': dict(appArn=arn),
                                         'import_resources_to_draft_app_version': dict(appArn=arn, sourceArns=[arn]),
                                         'list_app_version_resources': dict(appArn=arn, appVersion='release'),
                                         'describe_app_version': dict(appArn=arn, appVersion='release')}.items():
                refused('UnknownOperationException', lambda: getattr(sdk, operation)(**arguments), 501)
            team.stop()
            team.start()
            sdk = team.client('resiliencehub')
            versions = sdk.list_app_versions(appArn=arn)['appVersions']
            assert [(v['appVersion'], v['identifier'], v.get('versionName')) for v in versions] == [('1', 1, 'v1'), ('release', 2, None)], versions
            assert sdk.describe_app_version_template(appArn=arn, appVersion='1')['appTemplateBody'] == TOPOLOGY
            assert sdk.describe_app_version_template(appArn=arn, appVersion='release')['appTemplateBody'] == changed
            assert sdk.describe_app_version_template(appArn=arn, appVersion='draft')['appTemplateBody'] == changed
            page = sdk.list_app_versions(appArn=arn, maxResults=1)
            assert page['nextToken'] and [v['identifier'] for v in page['appVersions']] == [1]
            rest = sdk.list_app_versions(appArn=arn, maxResults=1, nextToken=page['nextToken'])
            assert 'nextToken' not in rest and [v['identifier'] for v in rest['appVersions']] == [2]
            # The SDK sends whole seconds, so the bounds here are far from the creation times.
            past, future = datetime(2000, 1, 1, tzinfo=timezone.utc), datetime(2100, 1, 1, tzinfo=timezone.utc)
            assert len(sdk.list_app_versions(appArn=arn, startTime=past, endTime=future)['appVersions']) == 2
            assert not sdk.list_app_versions(appArn=arn, startTime=future)['appVersions']
            assert not sdk.list_app_versions(appArn=arn, endTime=past)['appVersions']
            sdk.delete_app(appArn=arn)
            refused('ResourceNotFoundException', lambda: sdk.list_app_versions(appArn=arn), 404)
            sdk.delete_resiliency_policy(policyArn=policy)
            assert not sdk.list_apps()['appSummaries'] and not sdk.list_resiliency_policies()['resiliencyPolicies']
        finally:
            for item in (team, other):
                if item.process:
                    item.stop()
    print('Local topology, publish, version reads, pages and time filter, refusals, restart, Region and team isolation and cascade passed.')


if __name__ == '__main__':
    main()
