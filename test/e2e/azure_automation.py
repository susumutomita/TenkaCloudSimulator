"""Azure Automation: Python runbooks, their jobs and their schedules, through azure-mgmt-automation.

The built simulator runs the runbooks itself. Each part is called on the real
binary: the normal use, the refusals, a restart, a second team, and the deletion
of the account.
"""
from contextlib import closing
from datetime import datetime, timedelta, timezone
import sqlite3
import time
from uuid import uuid4

from azure_catalog_fixtures import client as management
from azure_data import GROUP, outsider, refused, teams

ACCOUNT = 'account-1'
AT = (GROUP, ACCOUNT)
SCRIPT = '''
import os
import sys

print("Hello,", *sys.argv[1:])
print("WARNING: one warning")
seen = []
for name, attempt in {
    "files": lambda: open("/etc/passwd").read(),
    "processes": lambda: __import__("subprocess").run(["id"]),
    "network": lambda: __import__("socket").create_connection(("127.0.0.1", 80), 1),
    "environment": lambda: os.environ["PATH"],
}.items():
    try:
        attempt()
    except Exception:
        continue
    seen.append(name)
print("reached", seen)
if "fail" in sys.argv:
    raise RuntimeError("on purpose")
'''


def wait(condition, what, seconds=60):
    deadline = time.monotonic() + seconds
    while not (found := condition()):
        assert time.monotonic() < deadline, what
        time.sleep(0.3)
    return found


def publish(automation, name, text):
    automation.runbook.create_or_update(*AT, name, {'location': 'eastus', 'properties': {'runbookType': 'Python3', 'draft': {}}})
    automation.runbook_draft.begin_replace_content(*AT, name, text).result()
    automation.runbook.begin_publish(*AT, name).result()


def start(automation, runbook, *arguments, name=None, **more):
    parameters = {f'[PARAMETER {i}]': value for i, value in enumerate(arguments, 1)}
    return automation.job.create(*AT, name or str(uuid4()), {'properties': {'runbook': {'name': runbook}, 'parameters': parameters, **more}})


def reached(automation, name, *statuses):
    """Wait for a status of a job and return the job."""
    def look():
        job = automation.job.get(*AT, name)
        return job if job.status in statuses else None
    return wait(look, f'the job did not become {statuses}')


def jobs(team, other):
    automation = management(team, 'automation')
    automation.automation_account.create_or_update(*AT, {'name': ACCOUNT, 'location': 'eastus', 'properties': {'sku': {'name': 'Basic'}}})
    publish(automation, 'Hello', SCRIPT)
    made = start(automation, 'Hello', 'Ada', 'and', 'Grace')
    assert made.status == 'New' and made.job_id
    done = reached(automation, made.name, 'Completed', 'Failed')
    assert (done.status, done.exception, done.provisioning_state) == ('Completed', None, 'Succeeded') and done.start_time <= done.end_time
    output = automation.job.get_output(*AT, made.name)
    assert output == 'Hello, Ada and Grace\nreached []\n', output
    streams = {s.stream_type: s for s in automation.job_stream.list_by_job(*AT, made.name)}
    assert automation.job_stream.get(*AT, made.name, streams['Warning'].job_stream_id).stream_text == 'WARNING: one warning'
    failed = reached(automation, start(automation, 'Hello', 'fail').name, 'Completed', 'Failed')
    assert failed.status == 'Failed' and 'RuntimeError: on purpose' in failed.exception

    publish(automation, 'Loop', 'while True: pass')
    loop = start(automation, 'Loop')
    reached(automation, loop.name, 'Running')
    waiting = start(automation, 'Hello')
    automation.job.stop(*AT, waiting.name)
    automation.job.stop(*AT, loop.name)
    assert automation.job.get(*AT, waiting.name).status == 'Stopped' and reached(automation, loop.name, 'Stopped')

    # What cannot run here is refused.
    refused(400, automation.runbook.create_or_update, *AT, 'Shell', {'location': 'eastus', 'properties': {'runbookType': 'PowerShell72', 'draft': {}}})
    refused(400, automation.runbook.create_or_update, *AT, 'Linked', {'location': 'eastus', 'properties': {'runbookType': 'Python3', 'publishContentLink': {'uri': 'https://example.com/a.py'}}})
    refused(400, start, automation, 'Hello', runOn='workers')
    refused(404, start, automation, 'Missing')
    refused(409, start, automation, 'Hello', name=made.name)
    refused(501, automation.webhook.create_or_update, *AT, 'hook', {'name': 'hook', 'properties': {'runbook': {'name': 'Hello'}}})
    refused(501, automation.variable.create_or_update, *AT, 'secret', {'name': 'secret', 'properties': {'value': '"x"', 'isEncrypted': True}})
    for token, status in ((outsider(team), 403), ('none', 401), (other.token, 401)):
        refused(status, start, management(team, 'automation', token=token), 'Hello')
        refused(status, management(team, 'automation', token=token).job.get_output, *AT, made.name)
    refused(404, management(other, 'automation').job.get, *AT, made.name)
    return made.name


def schedules(team):
    automation = management(team, 'automation')
    at = datetime.now(timezone.utc).replace(microsecond=0) + timedelta(seconds=6)
    once = automation.schedule.create_or_update(*AT, 'Once', {'name': 'Once', 'properties': {'startTime': at.isoformat(), 'frequency': 'OneTime', 'timeZone': 'Asia/Tokyo'}})
    assert once.next_run == at and once.next_run_offset_minutes == 540, (once.next_run, at)
    automation.job_schedule.create(*AT, str(uuid4()), {'properties': {'schedule': {'name': 'Once'}, 'runbook': {'name': 'Hello'}, 'parameters': {'a': 'schedule'}}})
    def started():
        return [j for j in automation.job.list_by_automation_account(*AT) if j.started_by == 'Once']
    job, = wait(started, 'the schedule did not start its runbook')
    assert reached(automation, job.name, 'Completed', 'Failed').status == 'Completed'
    assert automation.job.get_output(*AT, job.name).startswith('Hello, schedule\n')
    assert automation.schedule.get(*AT, 'Once').next_run is None
    time.sleep(2)
    assert len(started()) == 1


def main():
    with teams() as (a, b):
        first = jobs(a, b)
        schedules(a)
        loop = start(management(a, 'automation'), 'Loop').name
        reached(management(a, 'automation'), loop, 'Running')
        a.stop()
        a.start()
        automation = management(a, 'automation')
        assert automation.job.get_output(*AT, first).startswith('Hello, Ada')
        ended = reached(automation, loop, 'Failed')
        assert 'simulator ended' in ended.exception, ended.exception
        assert reached(automation, start(automation, 'Hello', 'again').name, 'Completed', 'Failed').status == 'Completed'
        automation.automation_account.delete(*AT)
        assert not list(automation.automation_account.list()) and not list(management(b, 'automation').automation_account.list())
        a.stop()
        with closing(sqlite3.connect(a.database)) as state:
            for table in ('runbooks', 'schedules', 'links', 'jobs'):
                assert state.execute(f'SELECT count(*) FROM azure_automation_{table}').fetchone() == (0,), table
    print('Azure Automation passed: runbooks, jobs, streams, isolation, stop, schedules, refusals, restart, two teams, deletion')


if __name__ == '__main__':
    main()
