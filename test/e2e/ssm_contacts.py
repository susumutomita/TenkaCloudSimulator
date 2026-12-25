"""Start incidents from a caller, an EventBridge rule and a CloudWatch alarm, and engage the contacts of the plan.

Two teams own separate processes, databases and token authorities. The script
activates a contact channel with the code that only the team operator can read,
lets an incident engage an escalation plan, accepts the page with its code,
publishes the updates to an SNS topic with a subscribed SQS queue and to a topic
that refuses them, starts incidents from a rule and from an alarm, and checks
participant permissions, a restart, the other team and the deletion of all data
with the replication set. No text message, call or email leaves the process.
"""
from datetime import datetime, timedelta, timezone
import json
import tempfile
import urllib.error

from aws_catalog import Team, refused

ACCOUNT = '000000000000'
SINK = '/_simulator/v1/incident-manager/sink/us-east-1/messages'


def identity(team, name, actions):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': actions, 'Resource': '*'}]})
    return team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken']


def sources(incidents):
    return [r['incidentRecordSource']['source'] for r in incidents.list_incident_records()['incidentRecordSummaries']]


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-contacts-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-contacts-b-') as b_dir:
        team, other = Team(a_dir), Team(b_dir)
        team.start()
        other.start()
        try:
            incidents, contacts, sns, sqs = (team.client(name) for name in ('ssm-incidents', 'ssm-contacts', 'sns', 'sqs'))
            replication = incidents.create_replication_set(regions={'us-east-1': {}})['arn']

            # A contact proves that they hold a channel with the code sent to it.
            contact = contacts.create_contact(Alias='oncall', Type='PERSONAL', Plan={'Stages': []})['ContactArn']
            mail = contacts.create_contact_channel(ContactId=contact, Name='mail', Type='EMAIL', DeliveryAddress={'SimpleAddress': 'oncall@example.test'})['ContactChannelArn']
            [code] = team.control('GET', SINK)['messages']
            assert code['kind'] == 'ACTIVATION_CODE' and code['sent'] is False and code['address'] == 'oncall@example.test'
            contacts.activate_contact_channel(ContactChannelId=mail, ActivationCode=code['code'])
            contacts.update_contact(ContactId=contact, Plan={'Stages': [{'DurationInMinutes': 5, 'Targets': [{'ChannelTargetInfo': {'ContactChannelId': mail}}]}]})
            chain = contacts.create_contact(Alias='chain', Type='ESCALATION', Plan={'Stages': [
                {'DurationInMinutes': 5, 'Targets': [{'ContactTargetInfo': {'ContactId': contact, 'IsEssential': True}}]}]})['ContactArn']

            # One topic lets Incident Manager publish to a queue, the other does not.
            told, silent = (sns.create_topic(Name=name)['TopicArn'] for name in ('told', 'silent'))
            sns.set_topic_attributes(TopicArn=told, AttributeName='Policy', AttributeValue=json.dumps({'Version': '2012-10-17', 'Statement': [
                {'Sid': 'IncidentManagerSNSPublishingPermissions', 'Effect': 'Allow', 'Principal': {'Service': 'ssm-incidents.amazonaws.com'},
                 'Action': 'SNS:Publish', 'Resource': told, 'Condition': {'StringEqualsIfExists': {'AWS:SourceAccount': ACCOUNT}}}]}))
            queue = sqs.create_queue(QueueName='updates')['QueueUrl']
            sns.subscribe(TopicArn=told, Protocol='sqs', Endpoint=sqs.get_queue_attributes(QueueUrl=queue, AttributeNames=['QueueArn'])['Attributes']['QueueArn'])
            plan = incidents.create_response_plan(name='checkout', engagements=[chain], chatChannel={'chatbotSns': [told]},
                incidentTemplate={'title': 'Checkout outage', 'impact': 1, 'notificationTargets': [{'snsTopicArn': silent}]})['arn']

            # StartIncident needs the permission to engage the contacts of the plan.
            starter = team.client('ssm-incidents', token=identity(team, 'starter', ['ssm-incidents:StartIncident']))
            refused('AccessDeniedException', lambda: starter.start_incident(responsePlanArn=plan), 403)
            identity(team, 'starter', ['ssm-incidents:StartIncident', 'ssm-contacts:StartEngagement'])
            first = starter.start_incident(responsePlanArn=plan)['incidentRecordArn']
            [engagement] = contacts.list_engagements(IncidentId=first)['Engagements']
            [page] = contacts.list_pages_by_engagement(EngagementId=engagement['EngagementArn'])['Pages']
            assert page['ContactArn'] == contact and page['Sender'] == 'starter' and 'SentTime' not in page
            state = team.control('GET', SINK)
            message = state['messages'][0]
            assert message['kind'] == 'PAGE' and message['subject'] == 'Incident: Checkout outage' and message['sent'] is False
            assert {(n['topicArn'], bool(n['failure'])) for n in state['notifications']} == {(told, False), (silent, True)}, state
            [received] = sqs.receive_message(QueueUrl=queue)['Messages']
            update = json.loads(json.loads(received['Body'])['Message'])
            assert update['incidentRecordArn'] == first and update['event'] == 'Incident started' and update['status'] == 'OPEN'
            refused('ValidationException', lambda: contacts.accept_page(PageId=page['PageArn'], AcceptType='READ', AcceptCode='0000000'), 400)
            contacts.accept_page(PageId=page['PageArn'], AcceptType='READ', AcceptCode=message['code'], Note='on it')
            assert contacts.describe_engagement(EngagementId=engagement['EngagementArn'])['StopTime']
            assert [r['ReceiptType'] for r in contacts.list_page_receipts(PageId=page['PageArn'])['Receipts']] == ['READ']

            # A denial of Incident Manager Contacts is HTTP 400, as its API reference documents.
            refused('AccessDeniedException', lambda: team.client('ssm-contacts', token=identity(team, 'nobody', ['sns:Publish'])).list_contacts(), 400)

            # A rule starts one incident for its events, and only for a caller who may start it.
            events = team.client('events')
            events.create_event_bus(Name='shop')
            events.put_rule(Name='failed', EventBusName='shop', EventPattern='{"source":["shop"]}')
            assert events.put_targets(Rule='failed', EventBusName='shop', Targets=[{'Id': 'plan', 'Arn': plan}])['FailedEntryCount'] == 0
            entry = {'EventBusName': 'shop', 'Source': 'shop', 'DetailType': 'Failed', 'Detail': '{}', 'Resources': ['arn:aws:s3:::orders']}
            team.client('events', token=identity(team, 'sender', ['events:PutEvents'])).put_events(Entries=[entry])
            assert sources(incidents) == ['aws.ssm-incidents.custom']
            events.put_events(Entries=[entry, entry])
            assert sources(incidents) == ['aws.ssm-incidents.custom', 'aws.events']
            second = incidents.list_incident_records()['incidentRecordSummaries'][1]['arn']
            [item] = incidents.list_related_items(incidentRecordArn=second)['relatedItems']
            assert item['identifier'] == {'type': 'INVOLVED_RESOURCE', 'value': {'arn': 'arn:aws:s3:::orders'}}, item

            # An alarm that goes into ALARM starts one, which the list of incidents shows at once.
            cloudwatch = team.client('cloudwatch')
            alarm = dict(AlarmName='errors', Namespace='Shop', MetricName='Errors', Unit='Count', Statistic='Sum', Period=60, EvaluationPeriods=1,
                         Threshold=0, ComparisonOperator='GreaterThanThreshold', AlarmActions=[plan])
            author = team.client('cloudwatch', token=identity(team, 'alarm-author', ['cloudwatch:PutMetricAlarm']))
            refused('AccessDenied', lambda: author.put_metric_alarm(**alarm), 403)
            cloudwatch.put_metric_alarm(**alarm)
            assert cloudwatch.describe_alarms(AlarmNames=['errors'])['MetricAlarms'][0]['AlarmActions'] == [plan]
            minute = datetime.now(timezone.utc).replace(second=0, microsecond=0)
            cloudwatch.put_metric_data(Namespace='Shop', MetricData=[
                {'MetricName': 'Errors', 'Unit': 'Count', 'Value': 1, 'Timestamp': at} for at in (minute - timedelta(seconds=1), minute)])
            assert sources(incidents) == ['aws.ssm-incidents.custom', 'aws.events', 'aws.cloudwatch']
            [action] = team.control('GET', SINK)['alarmActions']
            assert action['failure'] == '' and action['alarmArn'].endswith(':alarm:errors') and action['responsePlanArn'] == plan
            assert len(contacts.list_engagements()['Engagements']) == 3

            # Only the operator reads the codes, whatever a participant may do.
            try:
                team.control('GET', SINK, token=identity(team, 'member', ['*']))
                raise AssertionError('a participant read the operator page')
            except urllib.error.HTTPError as error:
                assert error.code == 403

            # A restart keeps the state, and the other team sees none of it.
            before = contacts.list_engagements()['Engagements']
            team.stop()
            team.start()
            incidents, contacts = team.client('ssm-incidents'), team.client('ssm-contacts')
            assert contacts.list_engagements()['Engagements'] == before
            assert contacts.list_page_receipts(PageId=page['PageArn'])['Receipts'][0]['ReceiptInfo'] == 'on it'
            foreign = other.client('ssm-contacts')
            assert foreign.list_contacts()['Contacts'] == [] and other.control('GET', SINK)['messages'] == []
            refused('ResourceNotFoundException', lambda: foreign.get_contact(ContactId=contact), 400)

            # The replication set takes all data of Incident Manager with it.
            incidents.delete_replication_set(arn=replication)
            assert contacts.list_contacts()['Contacts'] == [] and contacts.list_engagements()['Engagements'] == []
            assert team.control('GET', SINK) == {'messages': [], 'notifications': [], 'alarmActions': []}
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('Incident Manager contacts: activation, engagement, page receipt, SNS updates, EventBridge and CloudWatch starts, permissions, restart, isolation and cleanup passed.')


if __name__ == '__main__':
    main()
