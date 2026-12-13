"""Drive Verified Permissions policy evaluation through the pinned SDK, across a restart."""
import json
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

SCHEMA = json.dumps({'App': {'entityTypes': {'User': {'memberOfTypes': ['Group']}, 'Group': {}, 'Photo': {}},
                             'actions': {'view': {}}}})


def refused(call, code):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        return
    raise AssertionError('call unexpectedly succeeded')


def ask(sdk, store, resource='p1', **extra):
    return sdk.is_authorized(policyStoreId=store, principal={'entityType': 'App::User', 'entityId': 'alice'},
                             action={'actionType': 'App::Action', 'actionId': 'view'},
                             resource={'entityType': 'App::Photo', 'entityId': resource}, **extra)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('verifiedpermissions')
            store = sdk.create_policy_store(validationSettings={'mode': 'STRICT'})['policyStoreId']
            refused(lambda: sdk.create_policy(policyStoreId=store, definition={'static': {'statement': 'permit(principal, action, resource);'}}),
                    'ValidationException')  # STRICT without a schema rejects every policy
            sdk.put_schema(policyStoreId=store, definition={'cedarJson': SCHEMA})
            group = sdk.create_policy(policyStoreId=store, definition={'static': {
                'statement': 'permit(principal in App::Group::"staff", action == App::Action::"view", resource is App::Photo) when { context.mfa };'}})['policyId']
            ban = sdk.create_policy(policyStoreId=store, definition={'static': {
                'statement': 'forbid(principal, action, resource == App::Photo::"secret");'}})['policyId']
            refused(lambda: sdk.create_policy(policyStoreId=store, definition={'static': {
                'statement': 'permit(principal, action, resource) when { ip("1.2.3.4").isIpv4() };'}}), 'ValidationException')
            assert len(sdk.list_policies(policyStoreId=store)['policies']) == 2
            entities = {'entityList': [{'identifier': {'entityType': 'App::User', 'entityId': 'alice'},
                                        'parents': [{'entityType': 'App::Group', 'entityId': 'staff'}]}]}
            mfa = {'contextMap': {'mfa': {'boolean': True}}}

            def check():
                allowed = ask(sdk, store, entities=entities, context=mfa)
                assert allowed['decision'] == 'ALLOW' and [p['policyId'] for p in allowed['determiningPolicies']] == [group], allowed
                denied = ask(sdk, store, resource='secret', entities=entities, context=mfa)
                assert denied['decision'] == 'DENY' and [p['policyId'] for p in denied['determiningPolicies']] == [ban], denied
                default = ask(sdk, store, entities=entities, context={'contextMap': {'mfa': {'boolean': False}}})
                assert default['decision'] == 'DENY' and not default['determiningPolicies'] and not default['errors'], default
                broken = ask(sdk, store, entities=entities)
                assert broken['decision'] == 'DENY' and len(broken['errors']) == 1, broken
            check()
            team.stop()
            team.start()
            sdk = team.client('verifiedpermissions')
            check()
            sdk.delete_policy(policyStoreId=store, policyId=ban)
            assert ask(sdk, store, resource='secret', entities=entities, context=mfa)['decision'] == 'ALLOW'
            sdk.delete_policy_store(policyStoreId=store)
            assert not sdk.list_policy_stores()['policyStores']
            refused(lambda: sdk.get_policy(policyStoreId=store, policyId=group), 'ResourceNotFoundException')
        finally:
            team.stop()
    print('Verified Permissions schema, STRICT validation, forbid and default deny, errors, restart and cleanup passed.')


if __name__ == '__main__':
    main()
