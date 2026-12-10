"""Drive an AWS AppConfig hosted-version rollout through the real binary and boto3."""
import json
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team

SCHEMA = json.dumps({'type': 'object', 'required': ['limit'], 'properties': {'limit': {'type': 'integer', 'minimum': 1}}})


def refused(code, status, function):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError('expected ' + code)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('appconfig')
            app = sdk.create_application(Name='rollout')['Id']
            env = sdk.create_environment(ApplicationId=app, Name='prod')['Id']
            profile = sdk.create_configuration_profile(ApplicationId=app, Name='limits', LocationUri='hosted',
                Validators=[{'Type': 'JSON_SCHEMA', 'Content': SCHEMA}])['Id']
            instant = sdk.create_deployment_strategy(Name='instant', DeploymentDurationInMinutes=0, GrowthFactor=100,
                FinalBakeTimeInMinutes=0, ReplicateTo='NONE')['Id']
            slow = sdk.create_deployment_strategy(Name='slow', DeploymentDurationInMinutes=60, GrowthFactor=20,
                FinalBakeTimeInMinutes=10, ReplicateTo='NONE')['Id']
            ids = dict(ApplicationId=app, ConfigurationProfileId=profile)
            good = sdk.create_hosted_configuration_version(**ids, Content=b'{"limit": 5}', ContentType='application/json', VersionLabel='good')
            bad = sdk.create_hosted_configuration_version(**ids, Content=b'{"limit": 0}', ContentType='application/json')
            assert (good['VersionNumber'], bad['VersionNumber']) == (1, 2) and good['Content'].read() == b'{"limit": 5}'
            sdk.validate_configuration(**ids, ConfigurationVersion='1')
            response = refused('BadRequestException', 400, lambda: sdk.validate_configuration(**ids, ConfigurationVersion='2'))
            detail = response['Details']['InvalidConfiguration'][0]
            assert response['Reason'] == 'InvalidConfiguration' and detail['Location'] == '#/limit' and detail['Type'] == 'JSON_SCHEMA', response
            where = dict(ApplicationId=app, EnvironmentId=env)
            refused('BadRequestException', 400, lambda: sdk.start_deployment(**where, DeploymentStrategyId=instant, ConfigurationProfileId=profile, ConfigurationVersion='2'))
            assert not sdk.list_deployments(**where)['Items']
            done = sdk.start_deployment(**where, DeploymentStrategyId=instant, ConfigurationProfileId=profile, ConfigurationVersion='good')
            assert done['DeploymentNumber'] == 1 and done['State'] == 'COMPLETE' and done['PercentageComplete'] == 100, done
            assert sdk.get_environment(**where)['State'] == 'READY_FOR_DEPLOYMENT'
            running = sdk.start_deployment(**where, DeploymentStrategyId=slow, ConfigurationProfileId=profile, ConfigurationVersion='1')
            assert running['State'] == 'DEPLOYING' and running['DeploymentNumber'] == 2
            refused('ConflictException', 409, lambda: sdk.start_deployment(**where, DeploymentStrategyId=slow, ConfigurationProfileId=profile, ConfigurationVersion='1'))
            assert sdk.get_environment(**where)['State'] == 'DEPLOYING'
            team.stop()
            team.start()
            sdk = team.client('appconfig')
            again = sdk.get_deployment(**where, DeploymentNumber=2)
            assert again['State'] == 'DEPLOYING' and again['StartedAt'] == running['StartedAt'], again
            assert [d['DeploymentNumber'] for d in sdk.list_deployments(**where)['Items']] == [2, 1]
            stopped = sdk.stop_deployment(**where, DeploymentNumber=2)
            assert stopped['State'] == 'ROLLED_BACK', stopped
            assert sdk.get_environment(**where)['State'] == 'ROLLED_BACK'
            refused('BadRequestException', 400, lambda: sdk.stop_deployment(**where, DeploymentNumber=1))
            third = sdk.start_deployment(**where, DeploymentStrategyId=instant, ConfigurationProfileId=profile, ConfigurationVersion='1')
            assert third['DeploymentNumber'] == 3 and third['State'] == 'COMPLETE'
            reverted = sdk.stop_deployment(**where, DeploymentNumber=3, AllowRevert=True)
            assert reverted['State'] == 'REVERTED' and sdk.get_environment(**where)['State'] == 'REVERTED'
            sdk.delete_hosted_configuration_version(**ids, VersionNumber=2)
            refused('ResourceNotFoundException', 404, lambda: sdk.get_hosted_configuration_version(**ids, VersionNumber=2))
            other = team.client('appconfig', region='ap-northeast-1')
            refused('ResourceNotFoundException', 404, lambda: other.list_deployments(**where))
            sdk.delete_environment(**where)
            sdk.delete_configuration_profile(**ids)
            for strategy in (instant, slow):
                sdk.delete_deployment_strategy(DeploymentStrategyId=strategy)
            sdk.delete_application(ApplicationId=app)
            assert not sdk.list_applications()['Items']
        finally:
            if team.process:
                team.stop()
    print('AppConfig hosted versions, validation, instant and gradual rollouts, restart, stop, revert and cleanup passed.')


if __name__ == '__main__':
    main()
