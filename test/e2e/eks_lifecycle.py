"""Drive the Amazon EKS cluster, node group and access entry workflow against the built binary.

boto3 creates an API-mode cluster, waits for it on the simulator clock, adds a
managed node group and an access entry with a namespace-scoped access policy,
restarts the process, reads everything back, checks Region and team isolation
and deletes it all again. Run by hand: no CI step runs this script.
"""
import tempfile
import time

from botocore.exceptions import ClientError
from aws_catalog import Team

ROLE = 'arn:aws:iam::000000000000:role/e2e-eks'
NODE_ROLE = 'arn:aws:iam::000000000000:role/e2e-nodes'
ADMIN = 'arn:aws:iam::000000000000:role/e2e-admin'
VIEW = 'arn:aws:eks::aws:cluster-access-policy/AmazonEKSViewPolicy'


def until(read, check, what, seconds=30):
    deadline = time.monotonic() + seconds
    while True:
        value = read()
        if check(value):
            return value
        assert time.monotonic() < deadline, what + ' did not settle'
        time.sleep(0.5)


def refused(code, status, function):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return
    raise AssertionError('expected ' + code)


def main():
    with tempfile.TemporaryDirectory() as first_dir, tempfile.TemporaryDirectory() as second_dir:
        team, other = Team(first_dir), Team(second_dir)
        team.start()
        other.start()
        try:
            eks = team.client('eks')
            created = eks.create_cluster(name='e2e', version='1.36', roleArn=ROLE,
                resourcesVpcConfig={'subnetIds': ['subnet-e2e-a', 'subnet-e2e-b']},
                accessConfig={'authenticationMode': 'API', 'bootstrapClusterCreatorAdminPermissions': False},
                tags={'suite': 'e2e'}, clientRequestToken='e2e-create')['cluster']
            assert created['status'] == 'CREATING' and 'endpoint' not in created
            replay = eks.create_cluster(name='e2e', version='1.36', roleArn=ROLE,
                resourcesVpcConfig={'subnetIds': ['subnet-e2e-a', 'subnet-e2e-b']},
                accessConfig={'authenticationMode': 'API', 'bootstrapClusterCreatorAdminPermissions': False},
                tags={'suite': 'e2e'}, clientRequestToken='e2e-create')['cluster']
            assert replay['arn'] == created['arn'] and replay['createdAt'] == created['createdAt']
            refused('InvalidRequestException', 400, lambda: eks.create_nodegroup(clusterName='e2e', nodegroupName='early',
                subnets=['subnet-e2e-a'], nodeRole=NODE_ROLE, scalingConfig={'minSize': 1, 'maxSize': 2, 'desiredSize': 1}))
            until(lambda: eks.describe_cluster(name='e2e')['cluster']['status'], lambda s: s == 'ACTIVE', 'cluster creation')
            eks.create_nodegroup(clusterName='e2e', nodegroupName='workers', subnets=['subnet-e2e-a'], nodeRole=NODE_ROLE,
                scalingConfig={'minSize': 1, 'maxSize': 4, 'desiredSize': 2}, taints=[{'key': 'dedicated', 'value': 'web', 'effect': 'NO_SCHEDULE'}])
            until(lambda: eks.describe_nodegroup(clusterName='e2e', nodegroupName='workers')['nodegroup']['status'],
                  lambda s: s == 'ACTIVE', 'node group creation')
            refused('ResourceInUseException', 409, lambda: eks.delete_cluster(name='e2e'))
            entry = eks.create_access_entry(clusterName='e2e', principalArn=ADMIN, kubernetesGroups=['viewers'])['accessEntry']
            assert entry['type'] == 'STANDARD' and entry['username'] == 'arn:aws:sts::000000000000:assumed-role/e2e-admin/{{SessionName}}'
            refused('InvalidParameterException', 400, lambda: eks.update_access_entry(clusterName='e2e', principalArn=ADMIN, username='system:admin'))
            eks.associate_access_policy(clusterName='e2e', principalArn=ADMIN, policyArn=VIEW,
                accessScope={'type': 'namespace', 'namespaces': ['dev-*']})
            policies = [p['name'] for page in eks.get_paginator('list_access_policies').paginate(PaginationConfig={'PageSize': 7}) for p in page['accessPolicies']]
            assert len(policies) == 25 and policies[1] == 'AmazonEKSClusterAdminPolicy', policies

            team.stop()
            team.start()
            eks = team.client('eks')
            cluster = eks.describe_cluster(name='e2e')['cluster']
            assert cluster['status'] == 'ACTIVE' and cluster['tags'] == {'suite': 'e2e'} and cluster['accessConfig']['authenticationMode'] == 'API'
            assert eks.list_nodegroups(clusterName='e2e')['nodegroups'] == ['workers']
            [association] = eks.list_associated_access_policies(clusterName='e2e', principalArn=ADMIN)['associatedAccessPolicies']
            assert association['policyArn'] == VIEW and association['accessScope'] == {'type': 'namespace', 'namespaces': ['dev-*']}
            assert eks.list_access_entries(clusterName='e2e', associatedPolicyArn=VIEW)['accessEntries'] == [ADMIN]

            assert team.client('eks', region='ap-northeast-1').list_clusters()['clusters'] == []
            assert other.client('eks').list_clusters()['clusters'] == []
            refused('ResourceNotFoundException', 404, lambda: other.client('eks').describe_cluster(name='e2e'))

            eks.delete_access_entry(clusterName='e2e', principalArn=ADMIN)
            assert eks.delete_nodegroup(clusterName='e2e', nodegroupName='workers')['nodegroup']['status'] == 'DELETING'
            until(lambda: eks.list_nodegroups(clusterName='e2e')['nodegroups'], lambda n: n == [], 'node group deletion')
            assert eks.delete_cluster(name='e2e')['cluster']['status'] == 'DELETING'
            until(lambda: eks.list_clusters()['clusters'], lambda c: c == [], 'cluster deletion')
            refused('ResourceNotFoundException', 404, lambda: eks.describe_cluster(name='e2e'))
        finally:
            if team.process:
                team.stop()
            other.stop()
    print('EKS cluster, node group and access entry lifecycle, token replay, restart, Region and team isolation and cleanup passed.')


if __name__ == '__main__':
    main()
