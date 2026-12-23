"""Drive an AWS FIS experiment with boto3 against the built simulator.

The experiment throttles a local Kinesis data stream. The script checks the
fault on the Kinesis data plane, a restart in the middle of the experiment,
StopExperiment, a target preview, a failed target resolution, an identity
without permission and a second team. The
service-scripts job of a manual CI run starts it.
"""
import tempfile

from botocore.exceptions import ClientError

from aws_catalog import Team
from aws_catalog_console import expect_record
from scalar_reference import Reference

ROLE = 'arn:aws:iam::000000000000:role/fis-e2e'
STREAM = 'fis-e2e-orders'
ARN = 'arn:aws:kinesis:us-east-1:000000000000:stream/' + STREAM


def refused(code, status, call, **kwargs):
    try:
        call(**kwargs)
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == status, error.response['ResponseMetadata']
        return
    raise AssertionError(f'{call.__name__} succeeded, expected {code}')


def template(fis, arns, minutes):
    return fis.create_experiment_template(
        description='Throttle orders', roleArn=ROLE, stopConditions=[{'source': 'none'}],
        targets={'orders': {'resourceType': 'aws:kinesis:stream', 'resourceArns': arns, 'selectionMode': 'ALL'}},
        actions={'throttle': {'actionId': 'aws:kinesis:stream-provisioned-throughput-exception',
                              'parameters': {'duration': f'PT{minutes}M', 'percentage': '100'},
                              'targets': {'KinesisStreams': 'orders'}},
                 'settle': {'actionId': 'aws:fis:wait', 'parameters': {'duration': 'PT1M'}, 'startAfter': ['throttle']}},
    )['experimentTemplate']['id']


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            fis, kinesis = team.client('fis'), team.client('kinesis')
            kinesis.create_stream(StreamName=STREAM, ShardCount=1)
            record = {'StreamName': STREAM, 'PartitionKey': 'k', 'Data': b'order'}
            kinesis.put_record(**record)
            iterator = kinesis.get_shard_iterator(StreamName=STREAM, ShardId='shardId-000000000000',
                                                  ShardIteratorType='TRIM_HORIZON')['ShardIterator']
            runnable = template(fis, [ARN], 30)

            # A target preview resolves the stream and injects nothing.
            preview = fis.start_experiment(experimentTemplateId=runnable, experimentOptions={'actionsMode': 'skip-all'})['experiment']
            assert preview['state']['status'] == 'completed', preview['state']
            assert {a['state']['status'] for a in preview['actions'].values()} == {'skipped'}, preview['actions']
            resolved = fis.list_experiment_resolved_targets(experimentId=preview['id'])['resolvedTargets']
            assert resolved == [{'resourceType': 'aws:kinesis:stream', 'targetName': 'orders', 'targetInformation': {'arn': ARN}}], resolved
            kinesis.put_record(**record)

            started = fis.start_experiment(experimentTemplateId=runnable, tags={'suite': 'e2e'})['experiment']
            experiment = started['id']
            assert started['state']['status'] == 'running', started['state']
            assert started['actions']['throttle']['state']['status'] == 'running', started['actions']
            assert started['actions']['settle']['state']['status'] == 'pending', started['actions']
            assert started['startTime'] == started['creationTime'] and 'endTime' not in started, started
            refused('ProvisionedThroughputExceededException', 400, kinesis.put_record, **record)
            refused('ProvisionedThroughputExceededException', 400, kinesis.put_records, StreamName=STREAM,
                    Records=[{'PartitionKey': 'k', 'Data': b'order'}])
            refused('ProvisionedThroughputExceededException', 400, kinesis.get_records, ShardIterator=iterator)
            refused('ProvisionedThroughputExceededException', 400, kinesis.get_shard_iterator, StreamName=STREAM,
                    ShardId='shardId-000000000000', ShardIteratorType='LATEST')
            assert kinesis.describe_stream_summary(StreamName=STREAM)['StreamDescriptionSummary']['StreamName'] == STREAM

            # The running experiment and its fault survive a restart.
            team.stop()
            team.start()
            fis, kinesis = team.client('fis'), team.client('kinesis')
            assert fis.get_experiment(id=experiment)['experiment']['state']['status'] == 'running'
            refused('ProvisionedThroughputExceededException', 400, kinesis.put_record, **record)
            assert [e['id'] for e in fis.list_experiments(experimentTemplateId=runnable)['experiments']] == [preview['id'], experiment]

            # The API reference and the console read the same running experiment.
            with Reference(team) as reference:
                seen = reference.rest('fis', 'GetExperiment', 'GET', '/experiments/{id}', {'id': experiment})['experiment']
                assert (seen['id'], seen['state']['status'], seen['tags']) == (experiment, 'running', {'suite': 'e2e'}), seen
                with reference.console('AWS Fault Injection Service') as page:
                    expect_record(page, {'Experiment ID': experiment, 'Status': 'running', 'Template': runnable})
                    page.get_by_role('radio', name=experiment, exact=True).click()
                    expect_record(page, {'Action ID': 'aws:kinesis:stream-provisioned-throughput-exception', 'Name': 'throttle', 'Status': 'running'})

            # An identity without FIS permissions learns nothing and stops nothing.
            team.control('PUT', '/_simulator/v1/iam/principals/fis-nobody/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': 'sts:GetCallerIdentity', 'Resource': '*'}]})
            nobody = team.client('fis', token=team.control('POST', '/_simulator/v1/access', {'Principal': 'fis-nobody'})['AccessToken'])
            refused('AccessDeniedException', 403, nobody.stop_experiment, id=experiment)
            refused('AccessDeniedException', 403, nobody.get_experiment, id='EXPmissing')
            refused('AccessDeniedException', 403, nobody.start_experiment, experimentTemplateId=runnable)
            refused('AccessDeniedException', 403, nobody.list_experiments)
            refused('ProvisionedThroughputExceededException', 400, kinesis.put_record, **record)

            # The other team has its own process and database.
            far = other.client('fis')
            assert far.list_experiments()['experiments'] == []
            refused('ResourceNotFoundException', 404, far.get_experiment, id=experiment)

            stopped = fis.stop_experiment(id=experiment)['experiment']
            assert stopped['state']['status'] == 'stopped' and stopped['endTime'] >= stopped['startTime'], stopped
            assert stopped['actions']['throttle']['state']['status'] == 'stopped', stopped['actions']
            assert stopped['actions']['settle']['state']['status'] == 'cancelled', stopped['actions']
            assert stopped['tags'] == {'suite': 'e2e'}, stopped['tags']
            kinesis.put_record(**record)
            records = kinesis.get_records(ShardIterator=kinesis.get_shard_iterator(
                StreamName=STREAM, ShardId='shardId-000000000000', ShardIteratorType='TRIM_HORIZON')['ShardIterator'])['Records']
            assert len(records) == 3, len(records)
            refused('ValidationException', 400, fis.stop_experiment, id=experiment)

            # A target ARN that names no stream fails the experiment.
            missing = template(fis, [ARN, ARN + '-missing'], 5)
            failed = fis.start_experiment(experimentTemplateId=missing)['experiment']
            assert failed['state']['status'] == 'failed' and failed['state']['error']['code'] == 'InvalidTarget', failed['state']
            kinesis.put_record(**record)

            # What the simulator cannot run is refused before anything is stored.
            unsupported = fis.create_experiment_template(
                description='Stop instances', roleArn=ROLE, stopConditions=[{'source': 'none'}],
                actions={'stop': {'actionId': 'aws:ec2:stop-instances'}})['experimentTemplate']['id']
            refused('ValidationException', 400, fis.start_experiment, experimentTemplateId=unsupported)
            refused('UnknownOperationException', 501, fis.list_actions)
            assert len(fis.list_experiments()['experiments']) == 3

            for item in (runnable, missing, unsupported):
                fis.delete_experiment_template(id=item)
            kinesis.delete_stream(StreamName=STREAM)
            assert fis.get_experiment(id=experiment)['experiment']['state']['status'] == 'stopped'
        finally:
            for running in (team, other):
                if running.process is not None:
                    running.stop()
    print('FIS experiment workflow passed: preview, fault, restart, stop, failed target, refusals')


if __name__ == '__main__':
    main()
