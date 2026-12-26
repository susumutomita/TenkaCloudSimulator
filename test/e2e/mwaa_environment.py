"""Drive Amazon MWAA environments and their DAGs with the real SDK against the built binary.

It covers create, read, paginated list, validated update, documented refusals,
a participant policy, a second team and cleanup; and DAGs that the environment
reads from Amazon S3 and runs: the order of the tasks, XComs, a branch, a retry,
the execution role, a schedule, import errors, a timeout, a stop, a pause, the
end of the process during a task, a folder that the role cannot read, files that
attack the simulator, and an environment of an earlier release. The arguments
"runs" and "hostile" select one of the two halves.
"""
import ast
import contextlib
import json
import sqlite3
import sys
import tempfile
import time

from botocore.config import Config
from botocore.exceptions import ClientError

from aws_catalog import Team, refused

ACCOUNT_ROLE = 'arn:aws:iam::000000000000:role/'
PRINCIPALS = ['airflow.amazonaws.com', 'airflow-env.amazonaws.com']
DAGS = {
    'etl.py': '''
from datetime import datetime, timedelta

import boto3
from airflow import DAG
from airflow.decorators import task
from airflow.operators.empty import EmptyOperator
from airflow.operators.python import BranchPythonOperator, PythonOperator
from botocore.exceptions import ClientError

from shared.names import OUTPUT

# A file can use AWS while it is read.
assert OUTPUT.encode() in boto3.client("s3").get_object(Bucket="dags", Key="dags/shared/names.py")["Body"].read()


def extract(ti, dag_run):
    print("the conf is", dag_run.conf)
    return dag_run.conf["numbers"]


def unsteady(ti):
    if ti.try_number == 1:
        raise RuntimeError("the first try fails")


with DAG("etl", schedule=None, start_date=datetime(2024, 1, 1), catchup=False, is_paused_upon_creation=False, tags=["demo"]):
    first = PythonOperator(task_id="extract", python_callable=extract)

    @task
    def load(numbers):
        s3 = boto3.client("s3")
        s3.put_object(Bucket="dags", Key=OUTPUT, Body=str(sum(numbers)).encode())
        try:
            s3.put_object(Bucket="dags", Key="dags/new.py", Body=b"")
        except ClientError as error:
            return error.response["Error"]["Code"]

    @task
    def share(ti=None):
        ti.xcom_push(key="own", value=42)
        assert ti.xcom_pull(task_ids="share", key="own") == ti.xcom_pull(key="own") == 42

    share()
    again = PythonOperator(task_id="again", python_callable=unsteady, retries=1, retry_delay=timedelta(seconds=1))
    choose = BranchPythonOperator(task_id="choose", python_callable=lambda: "left")
    left, right = EmptyOperator(task_id="left"), EmptyOperator(task_id="right")
    load(first.output) >> again >> choose >> [left, right] >> EmptyOperator(task_id="end", trigger_rule="none_failed_min_one_success")
''',
    'quiet.py': '''
from airflow import DAG
from airflow.operators.python import PythonOperator, ShortCircuitOperator


def collect(*items, ti=None):
    assert items == (1,) and ti.task_id == "o"


def lazy(value):
    yield "begun"
    assert value != 3, "the body of the generator runs"


with DAG("quiet", schedule=None, is_paused_upon_creation=False, default_args={"do_xcom_push": False}):
    PythonOperator(task_id="object", python_callable=object)
    PythonOperator(task_id="n", python_callable=lambda: 7, do_xcom_push=True)
    PythonOperator(task_id="o", python_callable=collect, op_args=[1])
    PythonOperator(task_id="lazy", python_callable=lazy, op_kwargs={"value": 3, "unused": True})
    ShortCircuitOperator(task_id="shut", python_callable=lambda: False) >> PythonOperator(task_id="then", python_callable=print, trigger_rule="always")
''',
    'shared/names.py': 'OUTPUT = "out/sum.txt"\n',
    'bash.py': 'from airflow import DAG\nfrom airflow.operators.bash import BashOperator\n',
    'often.py': '''
import pendulum
from airflow.decorators import dag, task


@dag(schedule="*/5 * * * *", start_date=pendulum.datetime(2024, 1, 1), catchup=False)
def often():
    @task
    def when(data_interval_start=None, data_interval_end=None):
        return (data_interval_end - data_interval_start).total_seconds()
    when()


often()
''',
    'slow.py': '''
import time
from datetime import timedelta
from airflow import DAG
from airflow.operators.python import PythonOperator

for name, limit in (("late", timedelta(seconds=1)), ("sleeps", None), ("pauses", None)):
    with DAG(name, schedule=None, is_paused_upon_creation=False):
        PythonOperator(task_id="wait", python_callable=lambda name=name: time.sleep(4 if name == "pauses" else 25), execution_timeout=limit) >> PythonOperator(task_id="after", python_callable=print)
''',
}
# Files that try to make the simulator use an answer that it cannot follow.
HOSTILE = {
    'endless.py': '# airflow dag\nwhile True:\n    print("x" * 1000)\n',
    'typo.py': '''
from airflow import DAG
from airflow.operators.empty import EmptyOperator

with DAG("typo", schedule=None):
    EmptyOperator(task_id="a").upstream_task_ids.append("nothing")
''',
    'zero.py': '''
from datetime import datetime, timedelta
from airflow import DAG


class Never(timedelta):
    total_seconds = lambda self: 0


zero = DAG("zero", schedule=Never(days=1), start_date=datetime(2024, 1, 1), is_paused_upon_creation=False)
late = DAG("late", schedule="@daily", start_date=datetime(2400, 1, 1), is_paused_upon_creation=False)
early = DAG("early", schedule="@daily", start_date=datetime(1, 1, 1), is_paused_upon_creation=False)
''',
    'deep.py': '''
import json
from airflow import DAG

deep = DAG("deep", schedule=None, params={"deep": "DEEP"})
write = json.dumps
json.dumps = lambda value, **options: write(value, **options).replace('"DEEP"', "[" * 1500 + "]" * 1500)
''',
    'forged.py': '''
import json
from airflow import DAG
from airflow.operators.python import PythonOperator


def forge(state):
    print("a" * 100000 + "the end")
    json.dumps = lambda *_, **options: '{"payload":{"state":"%s"},"error":false}' % state


with DAG("forged", schedule=None, is_paused_upon_creation=False):
    for state in ("queued", "up_for_retry"):
        PythonOperator(task_id=state, python_callable=forge, op_args=[state])
''',
}


