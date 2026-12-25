"""Run Slurm jobs of an AWS PCS cluster through its Slurm REST API, against the built simulator.

The pinned boto3 makes the cluster, and the endpoint that GetCluster reports
takes the documented requests: jobs really run in the contained Python. The
script checks the results, the refusals, IAM, a restart during a job, another
team, and that the jobs go with their queue and cluster. Run by hand:

    python -B test/e2e/pcs_slurm_jobs.py   (needs dist/tenkacloud-simulator)
"""
import json
import tempfile
import time
import urllib.error
import urllib.request

from aws_catalog import Team, refused

API, NEWEST = '/slurm/v0.0.44', '/slurm/v0.0.45'
TRUST = json.dumps({'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': 'ec2.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]})


def send(url, token, method='GET', body=None, status=200, headers=None):
    data = None if body is None else json.dumps(body).encode()
    request = urllib.request.Request(url, method=method, data=data, headers={
        **({'X-Simulator-Token': token} if token else {}), **({'Content-Type': 'application/json'} if data else {}), **(headers or {})})
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            code, raw, kind = response.status, response.read(), response.headers['Content-Type']
    except urllib.error.HTTPError as error:
        code, raw, kind = error.code, error.read(), error.headers['Content-Type']
    assert code == status, (method, url, code, raw[:500])
    return json.loads(raw) if kind == 'application/json' else raw.decode()


def job(source, **members):
    return {'job': {'name': 'e2e', 'partition': 'main', 'nodes': 1, 'tasks': 1, 'environment': ['PATH=/usr/local/bin:/usr/bin:/bin'],
                    'script': '#!/usr/bin/env python3\n' + source, **members}}


def active(read):
    deadline = time.monotonic() + 10
    while read()['status'] != 'ACTIVE':
        assert time.monotonic() < deadline, 'the resource stayed CREATING'
        time.sleep(0.2)


def make_cluster(team, name, version='25.11'):
    """Make a cluster with one queue of 1 group of up to 3 nodes."""
    ec2, iam, pcs = (team.client(service) for service in ('ec2', 'iam', 'pcs'))
    vpc = ec2.create_vpc(CidrBlock='10.40.0.0/16')['Vpc']['VpcId']
    subnet = ec2.create_subnet(VpcId=vpc, CidrBlock='10.40.1.0/24', AvailabilityZone='us-east-1a')['Subnet']['SubnetId']
    role = 'AWSPCS-' + name
    iam.create_role(RoleName=role, AssumeRolePolicyDocument=TRUST)
    profile = iam.create_instance_profile(InstanceProfileName=role)['InstanceProfile']['Arn']
    iam.add_role_to_instance_profile(InstanceProfileName=role, RoleName=role)
    fixed = {'size': 'SMALL', 'networking': {'subnetIds': [subnet]}, 'slurmConfiguration': {'slurmRest': {'mode': 'STANDARD'}}}
    refused('ValidationException', lambda: pcs.create_cluster(clusterName=name, scheduler={'type': 'SLURM', 'version': '25.05'}, **fixed), 400)
    cluster = pcs.create_cluster(clusterName=name, scheduler={'type': 'SLURM', 'version': version}, **fixed)['cluster']
    assert 'endpoints' not in cluster, 'an endpoint of a cluster that is CREATING'
    active(lambda: pcs.get_cluster(clusterIdentifier=name)['cluster'])
    group = pcs.create_compute_node_group(
        clusterIdentifier=name, computeNodeGroupName='compute-1', subnetIds=[subnet], customLaunchTemplate={'id': 'lt-0123456789abcdef0', 'version': '1'},
        iamInstanceProfileArn=profile, scalingConfiguration={'minInstanceCount': 0, 'maxInstanceCount': 3}, instanceConfigs=[{'instanceType': 'c6i.large'}])['computeNodeGroup']
    active(lambda: pcs.get_compute_node_group(clusterIdentifier=name, computeNodeGroupIdentifier=group['id'])['computeNodeGroup'])
    pcs.create_queue(clusterIdentifier=name, queueName='main', computeNodeGroupConfigurations=[{'computeNodeGroupId': group['id']}])
    active(lambda: pcs.get_queue(clusterIdentifier=name, queueIdentifier='main')['queue'])
    return pcs.get_cluster(clusterIdentifier=name)['cluster']


def main():
    with tempfile.TemporaryDirectory(prefix='tcsim-pcs-') as directory, tempfile.TemporaryDirectory(prefix='tcsim-pcs-') as elsewhere:
        team, other = Team(directory), Team(elsewhere)
        team.start()
        other.start()
        try:
            cluster = make_cluster(team, 'hpc')
            assert cluster['endpoints'] == [{'type': 'SLURMRESTD', 'privateIpAddress': '127.0.0.1', 'port': str(team.port)}], cluster['endpoints']
            assert not {'authKey', 'jwtAuth'} & set(cluster['slurmConfiguration'])
            second = make_cluster(team, 'later', '26.05')
            assert 'endpoints' not in second, 'one address belongs to one cluster'
            root = f"http://{cluster['endpoints'][0]['privateIpAddress']}:{cluster['endpoints'][0]['port']}{API}"
            bases = {c['id']: f"{team.endpoint}/_pcs/us-east-1/{c['id']}" for c in (cluster, second)}
            base = bases[cluster['id']]

            def submit(body, status=200):
                return send(root + '/job/submit', team.token, 'POST', body, status)

            def error(body, status, number):
                got = submit(body, status)
                assert [e['error_number'] for e in got['errors']] == [number], got

            def view(number, url=root):
                [found] = send(f'{url}/job/{number}', team.token)['jobs']
                return found

            def reach(number, *states):
                deadline = time.monotonic() + 90
                while True:
                    found = view(number)
                    if found['job_state'][0] in states:
                        return found
                    assert time.monotonic() < deadline, found
                    time.sleep(0.2)

            assert send(root + '/ping/', team.token)['pings'][0]['pinged'] == 'UP'
            newest = bases[second['id']] + NEWEST
            ping = send(newest + '/ping', team.token)
            assert ping['pings'][0]['responding'] and 'pinged' not in ping['pings'][0] and ping['meta']['plugin']['data_parser'] == 'data_parser/v0.0.45', ping
            for unserved in (base + NEWEST, base + '/slurm/v0.0.42', bases[second['id']] + '/slurm/v0.0.42'):
                assert send(unserved + '/jobs', team.token, status=404)['errors'][0]['error_number'] == 9006
            [partition] = send(root + '/partitions', team.token)['partitions']
            assert partition['name'] == 'main' and partition['nodes'] == {'configured': 'compute-1-[1-3]', 'total': 3}, partition
            nodes = send(root + '/nodes', team.token)['nodes']
            assert [n['name'] for n in nodes] == ['compute-1-1', 'compute-1-2', 'compute-1-3'] and nodes[0]['state'] == ['IDLE', 'CLOUD', 'POWERED_DOWN'], nodes

            # A script runs with its arguments, all but the first, its environment and Slurm variables.
            source = 'import os, sys\nprint(sys.argv[1:], os.environ["GREETING"], *(os.environ[n] for n in ("SLURM_JOB_ID", "SLURM_JOB_NODELIST", "SLURM_NNODES", "SLURM_NTASKS")))\nprint("problem", file=sys.stderr)\n'
            good = submit(job(source, argv=['job.py', 'a', 'b'], nodes=2, tasks=4, environment=['GREETING=hello'], time_limit=5))['job_id']
            bad = submit(job('import sys\nprint("x" * 70000)\nsys.exit(7)\n', time_limit={'infinite': True}))['job_id']
            assert (good, bad) == (1, 2)
            done = reach(good, 'COMPLETED', 'FAILED')
            assert done['job_state'] == ['COMPLETED'] and done['nodes'] == 'compute-1-[1-2]' and done['exit_code']['return_code']['number'] == 0, done
            assert send(f'{base}/jobs/{good}/output', team.token) == "['a', 'b'] hello 1 compute-1-[1-2] 2 4\nproblem\n"
            failed = reach(bad, 'COMPLETED', 'FAILED')
            assert (failed['job_state'], failed['state_reason'], failed['exit_code']['return_code']['number']) == (['FAILED'], 'NonZeroExitCode', 7), failed
            assert 'only the first 65536 bytes' in failed['state_description'] and not done['state_description'], (failed, done)
            assert send(f'{base}/jobs/{bad}/output', team.token) == 'x' * 65536
            assert failed['time_limit'] == {'set': False, 'infinite': True, 'number': 0} and done['time_limit'] == {'set': True, 'infinite': False, 'number': 5}

            # Refusals change nothing.
            error(job('', script='#!/bin/bash\necho hello\n'), 400, 2036)
            error(job('', script=''), 500, 2009)
            error(job('pass', partition='absent'), 500, 2000)
            error(job('pass', nodes=4), 500, 2014)
            error(job('pass', nodes={'set': True, 'infinite': True}), 400, 9001)
            error(job('pass', environment=[]), 500, 2127)
            error(job('pass', standard_output='/tmp/out'), 400, 9001)
            error({'jobs': []}, 400, 9001)
            error(job('#' * (70 << 10)), 400, 9001)
            assert send(newest + '/job/submit', team.token, 'POST', job('pass', partition='absent'), 422)['errors'][0]['error_number'] == 2000
            assert send(root + '/partition/absent', team.token, status=422)['errors'][0]['error_number'] == 9000
            assert send(newest + '/partition/absent', team.token)['warnings']
            for method, path, status in (('GET', '/diag', 501), ('POST', f'/job/{good}', 501), ('GET', '/job/99', 404), ('GET', '/nothing', 404), ('GET', '/jobs?flags=x', 422)):
                assert send(root + path, team.token, method, {} if method == 'POST' else None, status)['errors'], path
            assert len(send(root + '/jobs', team.token)['jobs']) == 2

            # A bucket may have the name slurm. The console names S3, as it signs nothing.
            s3 = team.client('s3')
            s3.create_bucket(Bucket='slurm')
            s3.put_object(Bucket='slurm', Key='v0.0.44/jobs', Body=b'an object')
            assert send(root + '/jobs', team.token, headers={'X-Simulator-Service': 's3'}) == 'an object'

            # Only the credentials of the simulator, and the IAM action on the cluster.
            for token, status in ((None, 401), ('0' * 64, 401), (other.token, 401)):
                try:
                    send(root + '/jobs', token, status=status)
                except json.JSONDecodeError:
                    pass
            for header in ({'X-SLURM-USER-TOKEN': 'a.b.c'}, {'Authorization': 'Bearer a.b.c'}):
                assert send(root + '/jobs', team.token, status=401, headers=header)['errors'][0]['error_number'] == 9008
            team.control('PUT', '/_simulator/v1/iam/principals/researcher/policy', {'Version': '2012-10-17', 'Statement': [
                {'Effect': 'Allow', 'Action': 'pcs:RegisterComputeNodeGroupInstance', 'Resource': cluster['arn']}]})
            researcher = team.control('POST', '/_simulator/v1/access', {'Principal': 'researcher'})['AccessToken']
            assert len(send(base + API + '/jobs', researcher)['jobs']) == 2
            assert send(bases[second['id']] + API + '/jobs', researcher, status=403)['errors'][0]['error_number'] == 2002
            assert send(bases[second['id']] + API + '/jobs', team.token)['jobs'] == []
            send(f"{other.endpoint}/_pcs/us-east-1/{cluster['id']}{API}/jobs", other.token, status=404)

            # Cancel a running and a waiting job, and run one over the limit.
            slow = submit(job('import time\nwhile True: time.sleep(0.1)\n'))['job_id']
            waiting = submit(job('print("never")'))['job_id']
            reach(slow, 'RUNNING')
            assert send(root + '/node/compute-1-1', team.token)['nodes'][0]['state'] == ['ALLOCATED', 'CLOUD']
            assert (view(waiting)['job_state'], view(waiting)['state_reason']) == (['PENDING'], 'Resources')
            for number in (waiting, slow):
                assert not send(f'{root}/job/{number}', team.token, 'DELETE')['warnings']
                assert view(number)['job_state'] == ['CANCELLED']
            assert send(f'{root}/job/{slow}', team.token, 'DELETE')['warnings']
            over = submit(job('while True: pass\n'))['job_id']
            assert reach(over, 'TIMEOUT', 'FAILED', 'COMPLETED')['job_state'] == ['TIMEOUT']

            # The running job is lost with a stop, and the waiting one runs after it.
            lost = submit(job('import time\ntime.sleep(25)\n'))['job_id']
            kept = submit({**job('print("in job")'), 'script': '#!/usr/bin/env python3\nprint("after the restart")\n'})['job_id']
            reach(lost, 'RUNNING')
            team.stop()
            team.start()
            pcs = team.client('pcs')
            assert reach(lost, 'NODE_FAIL')['state_reason'] == 'NodeDown'
            reach(kept, 'COMPLETED')
            assert send(f'{base}/jobs/{kept}/output', team.token) == 'after the restart\n'

            # Without the REST API there is no endpoint, and the next cluster has the address.
            mode = lambda value: pcs.update_cluster(clusterIdentifier='hpc', slurmConfiguration={'slurmRest': {'mode': value}})['cluster']
            assert 'endpoints' not in mode('NONE')
            send(base + API + '/jobs', team.token, status=404)
            assert pcs.get_cluster(clusterIdentifier='later')['cluster']['endpoints'] == cluster['endpoints'] == mode('STANDARD')['endpoints']

            running = submit(job('import time\ntime.sleep(25)\n'))['job_id']
            reach(running, 'RUNNING')
            pcs.delete_queue(clusterIdentifier='hpc', queueIdentifier='main')
            assert view(running)['job_state'] == ['CANCELLED']
            pcs.delete_compute_node_group(clusterIdentifier='hpc', computeNodeGroupIdentifier='compute-1')
            pcs.delete_cluster(clusterIdentifier='hpc')
            send(base + API + '/jobs', team.token, status=404)
            assert send(root + '/jobs', team.token)['jobs'] == [], 'the jobs of a deleted cluster'
            print('PCS Slurm REST jobs passed')
        finally:
            team.stop()
            other.stop()


if __name__ == '__main__':
    main()
