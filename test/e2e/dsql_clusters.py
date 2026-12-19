"""Aurora DSQL clusters through the real binary and the pinned boto3.

One team process serves a single-Region cluster encrypted with a native KMS
key, a multi-Region pair peered across two simulator Regions with a witness, a
cluster resource policy with versions, a participant bound by its identity
policy, and a restart in the middle. No AWS account, credentials or network.
"""
import json
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team, refused

WAIT = {'Delay': 1, 'MaxAttempts': 15}
MISSING = 'abcdefghijklmnopqrstuvwxyz'


def failure(function):
    try:
        function()
    except ClientError as error:
        return error.response
    raise AssertionError('expected a refusal')


def policy(sid):
    return json.dumps({'Version': '2012-10-17', 'Statement': [{
        'Sid': sid, 'Effect': 'Allow', 'Principal': {'AWS': 'arn:aws:iam::000000000000:role/reader'},
        'Action': 'dsql:DbConnect', 'Resource': '*'}]})


def single_region(team, east, kms):
    key = kms.create_key()['KeyMetadata']
    refused('ValidationException', lambda: east.create_cluster(kmsEncryptionKey='1234abcd-12ab-44cd-96ef-1234567890ab'), 400)
    created = east.create_cluster(kmsEncryptionKey=key['KeyId'], tags={'team': 'a'}, clientToken='single-1')
    cluster = created['identifier']
    assert created['status'] == 'CREATING' and created['deletionProtectionEnabled'] is True, created
    assert created['encryptionDetails'] == {'encryptionType': 'CUSTOMER_MANAGED_KMS_KEY', 'kmsKeyArn': key['Arn'],
                                            'encryptionStatus': 'ENABLED'}, created
    # No SQL endpoint exists, so no hostname is presented.
    assert 'endpoint' not in created and 'endpoint' not in east.get_cluster(identifier=cluster)
    assert east.create_cluster(kmsEncryptionKey=key['KeyId'], tags={'team': 'a'}, clientToken='single-1')['identifier'] == cluster
    refused('ConflictException', lambda: east.create_cluster(clientToken='single-1'), 409)
    east.get_waiter('cluster_active').wait(identifier=cluster, WaiterConfig=WAIT)
    protected = failure(lambda: east.delete_cluster(identifier=cluster))
    assert protected['Error']['Code'] == 'ValidationException' and protected.get('reason') == 'deletionProtectionEnabled', protected
    assert east.get_cluster(identifier=cluster)['status'] == 'ACTIVE'
    assert [c['identifier'] for c in east.list_clusters()['clusters']] == [cluster]
    return cluster


def peering(east, tokyo):
    first = east.create_cluster(deletionProtectionEnabled=False, multiRegionProperties={'witnessRegion': 'us-west-2'})
    assert first['status'] == 'PENDING_SETUP' and first['multiRegionProperties'] == {
        'witnessRegion': 'us-west-2', 'clusters': [first['arn']]}, first
    refused('ValidationException', lambda: tokyo.create_cluster(
        multiRegionProperties={'witnessRegion': 'eu-west-1', 'clusters': [first['arn']]}), 400)
    second = tokyo.create_cluster(deletionProtectionEnabled=False,
                                  multiRegionProperties={'witnessRegion': 'us-west-2', 'clusters': [first['arn']]})
    assert second['status'] == 'PENDING_SETUP', second
    assert east.get_cluster(identifier=first['identifier'])['status'] == 'PENDING_SETUP'
    missing = first['arn'].replace(first['identifier'], MISSING).replace('us-east-1', 'ap-northeast-1')
    absent = failure(lambda: east.update_cluster(identifier=first['identifier'], multiRegionProperties={'clusters': [missing]}))
    assert absent['Error']['Code'] == 'ResourceNotFoundException' and absent.get('resourceId') == missing, absent
    east.update_cluster(identifier=first['identifier'],
                        multiRegionProperties={'witnessRegion': 'us-west-2', 'clusters': [second['arn']]})
    east.get_waiter('cluster_active').wait(identifier=first['identifier'], WaiterConfig=WAIT)
    tokyo.get_waiter('cluster_active').wait(identifier=second['identifier'], WaiterConfig=WAIT)
    for client, own, peer in ((east, first, second), (tokyo, second, first)):
        regions = client.get_cluster(identifier=own['identifier'])['multiRegionProperties']
        assert regions == {'witnessRegion': 'us-west-2', 'clusters': [own['arn'], peer['arn']]}, regions
    refused('ValidationException', lambda: east.update_cluster(
        identifier=first['identifier'], multiRegionProperties={'witnessRegion': 'eu-west-1'}), 400)
    # A cluster of one Region is not visible from the other.
    refused('ResourceNotFoundException', lambda: tokyo.get_cluster(identifier=first['identifier']), 404)
    return first, second


