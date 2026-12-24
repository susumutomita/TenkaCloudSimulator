"""Drive AWS Transform MGN inventory imports through the real binary.

boto3 puts an inventory CSV into native S3, imports it with mgn StartImport,
reads the source servers, applications, waves and configurations, checks
row errors, an IAM denial, association rules, a restart and cleanup. No AWS
account, credentials or network.
"""
import sys
import tempfile

from aws_catalog import Team, refused

INVENTORY = (
    'mgn:server:user-provided-id,mgn:server:fqdn-for-action-framework,mgn:server:tag:team,'
    'mgn:app:name,mgn:wave:name,mgn:launch:boot-mode,mgn:replication:bandwidth-throttling,mgn:server:platform\n'
    'web-1,web-1.corp.example,blue,shop,wave one,UEFI,100,\n'
    'web-2,web-2.corp.example,blue,shop,wave one,,,\n'
    'db-1,db-1.corp.example,red,shop,wave one,,,Linux\n'
)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            s3 = team.client('s3')
            mgn = team.client('mgn')
            s3.create_bucket(Bucket='mgn-inventory')
            s3.put_object(Bucket='mgn-inventory', Key='wave1.csv', Body=INVENTORY.encode())

            task = mgn.start_import(clientToken='wave1', s3BucketSource={'s3Bucket': 'mgn-inventory', 's3Key': 'wave1.csv'})['importTask']
            assert task['status'] == 'SUCCEEDED', task
            assert task['summary']['servers']['createdCount'] == 2, task
            replay = mgn.start_import(clientToken='wave1', s3BucketSource={'s3Bucket': 'mgn-inventory', 's3Key': 'wave1.csv'})['importTask']
            assert replay['importID'] == task['importID'], replay
            errors = mgn.list_import_errors(importID=task['importID'])['items']
            assert len(errors) == 1 and errors[0]['errorData']['rowNumber'] == 4, errors
            assert 'mgn:server:platform' in errors[0]['errorData']['rawError'], errors

            servers = mgn.describe_source_servers(filters={})['items']
            assert sorted(s['userProvidedID'] for s in servers) == ['web-1', 'web-2'], servers
            web1 = next(s for s in servers if s['userProvidedID'] == 'web-1')
            assert web1['lifeCycle']['state'] == 'PENDING_INSTALLATION' and web1['tags'] == {'team': 'blue'}, web1
            app = mgn.list_applications()['items'][0]
            wave = mgn.list_waves()['items'][0]
            assert web1['applicationID'] == app['applicationID'] and app['waveID'] == wave['waveID'], (web1, app, wave)
            assert mgn.get_launch_configuration(sourceServerID=web1['sourceServerID'])['bootMode'] == 'UEFI'
            assert mgn.get_replication_configuration(sourceServerID=web1['sourceServerID'])['bandwidthThrottling'] == 100

            # Launching needs disk contents, which only the team operator supplies.
            refused('ConflictException', lambda: mgn.change_server_life_cycle_state(
                sourceServerID=web1['sourceServerID'], lifeCycle={'state': 'READY_FOR_TEST'}), 409)
            refused('ConflictException', lambda: mgn.start_test(sourceServerIDs=[web1['sourceServerID']]), 409)
            refused('UnknownOperationException', lambda: mgn.finalize_cutover(sourceServerID=web1['sourceServerID']), 501)
            refused('ConflictException', lambda: mgn.delete_application(applicationID=app['applicationID']), 409)
            refused('ResourceNotFoundException', lambda: mgn.start_import(
                s3BucketSource={'s3Bucket': 'mgn-inventory', 's3Key': 'missing.csv'}), 404)

            # A participant denied s3:GetObject cannot import, and learns
            # nothing about the object.
            team.control('PUT', '/_simulator/v1/iam/principals/mgn-planner/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': ['mgn:*', 's3:*'], 'Resource': '*'},
                {'Effect': 'Deny', 'Action': 's3:GetObject', 'Resource': 'arn:aws:s3:::mgn-inventory/*'}]})
            limited = team.client('mgn', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'mgn-planner'})['AccessToken'])
            refused('AccessDeniedException', lambda: limited.start_import(
                s3BucketSource={'s3Bucket': 'mgn-inventory', 's3Key': 'wave1.csv'}), 403)
            refused('AccessDeniedException', lambda: limited.start_import(
                s3BucketSource={'s3Bucket': 'mgn-inventory', 's3Key': 'missing.csv'}), 403)

            team.stop()
            team.start()
            mgn = team.client('mgn')
            after = mgn.describe_source_servers(filters={'applicationIDs': [app['applicationID']]})['items']
            assert len(after) == 2, after
            assert len(mgn.list_imports()['items']) == 1

            # Cleanup: disconnect, archive one server and delete everything.
            web2 = next(s for s in after if s['userProvidedID'] == 'web-2')
            assert mgn.disconnect_from_service(sourceServerID=web2['sourceServerID'])['lifeCycle']['state'] == 'DISCONNECTED'
            assert mgn.mark_as_archived(sourceServerID=web2['sourceServerID'])['isArchived'] is True
            for server in after:
                mgn.delete_source_server(sourceServerID=server['sourceServerID'])
            mgn.disassociate_applications(waveID=wave['waveID'], applicationIDs=[app['applicationID']])
            mgn.delete_application(applicationID=app['applicationID'])
            mgn.delete_wave(waveID=wave['waveID'])
            assert mgn.describe_source_servers(filters={})['items'] == []
        finally:
            team.stop()
    print('mgn import e2e passed')


if __name__ == '__main__':
    sys.exit(main())
