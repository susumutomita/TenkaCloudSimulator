"""Drive AWS Deadline Cloud farms, queues, fleets, jobs, steps and tasks through boto3 and a restart.

Run by hand against the built binary (it is not part of test/e2e/check.py or CI):
  SIMULATOR_BINARY=dist/tenkacloud-simulator python -B test/e2e/deadline_jobs.py

The workflow: a farm, a queue and a customer-managed fleet with roles, a job
submitted from a YAML Open Job Description template, its steps and tasks
inspected, tasks and steps marked through UpdateTask and UpdateStep with the
dependent step released, the job canceled and archived, a participant without
permissions refused before any change, the same identifiers in another Region
not found, a restart, and the queue deleted with its jobs. No task is run: the
simulator has no worker. No AWS account or network is used.
"""
import tempfile

from botocore.config import Config
from botocore.exceptions import ClientError
from aws_catalog import Team

TEMPLATE = """
specificationVersion: jobtemplate-2023-09
name: "Shot {{Param.Shot}}"
parameterDefinitions:
- {name: Shot, type: STRING, default: "010"}
- {name: Frames, type: STRING, default: "1-4"}
steps:
- name: Render
  parameterSpace:
    taskParameterDefinitions:
    - {name: Frame, type: INT, range: "{{Param.Frames}}"}
  script: {actions: {onRun: {command: render, args: ["{{Task.Param.Frame}}"]}}}
- name: Encode
  dependencies: [{dependsOn: Render}]
  script: {actions: {onRun: {command: encode}}}
"""

LOCAL = Config(inject_host_prefix=False)


def refused(code, function):
    try:
        function()
    except ClientError as error:
        assert error.response['Error']['Code'] == code, error.response['Error']
        return error.response
    raise AssertionError(f'expected {code}')


