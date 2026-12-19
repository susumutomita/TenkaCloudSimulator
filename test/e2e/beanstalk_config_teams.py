"""Drive Elastic Beanstalk configuration for two teams through boto3, Scalar Send and the console.

Each team is a separate simulator process with its own SQLite file and token
authority. The script checks: separate state under the same application,
template and environment names; a token of the other team; a participant
identity with allow, explicit deny on one template ARN and default deny; a
CreateConfigurationTemplate request whose connection closes before the
announced body ends, which stores nothing, and its retry; a configuration
deployment that fails and leaves the settings; a restart of both teams; a
Scalar Send readback of DescribeApplications and DescribeConfigurationSettings
and the console panels at 1440x960 and 390x844 (test/e2e/beanstalk_config_browser.cjs,
Node Playwright); and cleanup.

Run by hand against dist/tenkacloud-simulator (CI does not run this script):
  python -B test/e2e/beanstalk_config_teams.py
Needs boto3 and node with the preinstalled playwright module and Chromium.
"""
import json
import os
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path
from urllib.parse import urlencode, urlsplit

from aws_catalog import Team, refused

APP = 'example'  # the application name of the served reference's examples
STACK = '64bit Amazon Linux 2023 v6.1.0 running Python 3.12'
PROPERTIES = 'aws:elasticbeanstalk:application:environment'
TEMPLATE_ARN = 'arn:aws:elasticbeanstalk:us-east-1:000000000000:configurationtemplate/' + APP + '/'


def settings(sdk, **target):
    [found] = sdk.describe_configuration_settings(ApplicationName=APP, **target)['ConfigurationSettings']
    return {f"{o['Namespace']}/{o['OptionName']}": o['Value'] for o in found['OptionSettings']}


def setup(team, size, host):
    sdk = team.client('elasticbeanstalk')
    sdk.create_application(ApplicationName=APP)
    sdk.create_configuration_template(
        ApplicationName=APP, TemplateName='base', SolutionStackName=STACK,
        OptionSettings=[{'Namespace': 'aws:autoscaling:asg', 'OptionName': 'MaxSize', 'Value': size},
                        {'Namespace': PROPERTIES, 'OptionName': 'DB_HOST', 'Value': host}])
    env = sdk.create_environment(ApplicationName=APP, EnvironmentName='web-prod', TemplateName='base',
                                 OptionSettings=[{'Namespace': 'aws:autoscaling:asg', 'OptionName': 'MinSize', 'Value': '2'}])
    assert env['TemplateName'] == 'base', env
    return sdk


def interrupted_create(team, name):
    """Send a complete, valid CreateConfigurationTemplate body, announce 20 bytes more, then close."""
    body = urlencode({'Action': 'CreateConfigurationTemplate', 'Version': '2010-12-01', 'ApplicationName': APP,
                      'TemplateName': name, 'SolutionStackName': STACK}).encode()
    parts = urlsplit(team.endpoint)
    head = (f'POST / HTTP/1.1\r\nHost: {parts.netloc}\r\nX-Simulator-Token: {team.token}\r\n'
            f'X-Simulator-Service: elasticbeanstalk\r\nX-Simulator-Region: us-east-1\r\n'
            f'Content-Type: application/x-www-form-urlencoded; charset=utf-8\r\n'
            f'Content-Length: {len(body) + 20}\r\nConnection: close\r\n\r\n')
    with socket.create_connection((parts.hostname, parts.port), timeout=5) as connection:
        connection.sendall(head.encode() + body)
        connection.shutdown(socket.SHUT_WR)
        reply = b''
        while chunk := connection.recv(65536):
            reply += chunk
    return reply.split(b'\r\n', 1)[0]


