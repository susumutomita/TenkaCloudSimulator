"""Drive the Amazon MemoryDB control-plane workflow through the real binary with boto3.

Users, an ACL, a subnet group, a parameter group and a cluster are created,
the clock-evaluated lifecycle is awaited, the cluster is scaled, the state is
read back after a restart, the paginated Describe operations are walked, and
everything is deleted again. No AWS account, credentials or network is used.
No CI step runs this script; it is run by hand.
"""
import tempfile
import time

from aws_catalog import Team, refused


def wait(read, path, value, limit=15):
    expires = time.monotonic() + limit
    while True:
        current = read()
        if current == value:
            return
        assert time.monotonic() < expires, (path, current)
        time.sleep(0.25)


def walk(client, operation, member):
    items, args = [], {'MaxResults': 1}
    while True:
        page = getattr(client, operation)(**args)
        items += [item['Name'] for item in page[member]]
        if 'NextToken' not in page:
            return items
        args = {'MaxResults': 1, 'NextToken': page['NextToken']}


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            db = team.client('memorydb')
            for name in ('app', 'ops'):
                db.create_user(UserName=name, AccessString='on ~' + name + ':* +@all', AuthenticationMode={'Type': 'iam'})
            db.create_subnet_group(SubnetGroupName='net', SubnetIds=['subnet-0a1b2c3d', 'subnet-4e5f6a7b'])
            db.create_parameter_group(ParameterGroupName='params', Family='memorydb_valkey7')
            acl = db.create_acl(ACLName='team', UserNames=['app'])['ACL']
            assert acl['Status'] == 'creating' and acl['UserNames'] == ['app'], acl
            refused('InvalidACLStateFault', lambda: db.create_cluster(ClusterName='orders', NodeType='db.t4g.small', ACLName='team'))
            wait(lambda: db.describe_acls(ACLName='team')['ACLs'][0]['Status'], 'ACL', 'active')
            cluster = db.create_cluster(ClusterName='Orders', NodeType='db.r7g.large', ACLName='team', SubnetGroupName='net',
                ParameterGroupName='params', NumShards=2, NumReplicasPerShard=1, MaintenanceWindow='sun:23:00-mon:01:30',
                Tags=[{'Key': 'team', 'Value': 'a'}])['Cluster']
            assert cluster['Name'] == 'orders' and cluster['Status'] == 'creating' and cluster['Engine'] == 'valkey', cluster
            assert 'ClusterEndpoint' not in cluster and 'Shards' not in cluster, cluster
            refused('InvalidClusterStateFault', lambda: db.update_cluster(ClusterName='orders', Description='early'))
            wait(lambda: db.describe_clusters(ClusterName='orders')['Clusters'][0]['Status'], 'cluster', 'available')
            refused('InvalidParameterValueException', lambda: db.describe_clusters(ShowShardDetails=True))
            refused('NodeQuotaForClusterExceededFault', lambda: db.update_cluster(ClusterName='orders', ShardConfiguration={'ShardCount': 46}))
            updated = db.update_cluster(ClusterName='orders', ReplicaConfiguration={'ReplicaCount': 2}, ShardConfiguration={'ShardCount': 3})['Cluster']
            assert updated['Status'] == 'updating' and updated['NumberOfShards'] == 3, updated
            db.update_acl(ACLName='team', UserNamesToAdd=['ops'])
            wait(lambda: db.describe_clusters(ClusterName='orders')['Clusters'][0]['Status'], 'cluster', 'available')
            wait(lambda: db.describe_acls(ACLName='team')['ACLs'][0]['Status'], 'ACL', 'active')
            refused('SubnetGroupInUseFault', lambda: db.delete_subnet_group(SubnetGroupName='net'))
            refused('InvalidACLStateFault', lambda: db.delete_acl(ACLName='team'))
            refused('UnknownOperationException', lambda: db.create_snapshot(ClusterName='orders', SnapshotName='s'), 501)

            team.stop()
            team.start()
            db = team.client('memorydb')
            [after] = db.describe_clusters(ClusterName='orders')['Clusters']
            assert after['Status'] == 'available' and after['NumberOfShards'] == 3 and after['ACLName'] == 'team', after
            assert db.describe_users(UserName='ops')['Users'][0]['ACLNames'] == ['team']
            assert db.describe_acls(ACLName='team')['ACLs'][0]['Clusters'] == ['orders']
            assert db.list_tags(ResourceArn=after['ARN'])['TagList'] == [{'Key': 'team', 'Value': 'a'}]
            assert walk(db, 'describe_acls', 'ACLs') == ['open-access', 'team']
            assert walk(db, 'describe_users', 'Users') == ['default', 'app', 'ops']
            assert walk(db, 'describe_clusters', 'Clusters') == ['orders']

            assert db.delete_cluster(ClusterName='orders')['Cluster']['Status'] == 'deleting'
            refused('ClusterNotFoundFault', lambda: db.describe_clusters(ClusterName='orders'))
            db.delete_user(UserName='ops')
            assert db.describe_acls(ACLName='team')['ACLs'][0]['UserNames'] == ['app']
            db.delete_acl(ACLName='team')
            assert db.describe_users(UserName='app')['Users'][0]['ACLNames'] == []
            db.delete_user(UserName='app')
            db.delete_subnet_group(SubnetGroupName='net')
            db.delete_parameter_group(ParameterGroupName='params')
            assert [a['Name'] for a in db.describe_acls()['ACLs']] == ['open-access']
            assert [u['Name'] for u in db.describe_users()['Users']] == ['default']
        finally:
            if team.process is not None:
                team.stop()
    print('MemoryDB users, ACL, groups and cluster lifecycle, scaling, refusals, restart, pagination and cleanup passed.')


if __name__ == '__main__':
    main()