def main():
    with tempfile.TemporaryDirectory() as directory:
        team = Team(directory)
        team.start()
        try:
            dl = team.client('deadline', config=LOCAL)
            farm = dl.create_farm(displayName='studio', tags={'team': 'lighting'})['farmId']
            queue = dl.create_queue(farmId=farm, displayName='renders', roleArn='arn:aws:iam::000000000000:role/QueueRole')['queueId']
            fleet = dl.create_fleet(farmId=farm, displayName='workstations', roleArn='arn:aws:iam::000000000000:role/FleetRole', maxWorkerCount=2,
                                    configuration={'customerManaged': {'mode': 'NO_SCALING', 'workerCapabilities': {
                                        'vCpuCount': {'min': 4}, 'memoryMiB': {'min': 8192}, 'osFamily': 'LINUX', 'cpuArchitectureType': 'x86_64'}}})['fleetId']
            assert dl.get_fleet(farmId=farm, fleetId=fleet)['workerCount'] == 0
            refused('ValidationException', lambda: dl.create_farm(displayName='x', tags={'AWS:team': 'x'}))

            # A participant that may only read jobs is refused before any change.
            team.control('PUT', '/_simulator/v1/iam/principals/deadline-reader/policy',
                         {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': ['deadline:ListJobs', 'deadline:GetJob'], 'Resource': '*'}]})
            token = team.control('POST', '/_simulator/v1/access', {'Principal': 'deadline-reader'})['AccessToken']
            reader = team.client('deadline', token=token, config=LOCAL)
            refused('AccessDeniedException', lambda: reader.create_job(farmId=farm, queueId=queue, template=TEMPLATE, templateType='YAML', priority=50))
            assert reader.list_jobs(farmId=farm, queueId=queue)['jobs'] == []

            job = dl.create_job(farmId=farm, queueId=queue, template=TEMPLATE, templateType='YAML', priority=50,
                                parameters={'Shot': {'string': '020'}}, clientToken='submit-1')['jobId']
            assert dl.create_job(farmId=farm, queueId=queue, template=TEMPLATE, templateType='YAML', priority=50,
                                 parameters={'Shot': {'string': '020'}}, clientToken='submit-1')['jobId'] == job
            described = dl.get_job(farmId=farm, queueId=queue, jobId=job)
            assert described['name'] == 'Shot 020' and described['taskRunStatus'] == 'READY', described
            assert described['taskRunStatusCounts']['READY'] == 4 and described['taskRunStatusCounts']['PENDING'] == 1
            assert reader.get_job(farmId=farm, queueId=queue, jobId=job)['jobId'] == job
            refused('AccessDeniedException', lambda: reader.update_job(farmId=farm, queueId=queue, jobId=job, targetTaskRunStatus='CANCELED'))

            steps = {s['name']: s for s in dl.list_steps(farmId=farm, queueId=queue, jobId=job)['steps']}
            render, encode = steps['Render']['stepId'], steps['Encode']['stepId']
            assert steps['Encode']['taskRunStatus'] == 'PENDING'
            tasks = dl.list_tasks(farmId=farm, queueId=queue, jobId=job, stepId=render, maxResults=3)
            assert [t['parameters']['Frame']['int'] for t in tasks['tasks']] == ['1', '2', '3'] and tasks['nextToken']
            rest = dl.list_tasks(farmId=farm, queueId=queue, jobId=job, stepId=render, maxResults=3, nextToken=tasks['nextToken'])
            assert [t['parameters']['Frame']['int'] for t in rest['tasks']] == ['4'] and 'nextToken' not in rest

            # Mark one task failed, then the step succeeded: Encode is released.
            first = tasks['tasks'][0]['taskId']
            dl.update_task(farmId=farm, queueId=queue, jobId=job, stepId=render, taskId=first, targetRunStatus='FAILED')
            assert dl.get_task(farmId=farm, queueId=queue, jobId=job, stepId=render, taskId=first)['runStatus'] == 'FAILED'
            dl.update_step(farmId=farm, queueId=queue, jobId=job, stepId=render, targetTaskRunStatus='SUCCEEDED')
            step = dl.get_step(farmId=farm, queueId=queue, jobId=job, stepId=encode)
            assert step['taskRunStatus'] == 'READY' and step['dependencyCounts']['dependenciesResolved'] == 1, step

            refused('ConflictException', lambda: dl.update_job(farmId=farm, queueId=queue, jobId=job, lifecycleStatus='ARCHIVED'))
            dl.update_job(farmId=farm, queueId=queue, jobId=job, targetTaskRunStatus='CANCELED', priority=70)
            canceled = dl.get_job(farmId=farm, queueId=queue, jobId=job)
            assert canceled['taskRunStatus'] == 'CANCELED' and canceled['taskRunStatusCounts']['SUCCEEDED'] == 4, canceled
            dl.update_job(farmId=farm, queueId=queue, jobId=job, lifecycleStatus='ARCHIVED')
            refused('ConflictException', lambda: dl.update_job(farmId=farm, queueId=queue, jobId=job, targetTaskRunStatus='READY'))

            second = dl.create_job(farmId=farm, queueId=queue, template=TEMPLATE, templateType='YAML', priority=10, targetTaskRunStatus='SUSPENDED')['jobId']
            assert dl.get_job(farmId=farm, queueId=queue, jobId=second)['taskRunStatus'] == 'SUSPENDED'

            # The same identifiers signed for another Region are not found.
            tokyo = team.client('deadline', region='ap-northeast-1', config=LOCAL)
            refused('ResourceNotFoundException', lambda: tokyo.get_job(farmId=farm, queueId=queue, jobId=job))

            team.stop()
            team.start()
            assert dl.get_job(farmId=farm, queueId=queue, jobId=job)['lifecycleStatus'] == 'ARCHIVED'
            assert [j['jobId'] for j in dl.list_jobs(farmId=farm, queueId=queue)['jobs']] == [job, second]

            # Deleting the queue deletes its jobs.
            dl.delete_queue(farmId=farm, queueId=queue)
            refused('ResourceNotFoundException', lambda: dl.get_job(farmId=farm, queueId=queue, jobId=job))
            dl.delete_fleet(farmId=farm, fleetId=fleet)
            dl.delete_farm(farmId=farm)
            assert dl.list_farms()['farms'] == []
        finally:
            team.stop()
    print('AWS Deadline Cloud farms, queues, fleets, jobs, steps and tasks through boto3, a restart and cleanup passed.')


if __name__ == '__main__':
    main()
