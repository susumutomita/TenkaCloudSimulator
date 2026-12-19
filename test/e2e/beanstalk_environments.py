"""Drive the Elastic Beanstalk environment workflow with boto3 against the built binary.

The simulator deploys nothing, so every launch and update must end in a
recorded failure (Ready, Health Red, an ERROR event) after the 10 second
window of the engine clock. Configuration templates and option settings are
stored records; a configuration change is deployed like a version and fails,
so the environment keeps the configuration it was created with. The script
waits for real time, restarts the process in the middle and cleans up. It is
run by hand; no CI step runs it.
"""
import tempfile
import time

from aws_catalog import Team, refused

STACK = '64bit Amazon Linux 2023 v6.1.0 running Python 3.12'
PROPERTIES = 'aws:elasticbeanstalk:application:environment'


def settings(sdk, **target):
    [found] = sdk.describe_configuration_settings(ApplicationName='shop', **target)['ConfigurationSettings']
    return {(o['Namespace'], o['OptionName']): o['Value'] for o in found['OptionSettings']}


def wait(sdk, status, **filters):
    deadline = time.monotonic() + 30
    while True:
        [env] = sdk.describe_environments(EnvironmentNames=['shop-prod'], **filters)['Environments']
        if env['Status'] == status:
            return env
        assert time.monotonic() < deadline, f"environment stayed {env['Status']}, wanted {status}"
        time.sleep(0.5)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('elasticbeanstalk')
            sdk.create_application(ApplicationName='shop')
            for label in ('v1', 'v2'):
                sdk.create_application_version(ApplicationName='shop', VersionLabel=label)
            template = sdk.create_configuration_template(
                ApplicationName='shop', TemplateName='base', SolutionStackName=STACK,
                OptionSettings=[{'Namespace': 'aws:autoscaling:asg', 'OptionName': 'MaxSize', 'Value': '6'},
                                {'Namespace': PROPERTIES, 'OptionName': 'DB_HOST', 'Value': 'db.local'}])
            assert template['TemplateName'] == 'base' and 'EnvironmentName' not in template, template
            refused('InvalidParameterValue', lambda: sdk.create_configuration_template(
                ApplicationName='shop', TemplateName='bad', SolutionStackName=STACK,
                OptionSettings=[{'Namespace': 'aws:ec2:instances', 'OptionName': 'InstanceTypes', 'Value': 't3.micro'}]), 400)
            refused('InvalidParameterValue', lambda: sdk.update_configuration_template(
                ApplicationName='shop', TemplateName='base',
                OptionSettings=[{'Namespace': 'aws:elasticbeanstalk:command', 'OptionName': 'Timeout', 'Value': '3601'}]), 400)
            sdk.update_configuration_template(ApplicationName='shop', TemplateName='base',
                                              OptionSettings=[{'Namespace': 'aws:elasticbeanstalk:command', 'OptionName': 'Timeout', 'Value': '30'}])
            options = sdk.describe_configuration_options(ApplicationName='shop', TemplateName='base')['Options']
            assert [o['Name'] for o in options if o['UserDefined']] == ['DB_HOST'], options
            assert sdk.describe_applications(ApplicationNames=['shop'])['Applications'][0]['ConfigurationTemplates'] == ['base']
            env = sdk.create_environment(ApplicationName='shop', EnvironmentName='shop-prod', TemplateName='base',
                                         VersionLabel='v1', Tags=[{'Key': 'team', 'Value': 'web'}],
                                         OptionSettings=[{'Namespace': 'aws:autoscaling:asg', 'OptionName': 'MinSize', 'Value': '2'}])
            assert env['Status'] == 'Launching' and env['Health'] == 'Grey' and env['EnvironmentId'].startswith('e-'), env
            assert env['TemplateName'] == 'base' and env['SolutionStackName'] == STACK, env
            configured = settings(sdk, EnvironmentName='shop-prod')
            assert configured[('aws:autoscaling:asg', 'MaxSize')] == '6' and configured[('aws:autoscaling:asg', 'MinSize')] == '2', configured
            assert configured[('aws:elasticbeanstalk:command', 'Timeout')] == '30' and configured[(PROPERTIES, 'DB_HOST')] == 'db.local', configured
            # The environment keeps its copy when the template goes away.
            sdk.delete_configuration_template(ApplicationName='shop', TemplateName='base')
            refused('InvalidParameterValue', lambda: sdk.describe_configuration_settings(ApplicationName='shop', TemplateName='base'), 400)
            refused('InvalidParameterValue', lambda: sdk.update_environment(EnvironmentName='shop-prod', Description='x'), 400)
            refused('InvalidParameterValue', lambda: sdk.terminate_environment(EnvironmentName='shop-prod'), 400)
            refused('OperationInProgressFailure', lambda: sdk.delete_application(ApplicationName='shop'), 400)
            ready = wait(sdk, 'Ready')
            assert ready['Health'] == 'Red' and ready['VersionLabel'] == 'v1', ready
            events = sdk.describe_events(EnvironmentName='shop-prod')['Events']
            assert [e['Severity'] for e in events] == ['ERROR', 'INFO'], events
            assert 'Failed to launch environment' in events[0]['Message']

            team.stop()
            team.start()
            sdk = team.client('elasticbeanstalk')
            assert sdk.describe_environments()['Environments'][0]['EnvironmentId'] == env['EnvironmentId']
            assert len(sdk.describe_events(EnvironmentName='shop-prod')['Events']) == 2
            assert settings(sdk, EnvironmentName='shop-prod') == configured

            # A configuration change is deployed and fails; the settings stay.
            changing = sdk.update_environment(EnvironmentName='shop-prod', OptionSettings=[
                {'Namespace': 'aws:autoscaling:asg', 'OptionName': 'MaxSize', 'Value': '9'}],
                OptionsToRemove=[{'Namespace': PROPERTIES, 'OptionName': 'DB_HOST'}])
            assert changing['Status'] == 'Updating', changing
            wait(sdk, 'Ready')
            failed = sdk.describe_events(EnvironmentName='shop-prod', Severity='ERROR')['Events']
            assert failed[0]['Message'].startswith('Failed to deploy the configuration change'), failed
            assert settings(sdk, EnvironmentName='shop-prod') == configured

            updated = sdk.update_environment(EnvironmentName='shop-prod', VersionLabel='v2')
            assert updated['Status'] == 'Updating' and updated['VersionLabel'] == 'v1', updated
            after = wait(sdk, 'Ready')
            assert after['Health'] == 'Red' and after['VersionLabel'] == 'v1', after
            failed = sdk.describe_events(EnvironmentName='shop-prod', VersionLabel='v2', Severity='ERROR')['Events']
            assert len(failed) == 1 and 'Failed to deploy application version v2' in failed[0]['Message'], failed
            assert sdk.update_environment(EnvironmentId=env['EnvironmentId'], Description='blue')['Description'] == 'blue'
            tags = sdk.list_tags_for_resource(ResourceArn=env['EnvironmentArn'])['ResourceTags']
            assert tags == [{'Key': 'team', 'Value': 'web'}], tags

            assert sdk.terminate_environment(EnvironmentName='shop-prod')['Status'] == 'Terminating'
            done = wait(sdk, 'Terminated', IncludeDeleted=True)
            assert done['Health'] == 'Grey'
            assert sdk.describe_environments()['Environments'] == []
            sdk.delete_application(ApplicationName='shop')
            assert sdk.describe_applications()['Applications'] == []
        finally:
            team.stop()
    print('Configuration templates, environment settings, launch, update and configuration failures, restart, termination and cleanup passed.')


if __name__ == '__main__':
    main()