def policies(east, cluster):
    refused('ResourceNotFoundException', lambda: east.get_cluster_policy(identifier=cluster), 404)
    assert east.put_cluster_policy(identifier=cluster, policy=policy('one'))['policyVersion'] == '1'
    assert east.put_cluster_policy(identifier=cluster, policy=policy('two'), expectedPolicyVersion='1')['policyVersion'] == '2'
    refused('ConflictException', lambda: east.put_cluster_policy(
        identifier=cluster, policy=policy('three'), expectedPolicyVersion='1'), 409)
    lock = json.dumps({'Version': '2012-10-17', 'Statement': [{
        'Effect': 'Deny', 'Principal': '*', 'Action': 'dsql:*ClusterPolicy', 'Resource': '*'}]})
    refused('ValidationException', lambda: east.put_cluster_policy(identifier=cluster, policy=lock), 400)
    current = east.get_cluster_policy(identifier=cluster)
    assert current['policy'] == policy('two') and current['policyVersion'] == '2', current


def participant(team, cluster, arn):
    team.control('PUT', '/_simulator/v1/iam/principals/dsql-reader/policy', {'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Action': ['dsql:GetCluster', 'dsql:GetClusterPolicy'], 'Resource': arn},
        {'Effect': 'Deny', 'Action': 'dsql:GetClusterPolicy', 'Resource': arn}]})
    reader = team.client('dsql', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'dsql-reader'})['AccessToken'])
    assert reader.get_cluster(identifier=cluster)['arn'] == arn
    # An explicit deny wins, and an existing cluster answers like a missing one.
    for identifier in (cluster, MISSING):
        refused('AccessDeniedException', lambda: reader.get_cluster_policy(identifier=identifier), 403)
        refused('AccessDeniedException', lambda: reader.delete_cluster(identifier=identifier), 403)
        refused('AccessDeniedException', lambda: reader.update_cluster(identifier=identifier, deletionProtectionEnabled=False), 403)
        refused('AccessDeniedException', lambda: reader.put_cluster_policy(identifier=identifier, policy=policy('x')), 403)
    refused('AccessDeniedException', lambda: reader.get_cluster(identifier=MISSING), 403)
    refused('AccessDeniedException', lambda: reader.create_cluster(), 403)


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            east, tokyo, kms = team.client('dsql'), team.client('dsql', region='ap-northeast-1'), team.client('kms')
            cluster = single_region(team, east, kms)
            arn = east.get_cluster(identifier=cluster)['arn']
            first, second = peering(east, tokyo)
            policies(east, cluster)
            participant(team, cluster, arn)
            assert east.get_cluster(identifier=cluster)['deletionProtectionEnabled'] is True, 'a refused call changed the cluster'
            assert east.delete_cluster(identifier=first['identifier'])['status'] == 'PENDING_DELETE'

            team.stop()
            team.start()
            kept = east.get_cluster(identifier=cluster)
            assert kept['status'] == 'ACTIVE' and kept['tags'] == {'team': 'a'} and kept['deletionProtectionEnabled'] is True, kept
            assert kept['encryptionDetails']['encryptionType'] == 'CUSTOMER_MANAGED_KMS_KEY', kept
            assert east.get_cluster_policy(identifier=cluster)['policyVersion'] == '2'
            assert east.get_cluster(identifier=first['identifier'])['status'] == 'PENDING_DELETE'
            assert tokyo.get_cluster(identifier=second['identifier'])['status'] == 'ACTIVE'

            # The second peer releases both: PENDING_DELETE, then DELETING, then gone.
            assert tokyo.delete_cluster(identifier=second['identifier'])['status'] == 'PENDING_DELETE'
            east.get_waiter('cluster_not_exists').wait(identifier=first['identifier'], WaiterConfig=WAIT)
            tokyo.get_waiter('cluster_not_exists').wait(identifier=second['identifier'], WaiterConfig=WAIT)

            assert east.delete_cluster_policy(identifier=cluster, expectedPolicyVersion='2')['policyVersion'] == '2'
            assert east.put_cluster_policy(identifier=cluster, policy=policy('again'))['policyVersion'] == '3'
            assert east.update_cluster(identifier=cluster, deletionProtectionEnabled=False)['status'] == 'UPDATING'
            east.get_waiter('cluster_active').wait(identifier=cluster, WaiterConfig=WAIT)
            assert east.delete_cluster(identifier=cluster)['status'] == 'DELETING'
            east.get_waiter('cluster_not_exists').wait(identifier=cluster, WaiterConfig=WAIT)
            assert not east.list_clusters()['clusters'] and not tokyo.list_clusters()['clusters']
        finally:
            team.stop()
    print('Aurora DSQL single-Region lifecycle with a native KMS key, two-Region peering and paired deletion, '
          'policy versions, participant denials and restart passed.')


if __name__ == '__main__':
    main()
