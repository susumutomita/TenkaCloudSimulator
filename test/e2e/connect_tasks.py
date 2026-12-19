"""Run Amazon Connect task contacts through a published flow with the pinned boto3, across a restart, for two teams.

Run by hand: python3 -B test/e2e/connect_tasks.py (needs dist/tenkacloud-simulator).
No CI step runs this script; aws_catalog_fixtures.py covers the same operations in CI.
"""
import json
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team


def refused(code, status, function, **kwargs):
    try:
        function(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'expected {code}')


def flow(queue):
    return json.dumps({'Version': '2019-10-30', 'StartAction': 'set', 'Actions': [
        {'Identifier': 'set', 'Type': 'UpdateContactAttributes',
         'Parameters': {'Attributes': {'routed': 'yes'}, 'TargetContact': 'Current'}, 'Transitions': {'NextAction': 'tier'}},
        {'Identifier': 'tier', 'Type': 'Compare', 'Parameters': {'ComparisonValue': '$.Attributes.tier'},
         'Transitions': {'Conditions': [{'NextAction': 'queue', 'Condition': {'Operator': 'Equals', 'Operands': ['gold']}}],
                         'Errors': [{'NextAction': 'bye', 'ErrorType': 'NoMatchingCondition'}]}},
        {'Identifier': 'queue', 'Type': 'UpdateContactTargetQueue', 'Parameters': {'QueueId': queue},
         'Transitions': {'NextAction': 'transfer', 'Errors': [{'NextAction': 'bye', 'ErrorType': 'NoMatchingError'}]}},
        {'Identifier': 'transfer', 'Type': 'TransferContactToQueue',
         'Transitions': {'Errors': [{'NextAction': 'full', 'ErrorType': 'QueueAtCapacity'}]}},
        {'Identifier': 'full', 'Type': 'UpdateContactAttributes',
         'Parameters': {'Attributes': {'overflow': 'yes'}, 'TargetContact': 'Current'}, 'Transitions': {'NextAction': 'bye'}},
        {'Identifier': 'bye', 'Type': 'DisconnectParticipant', 'Transitions': {}},
    ]})


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            sdk = team.client('connect')
            instance = sdk.create_instance(IdentityManagementType='CONNECT_MANAGED', InstanceAlias='e2e-center',
                                           InboundCallsEnabled=True, OutboundCallsEnabled=False)['Id']
            assert sdk.describe_instance(InstanceId=instance)['Instance']['InstanceStatus'] == 'ACTIVE'
            queue = sdk.create_queue(InstanceId=instance, Name='support', HoursOfOperationId='hours', MaxContacts=1)['QueueId']
            problems = refused('InvalidContactFlowException', 400, sdk.create_contact_flow, InstanceId=instance, Name='broken',
                               Type='CONTACT_FLOW', Content=json.dumps({'Version': '2019-10-30', 'StartAction': 'x', 'Actions': []}))
            assert problems.get('problems'), problems
            created = sdk.create_contact_flow(InstanceId=instance, Name='routing', Type='CONTACT_FLOW', Content=flow(queue))
            flow_id = created['ContactFlowId']
            assert len(created['FlowContentSha256']) == 64
            assert sdk.describe_contact_flow(InstanceId=instance, ContactFlowId=flow_id)['ContactFlow']['Status'] == 'PUBLISHED'
            queued = sdk.start_task_contact(InstanceId=instance, ContactFlowId=flow_id, Name='first', Attributes={'tier': 'gold'})['ContactId']
            full = sdk.start_task_contact(InstanceId=instance, ContactFlowId=flow_id, Name='second', Attributes={'tier': 'gold'})['ContactId']
            contact = sdk.describe_contact(InstanceId=instance, ContactId=queued)['Contact']
            assert contact['QueueInfo']['Id'] == queue and 'DisconnectTimestamp' not in contact, contact
            contact = sdk.describe_contact(InstanceId=instance, ContactId=full)['Contact']
            assert contact['DisconnectReason'] == 'CONTACT_FLOW_DISCONNECT' and contact['Attributes']['overflow'] == 'yes', contact
            # The other team's process, database and token see nothing of this team.
            refused('ResourceNotFoundException', 404, other.client('connect').describe_contact, InstanceId=instance, ContactId=queued)
            assert other.client('connect').list_instances()['InstanceSummaryList'] == []

            team.stop()
            team.start()
            sdk = team.client('connect')
            contact = sdk.describe_contact(InstanceId=instance, ContactId=queued)['Contact']
            assert contact['QueueInfo']['Id'] == queue and contact['Attributes'] == {'tier': 'gold', 'routed': 'yes'}, contact
            sdk.stop_contact(InstanceId=instance, ContactId=queued)
            assert sdk.describe_contact(InstanceId=instance, ContactId=queued)['Contact']['DisconnectReason'] == 'API'
            refused('ContactNotFoundException', 410, sdk.stop_contact, InstanceId=instance, ContactId=queued)
            sdk.update_contact_attributes(InstanceId=instance, InitialContactId=queued, Attributes={'note': 'closed'})
            assert sdk.get_contact_attributes(InstanceId=instance, InitialContactId=queued)['Attributes']['note'] == 'closed'
            refused('UnknownOperationException', 501, sdk.start_chat_contact, InstanceId=instance, ContactFlowId=flow_id,
                    ParticipantDetails={'DisplayName': 'customer'})

            sdk.delete_contact_flow(InstanceId=instance, ContactFlowId=flow_id)
            sdk.delete_queue(InstanceId=instance, QueueId=queue)
            sdk.delete_instance(InstanceId=instance)
            assert sdk.list_instances()['InstanceSummaryList'] == []
        finally:
            team.stop()
            other.stop()
    print('Connect flow validation, queued and overflow task contacts, restart, stop, attributes, team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