def participant(team):
    """A participant may read every template, update only 'base', and is explicitly denied 'locked'."""
    sdk = team.client('elasticbeanstalk')
    sdk.create_configuration_template(ApplicationName=APP, TemplateName='locked', SourceConfiguration={'TemplateName': 'base'})
    team.control('PUT', '/_simulator/v1/iam/principals/configurer/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['elasticbeanstalk:DescribeConfigurationSettings', 'elasticbeanstalk:DescribeApplications'], 'Resource': '*'},
        {'Effect': 'Allow', 'Action': 'elasticbeanstalk:UpdateConfigurationTemplate', 'Resource': TEMPLATE_ARN + '*'},
        {'Effect': 'Deny', 'Action': ['elasticbeanstalk:UpdateConfigurationTemplate', 'elasticbeanstalk:DescribeConfigurationSettings'],
         'Resource': TEMPLATE_ARN + 'locked'}]})
    token = team.control('POST', '/_simulator/v1/access', {'Principal': 'configurer'})['AccessToken']
    limited = team.client('elasticbeanstalk', token=token)
    before = {name: settings(sdk, TemplateName=name) for name in ('base', 'locked')}
    change = [{'Namespace': 'aws:elasticbeanstalk:command', 'OptionName': 'Timeout', 'Value': '45'}]
    refused('AccessDenied', lambda: limited.update_configuration_template(ApplicationName=APP, TemplateName='locked', OptionSettings=change), 403)
    refused('AccessDenied', lambda: limited.describe_configuration_settings(ApplicationName=APP, TemplateName='locked'), 403)
    # Denied whether or not the template exists, so the answer discloses nothing.
    refused('AccessDenied', lambda: limited.delete_configuration_template(ApplicationName=APP, TemplateName='base'), 403)
    refused('AccessDenied', lambda: limited.delete_configuration_template(ApplicationName=APP, TemplateName='missing'), 403)
    refused('AccessDenied', lambda: limited.create_configuration_template(ApplicationName=APP, TemplateName='new', SolutionStackName=STACK), 403)
    assert {name: settings(sdk, TemplateName=name) for name in ('base', 'locked')} == before
    limited.update_configuration_template(ApplicationName=APP, TemplateName='base', OptionSettings=change)
    assert settings(limited, TemplateName='base')['aws:elasticbeanstalk:command/Timeout'] == '45'
    sdk.update_configuration_template(ApplicationName=APP, TemplateName='base', OptionsToRemove=[
        {'Namespace': 'aws:elasticbeanstalk:command', 'OptionName': 'Timeout'}])
    sdk.delete_configuration_template(ApplicationName=APP, TemplateName='locked')
    assert {'base': settings(sdk, TemplateName='base')} == {'base': before['base']}


def wait_ready(sdk):
    deadline = time.monotonic() + 30
    while True:
        [env] = sdk.describe_environments(EnvironmentNames=['web-prod'])['Environments']
        if env['Status'] == 'Ready':
            return env
        assert time.monotonic() < deadline, env
        time.sleep(0.5)


