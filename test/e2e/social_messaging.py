"""AWS End User Messaging Social through boto3 against the built binary.

The simulator never contacts Meta. The local signup fixture token
tcsim-local-whatsapp-signup-NN stands in for Meta's embedded signup and names
the fictional number +1206555 01NN. This script links a WhatsApp Business
Account, configures it, sends a message into the local sink, restarts the
process, re-reads both and disassociates it.
Run it by hand with the pinned virtualenv after building dist/tenkacloud-simulator.
"""
import json
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team


def signup(client, nn):
    """Start a fixture signup and return the values the finalization needs."""
    result = client.associate_whatsapp_business_account(
        signupCallback={'accessToken': f'tcsim-local-whatsapp-signup-{nn:02d}'})['signupCallbackResult']
    [(meta, account)] = result['linkedAccountsWithIncompleteSetup'].items()
    [phone] = account['unregisteredWhatsAppPhoneNumbers']
    assert account['registrationStatus'] == 'INCOMPLETE' and phone['phoneNumber'] == f'+120655501{nn:02d}'
    return {'token': result['associateInProgressToken'], 'waba_id': account['wabaId'],
            'meta_waba_id': meta, 'phone_id': phone['phoneNumberId']}


def fixture_values(team):
    """Values for catalog_fixtures/socialmessaging.json."""
    return signup(team.client('socialmessaging'), 40)


def refused(code, call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return error.response['ResponseMetadata']['HTTPStatusCode']
    raise AssertionError(f'{call.__name__} succeeded')


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-social-') as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('socialmessaging')
            assert refused('InvalidParametersException', sdk.associate_whatsapp_business_account,
                           signupCallback={'accessToken': 'not-a-local-fixture'}) == 400
            first = signup(sdk, 1)
            sdk.associate_whatsapp_business_account(setupFinalization={
                'associateInProgressToken': first['token'],
                'phoneNumbers': [{'id': first['phone_id'], 'twoFactorPin': '123456', 'dataLocalizationRegion': 'DE'}],
                'waba': {'id': first['waba_id'], 'tags': [{'key': 'team', 'value': 'support'}]}})
            assert refused('InvalidParametersException', sdk.associate_whatsapp_business_account, setupFinalization={
                'associateInProgressToken': first['token'], 'phoneNumbers': [{'id': first['phone_id'], 'twoFactorPin': '1'}]}) == 400
            second = signup(sdk, 2)
            sdk.associate_whatsapp_business_account(setupFinalization={
                'associateInProgressToken': second['token'], 'phoneNumbers': [{'id': second['phone_id'], 'twoFactorPin': '654321'}]})
            account = sdk.get_linked_whatsapp_business_account(id=first['waba_id'])['account']
            assert account['registrationStatus'] == 'COMPLETE' and account['wabaId'] == first['meta_waba_id']
            assert account['phoneNumbers'][0]['dataLocalizationRegion'] == 'DE'
            sdk.put_whatsapp_business_account_event_destinations(id=account['arn'], eventDestinations=[
                {'eventDestinationArn': 'arn:aws:sns:us-east-1:000000000000:whatsapp-events'}])
            page = sdk.list_linked_whatsapp_business_accounts(maxResults=1)
            rest = sdk.list_linked_whatsapp_business_accounts(nextToken=page['nextToken'])
            assert [a['id'] for a in page['linkedAccounts'] + rest['linkedAccounts']] == [first['waba_id'], second['waba_id']]
            phone = sdk.get_linked_whatsapp_business_account_phone_number(id=second['phone_id'])
            assert phone['linkedWhatsAppBusinessAccountId'] == second['waba_id']
            sdk.tag_resource(resourceArn=phone['phoneNumber']['arn'], tags=[{'key': 'line', 'value': 'b'}])
            assert refused('InvalidParametersException', sdk.send_whatsapp_message, originationPhoneNumberId=second['phone_id'],
                           message=b'{}', metaApiVersion='v20.0') == 400
            text = {'messaging_product': 'whatsapp', 'to': '14255550150', 'type': 'text', 'text': {'body': 'Hello'}}
            sent = sdk.send_whatsapp_message(originationPhoneNumberId=second['phone_id'], message=json.dumps(text), metaApiVersion='v20.0')
            assert sdk.list_linked_whatsapp_business_accounts(maxResults=1).get('nextToken')
            team.stop()
            team.start()
            sdk = team.client('socialmessaging')
            account = sdk.get_linked_whatsapp_business_account(id=first['waba_id'])['account']
            assert account['eventDestinations'] == [{'eventDestinationArn': 'arn:aws:sns:us-east-1:000000000000:whatsapp-events'}]
            [kept] = team.control('GET', f"/_simulator/v1/social/sink/us-east-1/{second['phone_id']}/messages")['messages']
            assert (kept['messageId'], kept['direction'], kept['payload']) == (sent['messageId'], 'OUTBOUND', text)
            assert sdk.list_tags_for_resource(resourceArn=phone['phoneNumber']['arn'])['tags'] == [{'key': 'line', 'value': 'b'}]
            assert refused('ValidationException', sdk.list_linked_whatsapp_business_accounts, nextToken=page['nextToken']) == 400
            assert not team.client('socialmessaging', region='ap-northeast-1').list_linked_whatsapp_business_accounts()['linkedAccounts']
            for linked in (first, second):
                sdk.disassociate_whatsapp_business_account(id=linked['waba_id'])
            assert refused('ResourceNotFoundException', sdk.get_linked_whatsapp_business_account_phone_number, id=second['phone_id']) == 404
            assert not sdk.list_linked_whatsapp_business_accounts()['linkedAccounts']
        finally:
            team.stop()
    print('End User Messaging Social local signup, sink, restart and cleanup passed')


if __name__ == '__main__':
    main()
