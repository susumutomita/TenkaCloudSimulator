"""Publish, read and list application versions through the SDK across a restart.

Run by hand against the built binary (dist/tenkacloud-simulator); no CI step runs it.
The unbound CloudFormation hand-off operations stay refused. Nested applications, unsharing and the
console panel are driven by serverlessrepo_teams.py.
"""
import tempfile

from aws_catalog import Team, refused

TEMPLATE = '''AWSTemplateFormatVersion: '2010-09-09'
Transform: AWS::Serverless-2016-10-31
Parameters:
  Stage: {Type: String, Default: dev}
Resources:
  Fn:
    Type: AWS::Serverless::Function
    Properties: {FunctionName: !Sub "app-${Stage}"}
'''


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            sdk = team.client('serverlessrepo')
            app = sdk.create_application(Name='versioned', Author='alice-dev', Description='versions',
                                         SemanticVersion='1.0.0', TemplateBody=TEMPLATE, SourceCodeUrl='https://example.invalid/src')
            arn = app['ApplicationId']
            assert app['Version']['SemanticVersion'] == '1.0.0' and 'TemplateUrl' not in app['Version']
            [parameter] = app['Version']['ParameterDefinitions']
            assert parameter['Name'] == 'Stage' and parameter['ReferencedByResources'] == ['Fn'], parameter
            sdk.create_application_version(ApplicationId=arn, SemanticVersion='1.1.0', TemplateBody='{"Resources":{"R":{"Type":"AWS::IAM::Role"}}}')
            refused('ConflictException', lambda: sdk.create_application_version(ApplicationId=arn, SemanticVersion='1.1.0', TemplateBody=TEMPLATE), 409)
            refused('BadRequestException', lambda: sdk.create_application_version(ApplicationId=arn, SemanticVersion='1.2.0', TemplateBody='not: [valid'), 400)
            refused('NotFoundException', lambda: other.client('serverlessrepo').get_application(ApplicationId=arn), 404)
            for operation, arguments in {'create_cloud_formation_change_set': dict(ApplicationId=arn, StackName='s'),
                                         'create_cloud_formation_template': dict(ApplicationId=arn),
                                         'get_cloud_formation_template': dict(ApplicationId=arn, TemplateId='00000000-0000-0000-0000-000000000000')}.items():
                refused('UnknownOperationException', lambda: getattr(sdk, operation)(**arguments), 501)
            team.stop()
            team.start()
            sdk = team.client('serverlessrepo')
            assert [v['SemanticVersion'] for v in sdk.list_application_versions(ApplicationId=arn)['Versions']] == ['1.0.0', '1.1.0']
            assert sdk.get_application(ApplicationId=arn)['Version']['SemanticVersion'] == '1.1.0'
            assert sdk.get_application(ApplicationId=arn, SemanticVersion='1.0.0')['Version']['SourceCodeUrl'] == 'https://example.invalid/src'
            page = sdk.list_application_versions(ApplicationId=arn, MaxItems=1)
            assert page['NextToken'] and [v['SemanticVersion'] for v in page['Versions']] == ['1.0.0']
            sdk.delete_application(ApplicationId=arn)
            refused('NotFoundException', lambda: sdk.list_application_versions(ApplicationId=arn), 404)
        finally:
            for item in (team, other):
                if item.process:
                    item.stop()
    print('Application versions, derived parameters, refusals, restart, team isolation and cascade passed.')


if __name__ == '__main__':
    main()
