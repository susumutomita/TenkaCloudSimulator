"""Drive AWS User Notifications with boto3 against the built simulator: a
CodeCommit branch change becomes an inspectable notification in its Region,
and configurations, event rules, channels and notifications survive a restart."""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team
from scalar_reference import Reference

SOURCE, TYPE = 'aws.codecommit', 'CodeCommit Repository State Change'
CHANNEL = 'arn:aws:consoleapp:us-east-1:000000000000:destination/simulator'


def refused(call, code, status, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return
    raise AssertionError('accepted ' + call.__name__)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            east, tokyo = team.client('notifications'), team.client('notifications', region='ap-northeast-1')
            git_east, git_tokyo = team.client('codecommit'), team.client('codecommit', region='ap-northeast-1')
            refused(east.create_notification_configuration, 'ValidationException', 400, name='agg', description='d', aggregationDuration='SHORT')
            config = east.create_notification_configuration(name='deployments', description='Branch changes', aggregationDuration='NONE', tags={'team': 'a'})['arn']
            rule = east.create_event_rule(notificationConfigurationArn=config, source=SOURCE, eventType=TYPE, regions=['us-east-1', 'eu-west-1'])
            assert {r: s['status'] for r, s in rule['statusSummaryByRegion'].items()} == {'us-east-1': 'ACTIVE', 'eu-west-1': 'ACTIVE'}, rule
            assert east.get_notification_configuration(arn=config)['status'] == 'ACTIVE'
            # The simulator emits no EC2 events, so such a rule is INACTIVE.
            ec2 = east.create_event_rule(notificationConfigurationArn=config, source='aws.ec2', eventType='EC2 Instance State-change Notification', regions=['us-east-1'])
            assert ec2['statusSummaryByRegion']['us-east-1']['status'] == 'INACTIVE', ec2
            assert east.get_notification_configuration(arn=config)['status'] == 'PARTIALLY_ACTIVE'
            east.delete_event_rule(arn=ec2['arn'])
            east.update_event_rule(arn=rule['arn'], regions=['us-east-1'])
            assert east.get_notification_configuration(arn=config)['status'] == 'ACTIVE'
            east.associate_channel(arn=CHANNEL, notificationConfigurationArn=config)
            assert east.list_channels(notificationConfigurationArn=config)['channels'] == [CHANNEL]
            git_east.create_repository(repositoryName='service')
            git_tokyo.create_repository(repositoryName='service')
            commit = git_east.put_file(repositoryName='service', branchName='main', filePath='README', fileContent=b'hello',
                                       name='Fixture', email='fixture@example.invalid')['commitId']
            git_tokyo.put_file(repositoryName='service', branchName='main', filePath='README', fileContent=b'tokyo',
                               name='Fixture', email='fixture@example.invalid')
            [event] = east.list_notification_events()['notificationEvents']
            assert not tokyo.list_notification_events()['notificationEvents'], 'the Tokyo change matched a us-east-1 rule'
            assert event['notificationEvent']['messageComponents']['headline'] == 'CodeCommit branch main created in service', event
            content = east.get_notification_event(arn=event['arn'])['content']
            assert content['sourceEventMetadata']['source'] == SOURCE and content['textParts']['commit']['textByLocale']['en_US'] == commit
            with Reference(team) as reference:
                [seen] = reference.rest('notifications', 'ListNotificationEvents', 'GET', '/notification-events')['notificationEvents']
                assert seen['arn'] == event['arn'] and seen['notificationEvent']['messageComponents'] == event['notificationEvent']['messageComponents'], seen
            refused(tokyo.get_notification_event, 'ResourceNotFoundException', 404, arn=event['arn'])
            refused(east.list_notification_hubs, 'UnknownOperationException', 501)
        finally:
            team.stop()
        team.start()
        try:
            east = team.client('notifications')
            assert east.get_notification_configuration(arn=config)['status'] == 'ACTIVE'
            assert [r['arn'] for r in east.list_event_rules(notificationConfigurationArn=config)['eventRules']] == [rule['arn']]
            assert east.list_channels(notificationConfigurationArn=config)['channels'] == [CHANNEL]
            assert [e['arn'] for e in east.list_notification_events()['notificationEvents']] == [event['arn']]
            assert east.list_tags_for_resource(arn=config)['tags'] == {'team': 'a'}
            east.disassociate_channel(arn=CHANNEL, notificationConfigurationArn=config)
            east.delete_event_rule(arn=rule['arn'])
            east.delete_notification_configuration(arn=config)
            assert not east.list_notification_configurations()['notificationConfigurations']
            assert not east.list_notification_events()['notificationEvents']
        finally:
            team.stop()
    print('User Notifications: CodeCommit change to Regional notification, refusals, 501 for hubs, restart and cleanup passed.')


if __name__ == '__main__':
    main()