def main():
    screenshots = Path(os.environ.get('BEANSTALK_SCREENSHOTS', tempfile.gettempdir()))
    with tempfile.TemporaryDirectory() as directory:
        teams = {}
        for key in ('a', 'b'):
            (Path(directory) / key).mkdir()
            teams[key] = Team(Path(directory) / key)
        try:
            for team in teams.values():
                team.start()
            assert teams['a'].token != teams['b'].token and teams['a'].database != teams['b'].database
            sdks = {'a': setup(teams['a'], '6', 'db-a.local'), 'b': setup(teams['b'], '8', 'db-b.local')}
            expected = {key: settings(sdk, TemplateName='base') for key, sdk in sdks.items()}
            assert expected['a']['aws:autoscaling:asg/MaxSize'] == '6' and expected['b']['aws:autoscaling:asg/MaxSize'] == '8'
            assert expected['a'][PROPERTIES + '/DB_HOST'] == 'db-a.local' and expected['b'][PROPERTIES + '/DB_HOST'] == 'db-b.local'
            environments = {key: settings(sdk, EnvironmentName='web-prod') for key, sdk in sdks.items()}
            assert environments['a']['aws:autoscaling:asg/MinSize'] == '2' and environments['b']['aws:autoscaling:asg/MaxSize'] == '8'

            # A token of team A is not accepted by team B's process.
            request = urllib.request.Request(teams['b'].endpoint + '/', method='POST',
                                             data=b'Action=DescribeApplications&Version=2010-12-01', headers={
                                                 'X-Simulator-Token': teams['a'].token, 'X-Simulator-Service': 'elasticbeanstalk',
                                                 'X-Simulator-Region': 'us-east-1', 'Content-Type': 'application/x-www-form-urlencoded'})
            try:
                urllib.request.urlopen(request, timeout=5)
                raise AssertionError('team B accepted the token of team A')
            except urllib.error.HTTPError as error:
                assert error.code == 401, error.code

            participant(teams['a'])

            # The connection closes before the announced body ends: nothing is stored; the retry creates it once.
            status = interrupted_create(teams['a'], 'cut')
            assert status.startswith(b'HTTP/1.1 400'), status
            names = sdks['a'].describe_applications(ApplicationNames=[APP])['Applications'][0]['ConfigurationTemplates']
            assert names == ['base'], names
            sdks['a'].create_configuration_template(ApplicationName=APP, TemplateName='cut', SolutionStackName=STACK)
            refused('InvalidParameterValue', lambda: sdks['a'].create_configuration_template(
                ApplicationName=APP, TemplateName='cut', SolutionStackName=STACK), 400)
            sdks['a'].delete_configuration_template(ApplicationName=APP, TemplateName='cut')

            # A configuration deployment fails and the environment keeps its settings, in team A only.
            wait_ready(sdks['a'])
            assert sdks['a'].update_environment(EnvironmentName='web-prod', OptionSettings=[
                {'Namespace': 'aws:autoscaling:asg', 'OptionName': 'MaxSize', 'Value': '9'}])['Status'] == 'Updating'
            wait_ready(sdks['a'])
            failed = sdks['a'].describe_events(EnvironmentName='web-prod', Severity='ERROR')['Events']
            assert failed[0]['Message'].startswith('Failed to deploy the configuration change'), failed
            assert settings(sdks['a'], EnvironmentName='web-prod') == environments['a']
            assert len(sdks['b'].describe_events(EnvironmentName='web-prod', Severity='ERROR')['Events']) == 1

            for team in teams.values():
                team.stop()
                team.start()
            sdks = {key: team.client('elasticbeanstalk') for key, team in teams.items()}
            assert {key: settings(sdk, TemplateName='base') for key, sdk in sdks.items()} == expected
            assert {key: settings(sdk, EnvironmentName='web-prod') for key, sdk in sdks.items()} == environments

            payload = {'endpoint': teams['a'].endpoint, 'token': teams['a'].token, 'application': APP, 'template': 'base',
                       'environment': 'web-prod', 'template_settings': expected['a'], 'environment_settings': environments['a'],
                       'screenshots': str(screenshots)}
            runner = Path(__file__).with_name('beanstalk_config_browser.cjs')
            result = subprocess.run(['node', str(runner)], input=json.dumps(payload), text=True, capture_output=True, timeout=300)
            assert result.returncode == 0, result.stdout + result.stderr
            print(result.stdout.strip())

            # Deleting team A's application removes its templates and leaves team B's in place.
            sdks['a'].delete_application(ApplicationName=APP, TerminateEnvByForce=True)
            assert sdks['a'].describe_applications()['Applications'] == []
            refused('InvalidParameterValue', lambda: sdks['a'].describe_configuration_settings(ApplicationName=APP, TemplateName='base'), 400)
            assert settings(sdks['b'], TemplateName='base') == expected['b']
            sdks['b'].delete_application(ApplicationName=APP, TerminateEnvByForce=True)
            assert sdks['b'].describe_applications()['Applications'] == []
        finally:
            for team in teams.values():
                if team.process:
                    team.stop()
    print('Elastic Beanstalk configuration for two teams, token isolation, participant allow/deny, interrupted request and retry, '
          'failed configuration deployment, restart, Scalar Send, console 1440x960 and 390x844, and cleanup passed.')


if __name__ == '__main__':
    main()
