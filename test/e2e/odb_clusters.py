"""Drive Oracle Database@AWS networks, Exadata infrastructures and VM clusters with boto3.

Runs against the built simulator with two teams: creates an ODB network and
an Exadata infrastructure, an Exadata VM cluster and an Autonomous VM
cluster, pages through ListCloudVmClusters, checks the documented refusals
(host name reuse, Availability Zone mismatch, deleting resources in use),
restarts the process and cleans up. No AWS account, OCI tenancy or network
is used; the SDK is held to the loopback origin. Nothing is provisioned in
Oracle Cloud Infrastructure: every resource is reported FAILED with a
statusReason that says so.
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team
from aws_catalog_console import expect_record
from scalar_reference import Reference


def refused(call, code, status=400):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return error.response
    raise AssertionError(f'expected {code}')


def vm_input(infra, network, hostname):
    return dict(cloudExadataInfrastructureId=infra, odbNetworkId=network, displayName='vm_' + hostname, hostname=hostname,
                cpuCoreCount=4, giVersion='19.0.0.0', sshPublicKeys=['ssh-ed25519 AAAAexample'])


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            odb = team.client('odb')
            network = odb.create_odb_network(displayName='net', availabilityZoneId='use1-az4', clientSubnetCidr='10.0.0.0/24',
                                             backupSubnetCidr='10.0.1.0/24')
            assert network['status'] == 'FAILED' and 'Oracle Cloud Infrastructure' in network['statusReason'], network
            far = odb.create_odb_network(displayName='far', availabilityZoneId='use1-az6', clientSubnetCidr='10.2.0.0/24')['odbNetworkId']
            infra = odb.create_cloud_exadata_infrastructure(displayName='exa', shape='Exadata.X9M', availabilityZoneId='use1-az4',
                                                            computeCount=2, storageCount=3)['cloudExadataInfrastructureId']
            refused(lambda: odb.create_odb_network(displayName='small', availabilityZoneId='use1-az4', clientSubnetCidr='10.3.0.0/28'),
                    'ValidationException')
            created = [odb.create_cloud_vm_cluster(**vm_input(infra, network['odbNetworkId'], f'db{i}'), clientToken=f'token-{i:04d}')
                       for i in range(3)]
            assert all(c['status'] == 'FAILED' for c in created)
            replay = odb.create_cloud_vm_cluster(**vm_input(infra, network['odbNetworkId'], 'db0'), clientToken='token-0000')
            assert replay['cloudVmClusterId'] == created[0]['cloudVmClusterId']
            refused(lambda: odb.create_cloud_vm_cluster(**vm_input(infra, network['odbNetworkId'], 'DB1')), 'ConflictException')
            refused(lambda: odb.create_cloud_vm_cluster(**vm_input(infra, far, 'db9')), 'ValidationException')
            refused(lambda: odb.create_cloud_vm_cluster(**vm_input(infra, network['odbNetworkId'], 'db9'), scanListenerPortTcp=6200),
                    'ValidationException')
            avm = odb.create_cloud_autonomous_vm_cluster(cloudExadataInfrastructureId=infra, odbNetworkId=network['odbNetworkId'],
                                                         displayName='avm', autonomousDataStorageSizeInTBs=5, cpuCoreCountPerNode=4,
                                                         memoryPerOracleComputeUnitInGBs=2, totalContainerDatabases=2)
            hosts, token = [], None
            while True:
                page = odb.list_cloud_vm_clusters(cloudExadataInfrastructureId=infra, maxResults=2, **({'nextToken': token} if token else {}))
                hosts += [c['hostname'] for c in page['cloudVmClusters']]
                token = page.get('nextToken')
                if not token:
                    break
            assert hosts == ['db0', 'db1', 'db2'], hosts
            vm = odb.get_cloud_vm_cluster(cloudVmClusterId=created[0]['cloudVmClusterId'])['cloudVmCluster']
            assert vm['listenerPort'] == 1521 and vm['status'] == 'FAILED' and 'ocid' not in vm, vm
            refused(lambda: odb.delete_odb_network(odbNetworkId=network['odbNetworkId'], deleteAssociatedResources=True), 'ValidationException')
            refused(lambda: odb.delete_cloud_exadata_infrastructure(cloudExadataInfrastructureId=infra), 'ConflictException')
            refused(lambda: odb.get_db_server(cloudExadataInfrastructureId=infra, dbServerId='dbs_000001'), 'UnknownOperationException', 501)

            # The API reference and the console read the same cluster.
            with Reference(team) as reference:
                seen = reference.target('odb', 'GetCloudVmCluster', {'cloudVmClusterId': vm['cloudVmClusterId']})['cloudVmCluster']
                assert (seen['cloudVmClusterId'], seen['hostname'], seen['status']) == (vm['cloudVmClusterId'], 'db0', 'FAILED'), seen
                with reference.console('Oracle Database@AWS') as page:
                    for cluster in odb.list_cloud_vm_clusters()['cloudVmClusters']:
                        expect_record(page, {'ID': cluster['cloudVmClusterId'], 'Name': cluster['displayName'], 'Exadata infrastructure': infra,
                                             'ODB network': network['odbNetworkId']})

            # The second team has its own process, database and token.
            peer = other.client('odb')
            assert peer.list_cloud_vm_clusters()['cloudVmClusters'] == []
            refused(lambda: peer.get_cloud_vm_cluster(cloudVmClusterId=created[0]['cloudVmClusterId']), 'ResourceNotFoundException')

            team.stop()
            team.start()
            odb = team.client('odb')
            assert len(odb.list_cloud_vm_clusters()['cloudVmClusters']) == 3
            assert odb.get_cloud_autonomous_vm_cluster(cloudAutonomousVmClusterId=avm['cloudAutonomousVmClusterId'])['cloudAutonomousVmCluster']['status'] == 'FAILED'

            for c in created:
                odb.delete_cloud_vm_cluster(cloudVmClusterId=c['cloudVmClusterId'])
            odb.delete_cloud_autonomous_vm_cluster(cloudAutonomousVmClusterId=avm['cloudAutonomousVmClusterId'])
            odb.delete_cloud_exadata_infrastructure(cloudExadataInfrastructureId=infra)
            for n in (network['odbNetworkId'], far):
                odb.delete_odb_network(odbNetworkId=n, deleteAssociatedResources=True)
            assert odb.list_odb_networks()['odbNetworks'] == [] and odb.list_cloud_vm_clusters()['cloudVmClusters'] == []
        finally:
            team.stop()
            other.stop()
    print('ODB networks, Exadata infrastructures, VM clusters, refusals, paging, restart, team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
