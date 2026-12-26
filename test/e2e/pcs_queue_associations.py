"""PCS control-plane lifecycle, including queue associations, through stock boto3 against the built binary.

Native EC2 and IAM resources are created through their own SDK clients, PCS
validates its references against them, statuses follow the engine clock, and
the state survives a restart of the process. No job is exercised
(pcs_slurm_jobs.py does that), and no cloud call is made. Not run by test/e2e/check.py or
CI; run it by hand with dist/tenkacloud-simulator built from the same source.
"""
import contextlib
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit
import urllib.request

import boto3
from botocore.config import Config
from botocore.exceptions import ClientError

BINARY = Path(os.environ.get('SIMULATOR_BINARY', 'dist/tenkacloud-simulator')).resolve(strict=True)
TRUST = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'ec2.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]})


@contextlib.contextmanager
def instance(directory, port=None):
    directory = Path(directory)
    directory.mkdir(exist_ok=True)
    if port is None:
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            port = listener.getsockname()[1]
    endpoint = f'http://127.0.0.1:{port}'
    token_file = directory / 'fixture-token'
    process = subprocess.Popen([str(BINARY), '--listen', f'127.0.0.1:{port}', '--state', str(directory / 'state.db'),
                                '--token-file', str(token_file)], cwd=directory, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        for _ in range(300):
            assert process.poll() is None, 'CLI exited before readiness'
            if token_file.exists():
                token = token_file.read_text().strip()
                try:
                    with urllib.request.urlopen(urllib.request.Request(endpoint + '/_simulator/health', headers={'X-Simulator-Token': token}), timeout=1):
                        break
                except OSError:
                    pass
            time.sleep(0.05)
        else:
            raise AssertionError('CLI readiness deadline')
        yield endpoint, token, port
    finally:
        if process.poll() is None:
            process.send_signal(signal.SIGTERM)
        try:
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=5)
            raise AssertionError('CLI required forced cleanup')
        assert process.returncode == 0, 'CLI shutdown failed'


def client(name, endpoint, token, region='us-east-1'):
    c = boto3.client(name, endpoint_url=endpoint, region_name=region, aws_access_key_id='TCSIMPCSLOCAL', aws_secret_access_key='fixture-local-only',
                     config=Config(retries={'max_attempts': 0}, connect_timeout=2, read_timeout=10))
    c.meta.events.register(f'before-sign.{name}', lambda request, **kwargs: request.headers.add_header('X-Simulator-Token', token))

    def local_only(request, **kwargs):
        assert urlsplit(request.url).netloc == urlsplit(endpoint).netloc
    c.meta.events.register(f'before-send.{name}', local_only)
    return c


def refused(code, call, status=None):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        if status is not None:
            assert error.response['ResponseMetadata']['HTTPStatusCode'] == status
        return error.response
    raise AssertionError('required refusal %s missing' % code)


