"""Run Kubernetes Pods on Amazon EKS Fargate profiles against the built binary.

Roles sign the token that `aws eks get-token` makes. Their access entries decide
what they can do; a Pod that matches a profile runs in the contained interpreter,
and the state survives a restart.
"""
import base64
import json
import tempfile
import time
import urllib.error
import urllib.request

from aws_catalog import Team, refused
import boto3
from botocore.config import Config
from botocore.signers import RequestSigner

ACCOUNT = 'arn:aws:iam::000000000000:'
POLICY = 'arn:aws:eks::aws:cluster-access-policy/'
PODS = '/api/v1/namespaces/app/pods'


def signed(team, name, credentials=None):
    credentials = credentials or {'AccessKeyId': 'TCSIMOPERATOR', 'SecretAccessKey': team.token}
    return boto3.client(name, endpoint_url=team.endpoint, region_name='us-east-1', config=Config(retries={'max_attempts': 0}),
                        aws_access_key_id=credentials['AccessKeyId'], aws_secret_access_key=credentials['SecretAccessKey'],
                        aws_session_token=credentials.get('SessionToken'))


def session(team, role):
    return signed(team, 'sts').assume_role(RoleArn=ACCOUNT + 'role/' + role, RoleSessionName='drill')['Credentials']


def token(credentials, cluster='c'):
    """The token of `aws eks get-token`, made as the AWS CLI makes it."""
    client = boto3.client('sts', region_name='us-east-1', aws_access_key_id=credentials['AccessKeyId'],
                          aws_secret_access_key=credentials['SecretAccessKey'], aws_session_token=credentials['SessionToken'])
    signer = RequestSigner(client.meta.service_model.service_id, 'us-east-1', 'sts', 'v4', client._request_signer._credentials, client.meta.events)
    url = signer.generate_presigned_url({'method': 'GET', 'url': 'https://sts.us-east-1.amazonaws.com/?Action=GetCallerIdentity&Version=2011-06-15',
                                         'body': {}, 'headers': {'x-k8s-aws-id': cluster}, 'context': {}},
                                        region_name='us-east-1', expires_in=60, operation_name='')
    return 'k8s-aws-v1.' + base64.urlsafe_b64encode(url.encode()).decode().rstrip('=')


class Kube:
    def __init__(self, endpoint, bearer):
        self.endpoint, self.headers = endpoint, {'Authorization': 'Bearer ' + bearer} if bearer else {}

    def __call__(self, method, path, body=None, want=200, headers=None):
        request = urllib.request.Request(self.endpoint + path, method=method, data=None if body is None else json.dumps(body).encode(),
                                         headers={'Content-Type': 'application/json', **self.headers, **(headers or {})})
        try:
            with urllib.request.urlopen(request, timeout=10) as response:
                status, text = response.status, response.read().decode()
        except urllib.error.HTTPError as error:
            status, text = error.code, error.read().decode()
        assert status == want, (method, path, status, text)
        return text if path.partition('?')[0].endswith('/log') and want == 200 else json.loads(text)

    def ended(self, path, phase):
        deadline = time.monotonic() + 60
        while (pod := self('GET', path))['status']['phase'] != phase:
            assert time.monotonic() < deadline and pod['status']['phase'] in ('Pending', 'Running'), pod
            time.sleep(0.25)
        return pod['status']['containerStatuses'][0]['state'].get('terminated')


def pod(name, code, **labels):
    return {'apiVersion': 'v1', 'kind': 'Pod', 'metadata': {'name': name, 'labels': labels}, 'spec': {'restartPolicy': 'Never', 'containers': [
        {'name': 'main', 'image': 'python:3.12', 'command': ['python3', '-c', code], 'env': [{'name': 'WORD', 'value': 'hello'}]}]}}


