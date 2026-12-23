"""AWS End User Messaging Push through the real binary and pinned boto3.

Projects, the GCM (FCM) and APNs channels, SendMessages to device addresses
and the operator's local delivery records, across a restart, two teams and
participant policies, read back in the console and from the API reference.
The service-scripts job of a manual CI run starts it.
"""
import json
import tempfile
import urllib.error

from aws_catalog import Team, refused
from aws_catalog_console import expect_record
from scalar_reference import Reference


def records(team, app):
    return team.control('GET', f'/_simulator/v1/push/sink/us-east-1/{app}/messages')['messages']


def main():
    with tempfile.TemporaryDirectory() as a_dir, tempfile.TemporaryDirectory() as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            push = a.client('pinpoint')
            app = push.create_app(CreateApplicationRequest={'Name': 'storefront'})['ApplicationResponse']['Id']
            push.update_gcm_channel(ApplicationId=app, GCMChannelRequest={
                'ServiceJson': json.dumps({'type': 'service_account', 'project_id': 'local'}), 'DefaultAuthenticationMethod': 'TOKEN'})
            push.update_apns_channel(ApplicationId=app, APNSChannelRequest={
                'TokenKey': 'local-token-key', 'TokenKeyId': 'KEYID00001', 'TeamId': 'TEAMID0001', 'BundleId': 'test.local.app', 'Enabled': False})
            sent = push.send_messages(ApplicationId=app, MessageRequest={
                'MessageConfiguration': {'DefaultPushNotificationMessage': {'Title': 'Order', 'Body': 'Shipped'}},
                'Addresses': {'android-device': {'ChannelType': 'GCM'}, 'ios-device': {'ChannelType': 'APNS', 'BodyOverride': 'On its way'}},
                'TraceId': 'e2e-trace'})['MessageResponse']['Result']
            assert sent['android-device']['DeliveryStatus'] == 'SUCCESSFUL' and sent['android-device']['StatusCode'] == 200, sent
            assert sent['ios-device']['DeliveryStatus'] == 'PERMANENT_FAILURE', sent
            refused('BadRequestException', lambda: push.send_messages(ApplicationId=app, MessageRequest={
                'MessageConfiguration': {}, 'Endpoints': {'stored-endpoint': {}}}), 400)
            refused('UnknownOperationException', lambda: push.get_endpoint(ApplicationId=app, EndpointId='stored-endpoint'), 501)
            before = records(a, app)
            assert len(before) == 2 and {r['address'] for r in before} == {'android-device', 'ios-device'}, before
            delivered = next(r for r in before if r['address'] == 'android-device')
            assert delivered['messageId'] == sent['android-device']['MessageId'] and delivered['traceId'] == 'e2e-trace'
            assert delivered['payload']['message'] == {'Title': 'Order', 'Body': 'Shipped'}, delivered

            # The other team's process, database and token see nothing.
            refused('NotFoundException', lambda: b.client('pinpoint').get_gcm_channel(ApplicationId=app), 404)
            try:
                b.control('GET', f'/_simulator/v1/push/sink/us-east-1/{app}/messages')
                raise AssertionError('peer read records')
            except urllib.error.HTTPError as error:
                assert error.code == 404

            # A participant needs mobiletargeting:SendMessages on the project's messages resource.
            messages = f'arn:aws:mobiletargeting:us-east-1:000000000000:apps/{app}/messages'
            def policy(*statements):
                a.control('PUT', '/_simulator/v1/iam/principals/sender/policy', {'Version': '2012-10-17', 'Statement': list(statements)})
            policy({'Effect': 'Allow', 'Action': 'mobiletargeting:GetApps', 'Resource': '*'})
            token = a.control('POST', '/_simulator/v1/access', {'Principal': 'sender'})['AccessToken']
            sender = a.client('pinpoint', token)
            request = {'MessageConfiguration': {}, 'Addresses': {'android-device': {'ChannelType': 'GCM'}}}
            refused('ForbiddenException', lambda: sender.send_messages(ApplicationId=app, MessageRequest=request), 403)
            policy({'Effect': 'Allow', 'Action': 'mobiletargeting:SendMessages', 'Resource': messages},
                   {'Effect': 'Deny', 'Action': 'mobiletargeting:SendMessages', 'Resource': messages})
            refused('ForbiddenException', lambda: sender.send_messages(ApplicationId=app, MessageRequest=request), 403)
            assert len(records(a, app)) == 2
            policy({'Effect': 'Allow', 'Action': 'mobiletargeting:SendMessages', 'Resource': messages})
            assert sender.send_messages(ApplicationId=app, MessageRequest=request)['MessageResponse']['Result']['android-device']['DeliveryStatus'] == 'SUCCESSFUL'

            a.stop()
            a.start()
            push = a.client('pinpoint')
            assert push.get_gcm_channel(ApplicationId=app)['GCMChannelResponse']['HasFcmServiceCredentials'] is True
            assert push.get_apns_channel(ApplicationId=app)['APNSChannelResponse']['Enabled'] is False
            assert [x['Id'] for x in push.get_apps(PageSize='1')['ApplicationsResponse']['Item']] == [app]
            assert len(records(a, app)) == 3

            with Reference(a) as reference:
                gcm = reference.rest('pinpoint', 'GetGcmChannel', 'GET', '/v1/apps/{application-id}/channels/gcm', {'application-id': app})
                assert (gcm['ApplicationId'], gcm['DefaultAuthenticationMethod'], gcm['Version']) == (app, 'TOKEN', 1) and 'Credential' not in gcm, gcm
                with reference.console('Amazon Pinpoint') as page:
                    page.get_by_role('row').filter(has_text=app).first.get_by_role('radio').check()
                    expect_record(page, {'Channel': 'GCM (FCM)', 'State': 'Enabled', 'Authentication': 'TOKEN', 'Version': '1'})
                    expect_record(page, {'Channel': 'APNs', 'State': 'Disabled', 'Authentication': 'TOKEN', 'Version': '1'})
                    expect_record(page, {'Address': 'ios-device', 'Channel': 'APNS', 'Delivery status': 'PERMANENT_FAILURE'})

            a.control('DELETE', f'/_simulator/v1/push/sink/us-east-1/{app}/messages')
            assert records(a, app) == []
            push.delete_apns_channel(ApplicationId=app)
            push.delete_app(ApplicationId=app)
            refused('NotFoundException', lambda: push.get_gcm_channel(ApplicationId=app), 404)
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()
    print('push messaging e2e passed')


if __name__ == '__main__':
    main()