def main():
    with tempfile.TemporaryDirectory() as scratch:
        state = Path(scratch) / 'team'
        with instance(state) as (endpoint, token, port):
            ec2, iam, pcs = (client(n, endpoint, token) for n in ('ec2', 'iam', 'pcs'))
            vpc = ec2.create_vpc(CidrBlock='10.40.0.0/16')['Vpc']['VpcId']
            subnet = ec2.create_subnet(VpcId=vpc, CidrBlock='10.40.1.0/24', AvailabilityZone='us-east-1a')['Subnet']['SubnetId']
            other_vpc = ec2.create_vpc(CidrBlock='10.41.0.0/16')['Vpc']['VpcId']
            other_subnet = ec2.create_subnet(VpcId=other_vpc, CidrBlock='10.41.1.0/24', AvailabilityZone='us-east-1a')['Subnet']['SubnetId']
            group = ec2.create_security_group(GroupName='pcs-sg', Description='pcs', VpcId=vpc)['GroupId']
            iam.create_role(RoleName='AWSPCS-compute', AssumeRolePolicyDocument=TRUST)
            profile = iam.create_instance_profile(InstanceProfileName='pcs-profile')['InstanceProfile']['Arn']
            iam.add_role_to_instance_profile(InstanceProfileName='pcs-profile', RoleName='AWSPCS-compute')
            iam.create_role(RoleName='plain-role', AssumeRolePolicyDocument=TRUST)
            iam.create_instance_profile(InstanceProfileName='plain-profile')
            iam.add_role_to_instance_profile(InstanceProfileName='plain-profile', RoleName='plain-role')

            scheduler = {'type': 'SLURM', 'version': '25.11'}
            refused('ValidationException', lambda: pcs.create_cluster(clusterName='hpc', scheduler=scheduler, size='SMALL', networking={'subnetIds': ['subnet-nothere']}), 400)
            refused('ValidationException', lambda: pcs.create_cluster(clusterName='hpc', scheduler=scheduler, size='SMALL',
                                                                     networking={'subnetIds': [subnet], 'securityGroupIds': ['sg-nothere']}), 400)
            refused('ValidationException', lambda: pcs.create_cluster(clusterName='hpc', scheduler=scheduler, size='SMALL', networking={'subnetIds': [subnet]},
                                                                     slurmConfiguration={'accounting': {'mode': 'STANDARD'}}), 400)
            assert pcs.list_clusters()['clusters'] == []
            created = pcs.create_cluster(clusterName='hpc', scheduler=scheduler, size='SMALL', networking={'subnetIds': [subnet], 'securityGroupIds': [group]},
                                         slurmConfiguration={'scaleDownIdleTimeInSeconds': 300, 'slurmCustomSettings': [{'parameterName': 'Prolog', 'parameterValue': '/x'}]})['cluster']
            cluster = created['id']
            assert created['status'] == 'CREATING' and not created.get('endpoints') and 'authKey' not in created['slurmConfiguration']
            refused('ServiceQuotaExceededException', lambda: pcs.create_cluster(clusterName='second', scheduler=scheduler, size='SMALL', networking={'subnetIds': [subnet]}), 400)
            refused('ConflictException', lambda: pcs.create_compute_node_group(
                clusterIdentifier=cluster, computeNodeGroupName='early', subnetIds=[subnet], customLaunchTemplate={'id': 'lt-0123456789abcdef0', 'version': '1'},
                iamInstanceProfileArn=profile, scalingConfiguration={'minInstanceCount': 0, 'maxInstanceCount': 4}, instanceConfigs=[{'instanceType': 'c6i.large'}]), 400)
            time.sleep(2.5)
            assert pcs.get_cluster(clusterIdentifier=cluster)['cluster']['status'] == 'ACTIVE'

            def make_group(name, **overrides):
                args = dict(clusterIdentifier=cluster, computeNodeGroupName=name, subnetIds=[subnet], customLaunchTemplate={'id': 'lt-0123456789abcdef0', 'version': '1'},
                            iamInstanceProfileArn=profile, scalingConfiguration={'minInstanceCount': 0, 'maxInstanceCount': 20}, instanceConfigs=[{'instanceType': 'c6i.large'}])
                args.update(overrides)
                return pcs.create_compute_node_group(**args)['computeNodeGroup']
            refused('ValidationException', lambda: make_group('bad-subnet', subnetIds=[other_subnet]), 400)
            refused('ValidationException', lambda: make_group('bad-profile', iamInstanceProfileArn='arn:aws:iam::000000000000:instance-profile/plain-profile'), 400)
            refused('ValidationException', lambda: make_group('bad-min', scalingConfiguration={'minInstanceCount': 1, 'maxInstanceCount': 2}), 400)
            node_group = make_group('nodes')
            assert node_group['status'] == 'CREATING'
            refused('ServiceQuotaExceededException', lambda: make_group('too-big', scalingConfiguration={'minInstanceCount': 0, 'maxInstanceCount': 13}), 400)
            refused('ConflictException', lambda: pcs.update_compute_node_group(clusterIdentifier=cluster, computeNodeGroupIdentifier='nodes', amiId='ami-0123'), 400)
            time.sleep(2.5)
            queue = pcs.create_queue(clusterIdentifier=cluster, queueName='main', computeNodeGroupConfigurations=[{'computeNodeGroupId': node_group['id']}])['queue']
            # A refusal while the queue settles must leave the token available.
            retry = dict(clusterIdentifier=cluster, clientToken='pcs-update-1', slurmConfiguration={'scaleDownIdleTimeInSeconds': 60})
            refused('ConflictException', lambda: pcs.update_cluster(**dict(retry, slurmConfiguration={'scaleDownIdleTimeInSeconds': 30})), 400)
            time.sleep(2.5)
            updated = pcs.update_cluster(**retry)['cluster']
            # The same client token belongs to a separate request for each operation.
            resize = dict(clusterIdentifier=cluster, clientToken='pcs-update-1', computeNodeGroupIdentifier='nodes',
                          scalingConfiguration={'minInstanceCount': 0, 'maxInstanceCount': 12})
            detach = dict(clusterIdentifier=cluster, clientToken='pcs-update-1', queueIdentifier='main', computeNodeGroupConfigurations=[])
            resized = pcs.update_compute_node_group(**resize)['computeNodeGroup']
            detached = pcs.update_queue(**detach)['queue']
            assert resized['scalingConfiguration']['maxInstanceCount'] == 12
            assert not detached.get('computeNodeGroupConfigurations')
            assert updated['slurmConfiguration']['scaleDownIdleTimeInSeconds'] == 60
            assert updated['slurmConfiguration']['slurmCustomSettings'] == [{'parameterName': 'Prolog', 'parameterValue': '/x'}]
            refused('ConflictException', lambda: pcs.delete_cluster(clusterIdentifier=cluster), 400)
            refused('UnknownOperationException', lambda: pcs.register_compute_node_group_instance(clusterIdentifier=cluster, bootstrapId='x'), 501)
            assert [g['status'] for g in pcs.list_compute_node_groups(clusterIdentifier=cluster)['computeNodeGroups']] == ['ACTIVE']

        # The same state after a restart.
        with instance(state) as (endpoint, token, port):
            pcs = client('pcs', endpoint, token)
            got = pcs.get_cluster(clusterIdentifier=cluster)['cluster']
            assert got['status'] == 'ACTIVE' and got['slurmConfiguration']['scaleDownIdleTimeInSeconds'] == 60
            assert pcs.get_queue(clusterIdentifier=cluster, queueIdentifier='main')['queue']['status'] == 'ACTIVE'
            assert pcs.update_compute_node_group(**resize)['computeNodeGroup'] == resized
            assert pcs.update_queue(**detach)['queue'] == detached
            later = pcs.update_cluster(clusterIdentifier=cluster, slurmConfiguration={'scaleDownIdleTimeInSeconds': 120})['cluster']
            assert later['slurmConfiguration']['scaleDownIdleTimeInSeconds'] == 120
            assert pcs.update_cluster(**retry)['cluster'] == later
            refused('ConflictException', lambda: pcs.update_cluster(**dict(retry, slurmConfiguration={'scaleDownIdleTimeInSeconds': 30})), 400)
            refused('ConflictException', lambda: pcs.update_cluster(**dict(retry, clusterIdentifier='hpc')), 400)
            assert pcs.get_cluster(clusterIdentifier=cluster)['cluster'] == later
            pcs.delete_queue(clusterIdentifier=cluster, queueIdentifier=queue['id'])
            replacement = pcs.create_queue(clusterIdentifier=cluster, queueName='main',
                                           computeNodeGroupConfigurations=[{'computeNodeGroupId': node_group['id']}])['queue']
            assert replacement['id'] != queue['id']
            time.sleep(2.5)
            refused('ConflictException', lambda: pcs.update_queue(**detach), 400)
            assert pcs.get_queue(clusterIdentifier=cluster, queueIdentifier='main')['queue']['computeNodeGroupConfigurations'] == replacement['computeNodeGroupConfigurations']
            pcs.delete_queue(clusterIdentifier=cluster, queueIdentifier=replacement['id'])
            pcs.delete_compute_node_group(clusterIdentifier=cluster, computeNodeGroupIdentifier=node_group['id'])
            pcs.delete_cluster(clusterIdentifier=cluster)
            assert pcs.list_clusters()['clusters'] == []
    print('PCS lifecycle OK')


if __name__ == '__main__':
    sys.exit(main())
