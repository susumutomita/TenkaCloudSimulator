"""Run Braket quantum tasks on the local SV1 backend against the built simulator: SDK, local S3, IAM, restart."""
import json
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team

S3 = Config(s3={'addressing_style': 'path'}, request_checksum_calculation='when_required', response_checksum_validation='when_required')
SV1 = 'arn:aws:braket:::device/quantum-simulator/amazon/sv1'
BUCKET = 'amazon-braket-e2e'


def program(source):
    return json.dumps({'braketSchemaHeader': {'name': 'braket.ir.openqasm.program', 'version': '1'}, 'source': source})


BELL = program('OPENQASM 3;\nqubit[2] q;\nbit[2] b;\nh q[0];\ncnot q[0], q[1];\nb = measure q;\n')


def fixture_values(team):
    """Create the result bucket the catalog fixture writes into."""
    team.client('s3', config=S3).create_bucket(Bucket='amazon-braket-fixture')
    return {}


def refused(call, code, status=None):
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response
        if status is not None:
            assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response
        return error
    raise AssertionError('expected ' + code)


def task(braket, **extra):
    args = dict(deviceArn=SV1, shots=200, outputS3Bucket=BUCKET, outputS3KeyPrefix='runs', action=BELL)
    args.update(extra)
    return braket.create_quantum_task(**args)['quantumTaskArn']


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            braket, s3 = team.client('braket'), team.client('s3', config=S3)
            s3.create_bucket(Bucket=BUCKET)
            device = braket.get_device(deviceArn=SV1)
            capabilities = json.loads(device['deviceCapabilities'])
            assert device['deviceName'] == 'SV1' and device['deviceStatus'] == 'ONLINE', device
            assert 'cnot' in capabilities['action']['braket.ir.openqasm.program']['supportedOperations'], capabilities
            assert [d['deviceArn'] for d in braket.search_devices(filters=[])['devices']] == [SV1]

            arn = task(braket, tags={'team': 'a'})
            got = braket.get_quantum_task(quantumTaskArn=arn, additionalAttributeNames=['QueueInfo'])
            assert got['status'] == 'COMPLETED' and got['numSuccessfulShots'] == 200 and got['queueInfo']['position'] == 'None', got
            body = s3.get_object(Bucket=BUCKET, Key=got['outputS3Directory'] + '/results.json')['Body'].read()
            result = json.loads(body)
            assert result['measuredQubits'] == [0, 1] and len(result['measurements']) == 200, result['measuredQubits']
            assert all(a == b for a, b in result['measurements']), 'a Bell pair measured different values'
            assert result['taskMetadata']['id'] == arn and result['taskMetadata']['shots'] == 200

            # Refusals store nothing: an unsupported gate, zero shots, a missing bucket, another device.
            refused(lambda: task(braket, action=program('OPENQASM 3; qubit[2] q; iswap q[0], q[1];')), 'ValidationException', 400)
            refused(lambda: task(braket, shots=0), 'ValidationException', 400)
            refused(lambda: task(braket, outputS3Bucket='amazon-braket-missing'), 'ValidationException', 400)
            refused(lambda: task(braket, deviceArn='arn:aws:braket:us-east-1::device/qpu/ionq/Forte-1'), 'ValidationException', 400)
            refused(lambda: braket.cancel_quantum_task(quantumTaskArn=arn), 'ConflictException', 409)
            refused(lambda: braket.create_job(jobName='j', roleArn='arn:aws:iam::000000000000:role/r', algorithmSpecification={'scriptModeConfig': {'entryPoint': 'a', 's3Uri': 's3://b/a.py'}},
                                              outputDataConfig={'s3Path': 's3://b/out'}, checkpointConfig={'s3Uri': 's3://b/c'}, instanceConfig={'instanceType': 'ml.m5.large', 'volumeSizeInGb': 1},
                                              deviceConfig={'device': SV1}), 'UnknownOperationException', 501)
            keys = [o['Key'] for o in s3.list_objects_v2(Bucket=BUCKET)['Contents']]
            assert keys == [got['outputS3Directory'] + '/results.json'], keys

            # A participant without braket:CreateQuantumTask is refused and nothing is stored.
            team.control('PUT', '/_simulator/v1/iam/principals/braket-reader/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['braket:GetQuantumTask', 'braket:SearchQuantumTasks'], 'Resource': '*'}]})
            reader = team.client('braket', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'braket-reader'})['AccessToken'])
            refused(lambda: task(reader), 'AccessDeniedException', 403)
            assert len(reader.search_quantum_tasks(filters=[])['quantumTasks']) == 1

            second = task(braket)
            team.stop()
            team.start()
            braket = team.client('braket')
            page = braket.search_quantum_tasks(filters=[{'name': 'deviceArn', 'operator': 'EQUAL', 'values': [SV1]}], maxResults=1)
            assert [t['quantumTaskArn'] for t in page['quantumTasks']] == [arn] and page['nextToken'], page
            rest = braket.search_quantum_tasks(filters=[{'name': 'deviceArn', 'operator': 'EQUAL', 'values': [SV1]}], maxResults=1, nextToken=page['nextToken'])
            assert [t['quantumTaskArn'] for t in rest['quantumTasks']] == [second] and 'nextToken' not in rest, rest
            assert braket.list_tags_for_resource(resourceArn=arn)['tags'] == {'team': 'a'}
            west = team.client('braket', region='us-west-2')
            assert west.search_quantum_tasks(filters=[])['quantumTasks'] == []
            refused(lambda: west.get_quantum_task(quantumTaskArn=arn), 'ResourceNotFoundException', 404)
            tokyo = team.client('braket', region='ap-northeast-1')
            assert tokyo.search_devices(filters=[])['devices'] == []
            print('braket quantum task e2e passed')
        finally:
            team.stop()


if __name__ == '__main__':
    main()
