"""Drive AWS End User Messaging SMS with boto3 against the built binary: sender IDs, a pool, sends into
the local sink, message feedback, a participant's policy, a second team, a restart and the cleanup."""
import json
import tempfile
import time
import urllib.error
import urllib.request

from botocore.exceptions import ClientError
from aws_catalog import Team

SUCCESS, FAILURE = '+43676800442031', '+43676800442032'


def refused(call, code, reason=None, status=400):
    try:
        call()
    except ClientError as error:
        response = error.response
        assert response['Error']['Code'] == code, response
        assert response['ResponseMetadata']['HTTPStatusCode'] == status, response
        assert reason is None or response.get('Reason') == reason, response
        return
    raise AssertionError(f'expected {code}')


def sink(team, suffix='', method='GET', token=None, region='us-east-1'):
    request = urllib.request.Request(f'{team.endpoint}/_simulator/v1/sms/sink/{region}/messages{suffix}', method=method,
                                     headers={'X-Simulator-Token': token or team.token})
    try:
        with urllib.request.urlopen(request, timeout=5) as response:
            text = response.read()
            return response.status, json.loads(text) if text else None
    except urllib.error.HTTPError as error:
        return error.code, None


def settled(team):
    """The Region's messages once every one has reached its simulated outcome, two seconds after acceptance."""
    deadline = time.monotonic() + 10
    while True:
        status, listed = sink(team)
        if all(m['history'][-1]['isFinal'] for m in listed['messages']) or time.monotonic() > deadline:
            return status, listed
        time.sleep(0.2)


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, peer = Team(first), Team(second)
        team.start()
        peer.start()
        try:
            sms = team.client('pinpoint-sms-voice-v2')
            sender = sms.request_sender_id(SenderId='Shop', IsoCountryCode='AT', MessageTypes=['TRANSACTIONAL'])
            assert sender['SenderIdArn'].endswith(':sender-id/Shop/AT') and sender['MonthlyLeasingPrice'] == '0.00' and sender['Registered'] is False
            sms.request_sender_id(SenderId='Berlin', IsoCountryCode='DE', MessageTypes=['TRANSACTIONAL'])
            refused(lambda: sms.request_sender_id(SenderId='Shop', IsoCountryCode='US'), 'ValidationException', 'SENDER_ID_NOT_SUPPORTED')
            refused(lambda: sms.request_sender_id(SenderId='Shop', IsoCountryCode='GB'), 'ValidationException', 'SENDER_ID_REQUIRES_REGISTRATION')
            refused(lambda: sms.request_sender_id(SenderId='-bad', IsoCountryCode='AT'), 'ValidationException', 'FIELD_VALIDATION_FAILED')
            refused(lambda: sms.request_sender_id(SenderId='Shop', IsoCountryCode='AT'), 'ConflictException', 'RESOURCE_ALREADY_EXISTS')

            pool = sms.create_pool(OriginationIdentity='Shop', IsoCountryCode='AT', MessageType='TRANSACTIONAL')
            pool_id = pool['PoolId']
            assert pool['Status'] == 'ACTIVE' and pool['OptOutListName'] == 'Default' and pool['CreatedTimestamp'].year >= 2026
            sms.associate_origination_identity(PoolId=pool_id, OriginationIdentity='Berlin', IsoCountryCode='DE')
            pages = list(sms.get_paginator('list_pool_origination_identities').paginate(PoolId=pool_id, PaginationConfig={'PageSize': 1}))
            assert [i['OriginationIdentity'] for page in pages for i in page['OriginationIdentities']] == ['Shop', 'Berlin'], pages
            assert len(pages) == 2
            assert [p['PoolId'] for p in sms.get_paginator('describe_pools').paginate().build_full_result()['Pools']] == [pool_id]
            assert len(sms.get_paginator('describe_sender_ids').paginate(PaginationConfig={'PageSize': 1}).build_full_result()['SenderIds']) == 2
            refused(lambda: sms.release_sender_id(SenderId='Shop', IsoCountryCode='AT'), 'ConflictException', 'SENDER_ID_ASSOCIATED_TO_POOL')

            sms.create_configuration_set(ConfigurationSetName='events')
            accepted = sms.send_text_message(DestinationPhoneNumber=SUCCESS, OriginationIdentity=pool_id, MessageBody='Your code is 1234',
                                             MessageType='TRANSACTIONAL', ConfigurationSetName='events', MessageFeedbackEnabled=True)['MessageId']
            german = sms.send_text_message(DestinationPhoneNumber='+4917717817034', OriginationIdentity=pool['PoolArn'], MessageBody='Hallo')['MessageId']
            failing = sms.send_text_message(DestinationPhoneNumber=FAILURE, OriginationIdentity=sender['SenderIdArn'], MessageBody='never arrives')['MessageId']
            refused(lambda: sms.send_text_message(DestinationPhoneNumber='+12065550100', OriginationIdentity='Shop', MessageBody='x'), 'ValidationException')
            refused(lambda: sms.send_text_message(DestinationPhoneNumber='+14254147970', OriginationIdentity='Shop', MessageBody='x'), 'ValidationException')
            refused(lambda: sms.send_text_message(DestinationPhoneNumber='+14254147755', OriginationIdentity=pool_id, MessageBody='x'), 'ConflictException', 'NO_ORIGINATION_IDENTITIES_FOUND')
            refused(lambda: sms.send_text_message(DestinationPhoneNumber=SUCCESS, OriginationIdentity='Shop', MessageBody='x', TimeToLive=60), 'ValidationException')
            refused(lambda: sms.send_voice_message(DestinationPhoneNumber=SUCCESS, OriginationIdentity='Shop'), 'UnknownOperationException', status=501)

            status, listed = settled(team)
            records = {m['messageId']: m for m in listed['messages']}
            assert status == 200 and [m['messageId'] for m in listed['messages']] == [failing, german, accepted], listed
            assert records[accepted]['outcome'] == 'SUCCESS' and records[accepted]['feedback'] == 'PENDING' and records[accepted]['body'] == 'Your code is 1234'
            assert [s['status'] for s in records[accepted]['history']] == ['QUEUED', 'PENDING', 'SUCCESSFUL'] and records[failing]['status'] == 'UNKNOWN'
            assert 'not sent to a carrier' in records[accepted]['statusDescription']
            assert records[accepted]['originationIdentity'] == sender['SenderIdArn'] and records[accepted]['pool'] == pool['PoolArn']
            assert records[german]['country'] == 'DE' and records[german]['originationIdentity'].endswith(':sender-id/Berlin/DE')
            assert records[failing]['outcome'] == 'FAILURE' and records[failing]['feedback'] == 'NOT_REQUESTED' and 'pool' not in records[failing]
            assert sms.put_message_feedback(MessageId=accepted, MessageFeedbackStatus='RECEIVED')['MessageFeedbackStatus'] == 'RECEIVED'
            refused(lambda: sms.put_message_feedback(MessageId=failing, MessageFeedbackStatus='RECEIVED'), 'ResourceNotFoundException')
            assert sink(team, '/' + accepted)[1]['feedback'] == 'RECEIVED'

            # The other team's process and the other Region hold nothing of this.
            other = peer.client('pinpoint-sms-voice-v2')
            assert other.describe_sender_ids()['SenderIds'] == [] and other.describe_pools()['Pools'] == []
            assert sink(peer)[1] == {'messages': []} and sink(peer, '/' + accepted)[0] == 404
            refused(lambda: other.put_message_feedback(MessageId=accepted, MessageFeedbackStatus='FAILED'), 'ResourceNotFoundException')
            tokyo = team.client('pinpoint-sms-voice-v2', region='ap-northeast-1')
            assert tokyo.describe_pools()['Pools'] == [] and sink(team, region='ap-northeast-1')[1] == {'messages': []}
            refused(lambda: tokyo.send_text_message(DestinationPhoneNumber=SUCCESS, OriginationIdentity=pool['PoolArn'], MessageBody='x'), 'ResourceNotFoundException')

            # A participant sends only as its policy allows and never reads the sink.
            team.control('PUT', '/_simulator/v1/iam/principals/sms-sender/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'sms-voice:SendTextMessage', 'Resource': sender['SenderIdArn']}]})
            token = team.control('POST', '/_simulator/v1/access', {'Principal': 'sms-sender'})['AccessToken']
            participant = team.client('pinpoint-sms-voice-v2', token=token)
            allowed = participant.send_text_message(DestinationPhoneNumber=SUCCESS, OriginationIdentity='Shop', MessageBody='from a participant')['MessageId']
            refused(lambda: participant.send_text_message(DestinationPhoneNumber=SUCCESS, OriginationIdentity=pool_id, MessageBody='x'), 'AccessDeniedException')
            refused(lambda: participant.describe_pools(), 'AccessDeniedException')
            refused(lambda: participant.delete_pool(PoolId=pool_id), 'AccessDeniedException')
            assert sink(team, token=token)[0] == 403 and sink(team, '/' + allowed, method='DELETE', token=token)[0] == 403
            assert len(sink(team)[1]['messages']) == 4

            team.stop()
            team.start()
            sms = team.client('pinpoint-sms-voice-v2')
            assert [m['messageId'] for m in sink(team)[1]['messages']] == [allowed, failing, german, accepted]
            assert sink(team, '/' + accepted)[1]['feedback'] == 'RECEIVED'
            assert len(sms.list_pool_origination_identities(PoolId=pool_id)['OriginationIdentities']) == 2
            assert sms.describe_pools(PoolIds=[pool_id])['Pools'][0]['CreatedTimestamp'] == pool['CreatedTimestamp']
            sms.send_text_message(DestinationPhoneNumber=SUCCESS, OriginationIdentity=pool_id, MessageBody='after restart')

            for message in sink(team)[1]['messages']:
                assert sink(team, '/' + message['messageId'], method='DELETE') == (204, None)
            assert sink(team, '/' + accepted)[0] == 404 and sink(team)[1] == {'messages': []}
            sms.disassociate_origination_identity(PoolId=pool_id, OriginationIdentity='Berlin', IsoCountryCode='DE')
            assert sms.delete_pool(PoolId=pool_id)['Status'] == 'DELETING'
            for name, country in (('Shop', 'AT'), ('Berlin', 'DE')):
                sms.release_sender_id(SenderId=name, IsoCountryCode=country)
            sms.delete_configuration_set(ConfigurationSetName='events')
            assert sms.describe_sender_ids()['SenderIds'] == [] and sms.describe_pools()['Pools'] == []
        finally:
            for running in (team, peer):
                if running.process is not None:
                    running.stop()
    print('End User Messaging SMS sender IDs, pool, local sink, feedback, policy, isolation, restart and cleanup passed')


if __name__ == '__main__':
    main()