def settled(read):
    deadline = time.monotonic() + 30
    while read() != 'ACTIVE':
        assert time.monotonic() < deadline
        time.sleep(0.5)


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            iam, eks = signed(team, 'iam'), team.client('eks')
            trust = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'AWS': 'arn:aws:iam::999999999999:root'}, 'Action': 'sts:AssumeRole'}]})
            for role in ('admin', 'viewer', 'stranger'):
                iam.create_role(RoleName=role, AssumeRolePolicyDocument=trust)
            eks.create_cluster(name='c', version='1.36', roleArn=ACCOUNT + 'role/cluster', resourcesVpcConfig={'subnetIds': ['subnet-a', 'subnet-b']},
                               accessConfig={'authenticationMode': 'API', 'bootstrapClusterCreatorAdminPermissions': False})
            settled(lambda: eks.describe_cluster(name='c')['cluster']['status'])
            cluster = eks.describe_cluster(name='c')['cluster']
            assert cluster['endpoint'] == team.endpoint + '/_eks/us-east-1/c' and 'certificateAuthority' not in cluster, cluster
            for role, policy, scope in (('admin', 'AmazonEKSClusterAdminPolicy', {'type': 'cluster'}), ('viewer', 'AmazonEKSViewPolicy', {'type': 'namespace', 'namespaces': ['app']})):
                eks.create_access_entry(clusterName='c', principalArn=ACCOUNT + 'role/' + role)
                eks.associate_access_policy(clusterName='c', principalArn=ACCOUNT + 'role/' + role, policyArn=POLICY + policy, accessScope=scope)
            profile = {'clusterName': 'c', 'fargateProfileName': 'apps', 'podExecutionRoleArn': ACCOUNT + 'role/pods', 'selectors': [{'namespace': 'app', 'labels': {'on': 'fargate'}}]}
            team.control('PUT', '/_simulator/v1/iam/principals/learner/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'eks:*', 'Resource': '*'}, {'Effect': 'Deny', 'Action': 'eks:DeleteFargateProfile', 'Resource': '*'}]})
            learner = team.client('eks', team.control('POST', '/_simulator/v1/access', {'Principal': 'learner'})['AccessToken'])
            refused('AccessDeniedException', lambda: learner.create_fargate_profile(**profile), 403)  # no iam:PassRole
            eks.create_fargate_profile(**profile)
            settled(lambda: eks.describe_fargate_profile(clusterName='c', fargateProfileName='apps')['fargateProfile']['status'])
            refused('AccessDeniedException', lambda: learner.delete_fargate_profile(clusterName='c', fargateProfileName='apps'), 403)

            endpoint = cluster['endpoint']
            credentials = {role: session(team, role) for role in ('admin', 'viewer', 'stranger')}
            admin, viewer = (Kube(endpoint, token(credentials[role])) for role in ('admin', 'viewer'))
            for bearer, headers in ((None, None), (None, {'X-Simulator-Token': team.token}), (team.token, None), (token(credentials['stranger']), None), (token(credentials['admin'], 'd'), None)):
                Kube(endpoint, bearer)('GET', PODS, want=401, headers=headers)
            assert [group['name'] for group in admin('GET', '/apis')['groups']] == [] and admin('GET', '/api')['versions'] == ['v1']
            admin('POST', '/api/v1/namespaces', {'metadata': {'name': 'app'}}, 201)
            assert admin('POST', PODS, pod('waits', 'print(1)'), 201)['status']['conditions'][0]['reason'] == 'Unschedulable'
            admin('POST', PODS, pod('works', 'import os; print(os.environ["WORD"]); print("done")', on='fargate'), 201)
            admin('POST', PODS, pod('fails', 'raise SystemExit(7)', on='fargate'), 201)
            assert (end := admin.ended(PODS + '/works', 'Succeeded'))['exitCode'] == 0 and end['reason'] == 'Completed', end
            assert (end := admin.ended(PODS + '/fails', 'Failed'))['exitCode'] == 7 and end['reason'] == 'Error', end
            assert viewer('GET', PODS + '/works/log') == 'hello\ndone\n' and viewer('GET', PODS + '/works/log?tailLines=1') == 'done\n'
            viewer('POST', PODS, pod('denied', 'print(1)'), 403)
            viewer('GET', '/api/v1/pods', want=403)
            mounted = pod('mounted', 'print(1)', on='fargate')
            mounted['spec']['volumes'] = [{'name': 'v', 'emptyDir': {}}]
            assert 'spec.volumes' in admin('POST', PODS, mounted, 422)['message']
            assert [p['metadata']['name'] for p in admin('GET', PODS + '?labelSelector=on%3Dfargate')['items']] == ['works', 'fails']

            admin('POST', PODS, pod('spins', 'while True: pass', on='fargate'), 201)
            deadline = time.monotonic() + 30
            while admin('GET', PODS + '/spins')['status']['phase'] != 'Running':
                assert time.monotonic() < deadline
                time.sleep(0.1)
            team.stop()
            team.start()
            admin('GET', PODS, want=401)  # temporary credentials end with the process
            admin = Kube(endpoint, token(session(team, 'admin')))
            assert (end := admin.ended(PODS + '/spins', 'Failed'))['exitCode'] == 137, end
            assert admin('GET', PODS + '/works/log') == 'hello\ndone\n'
            Kube(other.endpoint + '/_eks/us-east-1/c', token(session(team, 'admin')))('GET', PODS, want=401)

            admin('POST', PODS, pod('gone', 'while True: pass', on='fargate'), 201)
            admin('DELETE', PODS + '/gone')
            admin('GET', PODS + '/gone', want=404)
            admin('DELETE', '/api/v1/namespaces/app')
            assert admin('GET', '/api/v1/pods')['items'] == []
            eks = team.client('eks')
            refused('ResourceInUseException', lambda: eks.delete_cluster(name='c'), 409)
            eks.delete_fargate_profile(clusterName='c', fargateProfileName='apps')
            while eks.list_fargate_profiles(clusterName='c')['fargateProfileNames']:
                time.sleep(0.5)
            eks.delete_cluster(name='c')
            admin('GET', '/version', want=401)
        finally:
            for running in (team, other):
                if running.process:
                    running.stop()
    print('EKS Fargate profiles, tokens, access policies, Pods with their logs and exit codes, restart, team isolation and deletion passed.')


if __name__ == '__main__':
    main()