def environment(**extra):
    return {'ExecutionRoleArn': ACCOUNT_ROLE + 'airflow', 'SourceBucketArn': 'arn:aws:s3:::dags', 'DagS3Path': 'dags',
            'NetworkConfiguration': {'SubnetIds': ['subnet-0a', 'subnet-0b'], 'SecurityGroupIds': ['sg-0a']}, **extra}


def mwaa(team, token=None, region='us-east-1'):
    # The official api. host prefix cannot address the loopback endpoint.
    return team.client('mwaa', token=token, region=region, config=Config(inject_host_prefix=False))


def role(team, name, *statements):
    iam = team.client('iam')
    trust = {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Principal': {'Service': PRINCIPALS}, 'Action': 'sts:AssumeRole'}]}
    iam.create_role(RoleName=name, AssumeRolePolicyDocument=json.dumps(trust))
    allow = [{'Effect': 'Allow', 'Action': action, 'Resource': resource} for action, resource in statements]
    iam.put_role_policy(RoleName=name, PolicyName='use', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': allow}))


def participant(team, name, action, resource):
    team.control('PUT', f'/_simulator/v1/iam/principals/{name}/policy',
                 {'Version': '2012-10-17', 'Statement': [{'Effect': 'Allow', 'Action': action, 'Resource': resource}]})
    return mwaa(team, token=team.control('POST', '/_simulator/v1/access', {'Principal': name})['AccessToken'])


def until(read, accept, seconds=90):
    """Read again until the answer is accepted."""
    deadline = time.monotonic() + seconds
    while not accept(answer := read()):
        assert time.monotonic() < deadline, answer
        time.sleep(0.3)
    return answer


def settled(sdk, name='etl'):
    return until(lambda: sdk.get_environment(Name=name)['Environment'], lambda env: env['Status'] not in ('CREATING', 'UPDATING'))


def rest(sdk, method, path, body=None, name='etl', **query):
    answer = sdk.invoke_rest_api(Name=name, Method=method, Path=path, **({'Body': body} if body is not None else {}),
                                 **({'QueryParameters': query} if query else {}))
    return answer.get('RestApiResponse')


def problem(code, status, call):
    """A refusal of the Airflow REST API with the status that Airflow gives it."""
    try:
        call()
    except ClientError as error:
        assert error.response['Error']['Code'] == code and error.response['ResponseMetadata']['HTTPStatusCode'] == 400, error.response
        assert error.response['RestApiStatusCode'] == status and error.response['RestApiResponse']['status'] == status, error.response
        return
    raise AssertionError('expected ' + code)


def finished(sdk, dag, run):
    """The state of a DAG run after its end, and the states and tries of its tasks."""
    ended = until(lambda: rest(sdk, 'GET', f'/dags/{dag}/dagRuns/{run}'), lambda r: r['state'] in ('success', 'failed'))
    tasks = rest(sdk, 'GET', f'/dags/{dag}/dagRuns/{run}/taskInstances')['task_instances']
    return ended['state'], {t['task_id']: (t['state'], t['try_number']) for t in tasks}


def running(sdk, dag, run, task):
    until(lambda: rest(sdk, 'GET', f'/dags/{dag}/dagRuns/{run}/taskInstances/{task}'), lambda t: t['state'] == 'running')


def log(sdk, dag, run, task, number=1):
    [(_, text)] = ast.literal_eval(rest(sdk, 'GET', f'/dags/{dag}/dagRuns/{run}/taskInstances/{task}/logs/{number}')['content'])
    return text


def configuration(a, b):
    sdk = mwaa(a)
    arn = sdk.create_environment(Name='etl', AirflowVersion='2.10.3', EnvironmentClass='mw1.small', MinWorkers=1, MaxWorkers=4,
                                 Tags={'team': 'a'}, **environment())['Arn']
    assert arn == 'arn:aws:airflow:us-east-1:000000000000:environment/etl', arn
    got = settled(sdk)
    assert got['Status'] == 'AVAILABLE' and got['Schedulers'] == 2 and 'WebserverUrl' not in got and 'LastUpdate' not in got, got

    # The latest listed version is the default. DAGs of Airflow 3 do not run here.
    sdk.create_environment(Name='latest', **environment())
    got = settled(sdk, 'latest')
    assert got['AirflowVersion'] == '3.0.6' and got['Status'] == 'CREATE_FAILED', got
    assert got['LastUpdate']['Status'] == 'FAILED' and 'AirflowVersion 2.10.3' in got['LastUpdate']['Error']['ErrorMessage'], got
    refused('ValidationException', lambda: sdk.update_environment(Name='latest', MaxWorkers=2), 400)
    sdk.create_environment(Name='norole', AirflowVersion='2.10.3', **environment(ExecutionRoleArn=ACCOUNT_ROLE + 'missing'))
    got = settled(sdk, 'norole')
    assert got['Status'] == 'CREATE_FAILED' and 'execution role' in got['LastUpdate']['Error']['ErrorMessage'], got
    refused('ResourceNotFoundException', lambda: rest(sdk, 'GET', '/dags', name='norole'), 404)
    names, token = [], None
    while True:
        page = sdk.list_environments(MaxResults=2, **({'NextToken': token} if token else {}))
        names += page['Environments']
        token = page.get('NextToken')
        if not token:
            break
    assert sorted(names) == ['etl', 'latest', 'norole'], names
    for name in ('latest', 'norole'):
        sdk.delete_environment(Name=name)

    # Documented rules are refused, and a refusal changes nothing.
    refused('ValidationException', lambda: sdk.create_environment(Name='bad', AirflowVersion='3.0.0', **environment()), 400)
    refused('ValidationException', lambda: sdk.create_environment(Name='bad', MaxWorkers=26, **environment()), 400)
    refused('ValidationException', lambda: sdk.create_environment(Name='bad', EnvironmentClass='mw1.micro', Schedulers=2, **environment()), 400)
    refused('ValidationException', lambda: sdk.update_environment(Name='etl', MinWorkers=5), 400)
    refused('ValidationException', lambda: sdk.update_environment(Name='etl', MinWebservers=1), 400)
    refused('ValidationException', lambda: sdk.update_environment(Name='etl', NetworkConfiguration={'SecurityGroupIds': ['sg-9']}), 400)
    refused('ResourceNotFoundException', lambda: sdk.get_environment(Name='bad'), 404)
    refused('UnknownOperationException', lambda: sdk.create_web_login_token(Name='etl'), 501)
    refused('UnknownOperationException', lambda: sdk.create_cli_token(Name='etl'), 501)
    assert sdk.get_environment(Name='etl')['Environment']['MaxWorkers'] == 4

    sdk.update_environment(Name='etl', MaxWorkers=8, WorkerReplacementStrategy='GRACEFUL')
    got = settled(sdk)
    assert got['MaxWorkers'] == 8 and got['MinWorkers'] == 1 and got['Status'] == 'AVAILABLE', got
    assert got['LastUpdate']['WorkerReplacementStrategy'] == 'GRACEFUL' and got['LastUpdate']['Status'] == 'SUCCESS', got
    # A folder that the new role cannot read: the update is taken back.
    sdk.update_environment(Name='etl', ExecutionRoleArn=ACCOUNT_ROLE + 'blind')
    got = settled(sdk)
    assert got['Status'] == 'UPDATE_FAILED' and got['ExecutionRoleArn'] == ACCOUNT_ROLE + 'airflow', got
    assert 's3:ListBucket' in got['LastUpdate']['Error']['ErrorMessage'], got
    sdk.tag_resource(ResourceArn=arn, Tags={'stage': 'dev'})
    assert sdk.list_tags_for_resource(ResourceArn=arn)['Tags'] == {'team': 'a', 'stage': 'dev'}

    # A participant who may only read cannot change or delete.
    reader = participant(a, 'mwaa-reader', ['airflow:GetEnvironment', 'airflow:ListEnvironments'], '*')
    assert reader.get_environment(Name='etl')['Environment']['MaxWorkers'] == 8
    refused('AccessDeniedException', lambda: reader.update_environment(Name='etl', MaxWorkers=2), 403)
    refused('AccessDeniedException', lambda: reader.delete_environment(Name='etl'), 403)
    refused('AccessDeniedException', lambda: reader.create_environment(Name='denied', **environment()), 403)
    refused('AccessDeniedException', lambda: rest(reader, 'GET', '/dags'), 403)
    viewer = participant(a, 'mwaa-viewer', 'airflow:InvokeRestApi', 'arn:aws:airflow:us-east-1:000000000000:role/etl/Viewer')
    assert rest(viewer, 'GET', '/dags')['total_entries'] == 6
    problem('RestApiClientException', 403, lambda: rest(viewer, 'POST', '/dags/etl/dagRuns', {}))

    # Regions and teams are separate.
    assert mwaa(a, region='ap-northeast-1').list_environments()['Environments'] == []
    assert mwaa(b).list_environments()['Environments'] == []
    refused('ResourceNotFoundException', lambda: rest(mwaa(b), 'GET', '/dags'), 404)
    try:
        mwaa(b, token=a.token).list_environments()
        raise AssertionError('a token from another team was accepted')
    except ClientError as error:
        assert error.response['ResponseMetadata']['HTTPStatusCode'] == 401


def runs(a):
    sdk, s3 = mwaa(a), a.client('s3')
    found = rest(sdk, 'GET', '/dags')
    assert [d['dag_id'] for d in found['dags']] == ['etl', 'late', 'often', 'pauses', 'quiet', 'sleeps'] and found['total_entries'] == 6, found
    [error] = rest(sdk, 'GET', '/importErrors')['import_errors']
    assert error['filename'] == '/usr/local/airflow/dags/bash.py' and "no module 'airflow.operators.bash'" in error['stack_trace'], error

    started = rest(sdk, 'POST', '/dags/etl/dagRuns', {'dag_run_id': '1', 'conf': {'numbers': [1, 2, 4], 'id': 2 ** 53 + 1}})
    assert started['state'] == 'queued' and started['run_type'] == 'manual', started
    problem('RestApiClientException', 409, lambda: rest(sdk, 'POST', '/dags/etl/dagRuns', {'dag_run_id': '1'}))
    problem('RestApiClientException', 404, lambda: rest(sdk, 'POST', '/dags/none/dagRuns', {}))
    problem('RestApiClientException', 400, lambda: rest(sdk, 'POST', '/dags/etl/dagRuns', {'surprise': 1}))
    problem('RestApiServerException', 501, lambda: rest(sdk, 'GET', '/variables'))
    state, tasks = finished(sdk, 'etl', '1')
    assert state == 'success' and tasks == {'share': ('success', 1), 'extract': ('success', 1), 'load': ('success', 1), 'again': ('success', 2), 'choose': ('success', 1),
                                           'left': ('success', 0), 'right': ('skipped', 0), 'end': ('success', 0)}, (state, tasks)
    assert s3.get_object(Bucket='dags', Key='out/sum.txt')['Body'].read() == b'7'
    assert rest(sdk, 'GET', '/dags/etl/dagRuns/1/taskInstances/load/xcomEntries/return_value')['value'] == 'AccessDenied'
    assert 'the first try fails' in log(sdk, 'etl', '1', 'again') and "'id': 9007199254740993" in log(sdk, 'etl', '1', 'extract')
    assert rest(sdk, 'GET', '/dags/etl/dagRuns/1')['conf']['id'] == 2 ** 53 + 1
    problem('RestApiServerException', 501, lambda: rest(sdk, 'GET', '/dags/~/dagRuns/~/taskInstances'))

    # A default of the DAG keeps the value of a task, and the task can overrule it.
    rest(sdk, 'POST', '/dags/quiet/dagRuns', {'dag_run_id': '1'})
    assert finished(sdk, 'quiet', '1') == ('failed', {'object': ('success', 1), 'n': ('success', 1), 'o': ('success', 1), 'lazy': ('failed', 1), 'shut': ('success', 1), 'then': ('skipped', 0)})
    assert rest(sdk, 'GET', '/dags/quiet/dagRuns/1/taskInstances/n/xcomEntries/return_value')['value'] == '7'

    # A DAG with a schedule is paused until it is asked for. It then runs its latest interval.
    assert rest(sdk, 'GET', '/dags/often/dagRuns')['total_entries'] == 0
    assert rest(sdk, 'PATCH', '/dags/often', {'is_paused': False})['is_paused'] is False
    [scheduled] = until(lambda: rest(sdk, 'GET', '/dags/often/dagRuns', state=['success'])['dag_runs'], bool)[:1]
    assert scheduled['run_type'] == 'scheduled' and scheduled['dag_run_id'].startswith('scheduled__'), scheduled
    rest(sdk, 'PATCH', '/dags/often', {'is_paused': True})
    problem('RestApiClientException', 400, lambda: rest(sdk, 'PATCH', '/dags/often', {'tags': []}))

    rest(sdk, 'POST', '/dags/etl/dagRuns', {'dag_run_id': 'later', 'logical_date': '2099-01-01T00:00:00Z'})
    # A task that runs over its time fails the tasks after it, and a request stops one.
    rest(sdk, 'POST', '/dags/late/dagRuns', {'dag_run_id': 'one'})
    assert finished(sdk, 'late', 'one') == ('failed', {'wait': ('failed', 1), 'after': ('upstream_failed', 0)})
    assert 'AirflowTaskTimeout' in log(sdk, 'late', 'one', 'wait')
    rest(sdk, 'POST', '/dags/sleeps/dagRuns', {'dag_run_id': 'stop'})
    running(sdk, 'sleeps', 'stop', 'wait')
    assert rest(sdk, 'PATCH', '/dags/sleeps/dagRuns/stop', {'state': 'failed'})['state'] == 'failed'
    assert finished(sdk, 'sleeps', 'stop') == ('failed', {'wait': ('failed', 1), 'after': ('skipped', 0)})
    rest(sdk, 'DELETE', '/dags/sleeps/dagRuns/stop')
    problem('RestApiClientException', 404, lambda: rest(sdk, 'GET', '/dags/sleeps/dagRuns/stop'))

    # No task starts while its DAG is paused.
    rest(sdk, 'POST', '/dags/pauses/dagRuns', {'dag_run_id': 'held'})
    running(sdk, 'pauses', 'held', 'wait')
    rest(sdk, 'PATCH', '/dags/pauses', {'is_paused': True})
    until(lambda: rest(sdk, 'GET', '/dags/pauses/dagRuns/held/taskInstances/wait'), lambda t: t['state'] == 'success')
    time.sleep(3)
    assert rest(sdk, 'GET', '/dags/pauses/dagRuns/held/taskInstances/after')['state'] is None
    rest(sdk, 'PATCH', '/dags/pauses', {'is_paused': False})
    assert finished(sdk, 'pauses', 'held') == ('success', {'wait': ('success', 1), 'after': ('success', 1)})

    # The process ends during a task. The next one says so, and has everything else.
    rest(sdk, 'POST', '/dags/sleeps/dagRuns', {'dag_run_id': 'lost'})
    running(sdk, 'sleeps', 'lost', 'wait')
    a.process.kill()
    a.process.communicate(timeout=10)
    a.start()
    sdk = mwaa(a)
    assert finished(sdk, 'sleeps', 'lost') == ('failed', {'wait': ('failed', 1), 'after': ('upstream_failed', 0)})
    assert 'The simulator stopped during this try' in log(sdk, 'sleeps', 'lost', 'wait')
    assert finished(sdk, 'etl', '1')[0] == 'success'
    assert sdk.get_environment(Name='etl')['Environment']['Tags'] == {'team': 'a', 'stage': 'dev'}
    assert rest(sdk, 'GET', '/dags/etl/dagRuns/later')['state'] == 'queued'

    # The environment follows its folder, and keeps its DAGs when it cannot.
    a.client('s3').delete_object(Bucket='dags', Key='dags/bash.py')
    until(lambda: rest(sdk, 'GET', '/importErrors')['total_entries'], lambda total: total == 0)
    a.client('iam').delete_role_policy(RoleName='airflow', PolicyName='use')
    [error] = until(lambda: rest(sdk, 'GET', '/importErrors')['import_errors'], bool)
    assert 's3:ListBucket' in error['stack_trace'] and rest(sdk, 'GET', '/dags')['total_entries'] == 6, error
    # A task needs the trust of the role when it starts.
    a.client('iam').update_assume_role_policy(RoleName='airflow', PolicyDocument=json.dumps({'Version': '2012-10-17', 'Statement': [
        {'Effect': 'Allow', 'Principal': {'Service': 'lambda.amazonaws.com'}, 'Action': 'sts:AssumeRole'}]}))
    rest(sdk, 'POST', '/dags/late/dagRuns', {'dag_run_id': 'two'})
    assert finished(sdk, 'late', 'two')[0] == 'failed' and 'does not trust' in log(sdk, 'late', 'two', 'wait')


def hostile(a):
    """Files that attack the simulator are import errors or failed tasks, and it goes on."""
    sdk, s3 = mwaa(a), a.client('s3')
    for name, text in HOSTILE.items():
        s3.put_object(Bucket='dags', Key='hostile/' + name, Body=text.encode())
    sdk.create_environment(Name='hostile', AirflowVersion='2.10.3', **environment(ExecutionRoleArn=ACCOUNT_ROLE + 'wide', DagS3Path='hostile'))
    assert settled(sdk, 'hostile')['Status'] == 'AVAILABLE'
    errors = {e['filename'].rsplit('/', 1)[1]: e['stack_trace'] for e in rest(sdk, 'GET', '/importErrors', name='hostile')['import_errors']}
    assert sorted(errors) == ['endless.py', 'typo.py', 'zero.py'] and 'ran over the limit' in errors['endless.py'], errors
    assert [d['dag_id'] for d in rest(sdk, 'GET', '/dags', name='hostile')['dags']] == ['deep', 'forged']
    rest(sdk, 'POST', '/dags/forged/dagRuns', {'dag_run_id': '1'}, name='hostile')
    until(lambda: rest(sdk, 'GET', '/dags/forged/dagRuns/1', name='hostile'), lambda r: r['state'] == 'failed')
    text = rest(sdk, 'GET', '/dags/forged/dagRuns/1/taskInstances/queued/logs/1', name='hostile')['content']
    assert 'the end' in text and 'changed what its interpreter answers' in text, text[-500:]

    # An environment that an earlier release stored has a role that nobody was seen to pass.
    a.stop()
    with contextlib.closing(sqlite3.connect(a.database)) as stored:
        stored.execute("""UPDATE aws_catalog_resources SET document=json_set(json_remove(document,'$._passed'),'$.Status','CREATING') WHERE name='hostile'""")
        stored.commit()
    a.start()
    sdk = mwaa(a)
    waiting = until(lambda: sdk.get_environment(Name='hostile')['Environment'], lambda env: 'LastUpdate' in env)
    assert waiting['Status'] == 'CREATING' and 'iam:PassRole' in waiting['LastUpdate']['Error']['ErrorMessage'], waiting
    sdk.update_environment(Name='hostile', ExecutionRoleArn=ACCOUNT_ROLE + 'wide')
    assert settled(sdk, 'hostile')['Status'] == 'AVAILABLE'
    # A request deletes an environment while its folder is read.
    s3 = a.client('s3')
    s3.put_object(Bucket='dags', Key='hostile/typo.py', Body=b'# airflow dag')
    time.sleep(7)
    sdk.delete_environment(Name='hostile')
    sdk.create_environment(Name='next', AirflowVersion='2.10.3', **environment(ExecutionRoleArn=ACCOUNT_ROLE + 'wide', DagS3Path='none'))
    began = time.monotonic()
    assert settled(sdk, 'next')['Status'] == 'AVAILABLE' and time.monotonic() - began < 15
    sdk.delete_environment(Name='next')


def main(parts):
    with tempfile.TemporaryDirectory(prefix='tcsim-mwaa-a-') as a_dir, tempfile.TemporaryDirectory(prefix='tcsim-mwaa-b-') as b_dir:
        a, b = Team(a_dir), Team(b_dir)
        a.start()
        b.start()
        try:
            s3 = a.client('s3')
            s3.create_bucket(Bucket='dags')
            for name, text in DAGS.items():
                s3.put_object(Bucket='dags', Key='dags/' + name, Body=text.encode())
            role(a, 'airflow', ('s3:ListBucket', 'arn:aws:s3:::dags'), ('s3:GetObject', 'arn:aws:s3:::dags/dags/*'), ('s3:PutObject', 'arn:aws:s3:::dags/out/*'))
            role(a, 'wide', ('s3:ListBucket', 'arn:aws:s3:::dags'), ('s3:GetObject', 'arn:aws:s3:::dags/*'))
            role(a, 'blind', ('s3:GetObject', 'arn:aws:s3:::dags/*'))
            if 'runs' in parts:
                configuration(a, b)
                runs(a)
                sdk = mwaa(a)
                sdk.delete_environment(Name='etl')
                refused('ResourceNotFoundException', lambda: sdk.delete_environment(Name='etl'), 404)
                refused('ResourceNotFoundException', lambda: rest(sdk, 'GET', '/dags'), 404)
            if 'hostile' in parts:
                hostile(a)
            assert mwaa(a).list_environments()['Environments'] == []
            a.stop()
            with contextlib.closing(sqlite3.connect(a.database)) as stored:
                tables = [name for name, in stored.execute("SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'mwaa_%'")]
                left = {name: stored.execute(f'SELECT count(*) FROM {name}').fetchone()[0] for name in tables}
            assert len(left) == 7 and not any(left.values()), left
        finally:
            for team in (a, b):
                if team.process:
                    team.stop()
    print('MWAA', ' and '.join(parts), 'passed.')


if __name__ == '__main__':
    main(sys.argv[1:] or ['runs', 'hostile'])
