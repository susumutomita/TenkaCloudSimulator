"""Drive AppFabric authorizations and ingestion destinations through the real SDK, with a restart.

tenants_flags() starts a simulator with one operator-declared synthetic tenant;
its records are fixture data, not data of a real application.
"""
from contextlib import contextmanager
import json
from pathlib import Path
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team, refused

CREDENTIAL = {'apiKeyCredential': {'apiKey': 'local-only-key'}}
TENANT = {'tenantIdentifier': 'example.okta.com', 'tenantDisplayName': 'Example'}


@contextmanager
def tenants_flags():
    with tempfile.TemporaryDirectory(prefix='tcsim-appfabric-') as directory:
        path = Path(directory) / 'tenants.json'
        path.write_text(json.dumps({'tenants': [{'app': 'OKTA', 'tenantIdentifier': TENANT['tenantIdentifier'],
            'auditLogs': [{'eventType': 'user.session.start', 'actor': 'synthetic@example.test'}]}]}))
        yield ('--appfabric-tenants-file', str(path))


def destination(bucket):
    return {'processingConfiguration': {'auditLog': {'schema': 'ocsf', 'format': 'json'}},
            'destinationConfiguration': {'auditLog': {'destination': {'s3Bucket': {'bucketName': bucket, 'prefix': 'okta'}}}}}


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            sdk = team.client('appfabric')
            bundle = sdk.create_app_bundle()['appBundle']['arn']
            refused('ServiceQuotaExceededException', lambda: sdk.create_app_bundle(), 402)
            authorization = sdk.create_app_authorization(appBundleIdentifier=bundle, app='OKTA', authType='apiKey',
                credential=CREDENTIAL, tenant=TENANT)['appAuthorization']
            assert authorization['status'] == 'PendingConnect' and 'credential' not in authorization
            auth_arn = authorization['appAuthorizationArn']
            ingestion = sdk.create_ingestion(appBundleIdentifier=bundle, app='OKTA', tenantId='example.okta.com',
                ingestionType='auditLog')['ingestion']['arn']
            created = sdk.create_ingestion_destination(appBundleIdentifier=bundle, ingestionIdentifier=ingestion,
                **destination('audit-local'))['ingestionDestination']
            assert created['ingestionArn'] == ingestion and 'status' not in created
            dest_arn = created['arn']
            # Without an operator-declared tenant nothing connects and nothing is collected.
            refused('ValidationException', lambda: sdk.connect_app_authorization(
                appBundleIdentifier=bundle, appAuthorizationIdentifier=auth_arn))
            refused('ConflictException', lambda: sdk.start_ingestion(
                appBundleIdentifier=bundle, ingestionIdentifier=ingestion), 409)
            # Dependencies are enforced in order, and refusals change nothing.
            refused('ValidationException', lambda: sdk.delete_ingestion(appBundleIdentifier=bundle, ingestionIdentifier=ingestion))
            refused('ValidationException', lambda: sdk.delete_app_authorization(
                appBundleIdentifier=bundle, appAuthorizationIdentifier=auth_arn))
            refused('ConflictException', lambda: sdk.delete_app_bundle(appBundleIdentifier=bundle), 409)
            team.stop()
            team.start()
            sdk = team.client('appfabric')
            got = sdk.get_ingestion_destination(appBundleIdentifier=bundle, ingestionIdentifier=ingestion,
                ingestionDestinationIdentifier=dest_arn)['ingestionDestination']
            assert got == created, (got, created)
            assert sdk.get_app_authorization(appBundleIdentifier=bundle, appAuthorizationIdentifier=auth_arn)['appAuthorization']['status'] == 'PendingConnect'
            assert sdk.get_ingestion(appBundleIdentifier=bundle, ingestionIdentifier=ingestion)['ingestion']['state'] == 'disabled'
            other = team.client('appfabric', region='ap-northeast-1')
            assert other.list_app_bundles()['appBundleSummaryList'] == []
            refused('ResourceNotFoundException', lambda: other.list_app_authorizations(appBundleIdentifier=bundle))
            moved = sdk.update_ingestion_destination(appBundleIdentifier=bundle, ingestionIdentifier=ingestion,
                ingestionDestinationIdentifier=dest_arn,
                destinationConfiguration={'auditLog': {'destination': {'firehoseStream': {'streamName': 'audit-stream'}}}})['ingestionDestination']
            assert 'firehoseStream' in moved['destinationConfiguration']['auditLog']['destination']
            sdk.delete_ingestion_destination(appBundleIdentifier=bundle, ingestionIdentifier=ingestion, ingestionDestinationIdentifier=dest_arn)
            sdk.delete_ingestion(appBundleIdentifier=bundle, ingestionIdentifier=ingestion)
            sdk.delete_app_authorization(appBundleIdentifier=bundle, appAuthorizationIdentifier=auth_arn)
            sdk.delete_app_bundle(appBundleIdentifier=bundle)
            assert sdk.list_app_bundles()['appBundleSummaryList'] == []
        finally:
            team.stop()
    print('AppFabric authorization and destination lifecycle, ordered deletion, restart and Region isolation passed.')


if __name__ == '__main__':
    main()
