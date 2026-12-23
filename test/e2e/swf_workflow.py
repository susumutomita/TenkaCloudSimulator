"""Drive a decider and an activity worker through SWF against the built binary.

The decider and worker are ordinary boto3 polling loops. The simulator process
is stopped and started again between the two halves of the workflow, and a
second team's process (its own database and token authority) must not see the
first team's domain. A second workflow then uses a child execution, a timer,
an activity cancellation, a signal and a new run, with a restart while the
timer is running. Run by hand: python3 -B test/e2e/swf_workflow.py
"""
import re
import tempfile
import time

from botocore.exceptions import ClientError
from aws_catalog import Team
from aws_catalog_console import expect_record
from scalar_reference import Reference

DOMAIN = 'billing'
WORKFLOW = {'name': 'invoice', 'version': '1'}
ACTIVITY = {'name': 'send', 'version': '1'}


def decide(swf, task, steps):
    """Schedule the next of `steps` activities, or complete once all finished."""
    done = [e for e in task['events'] if e['eventType'] == 'ActivityTaskCompleted']
    if len(done) == len(steps):
        return [{'decisionType': 'CompleteWorkflowExecution',
                 'completeWorkflowExecutionDecisionAttributes': {'result': ','.join(steps)}}]
    return [{'decisionType': 'ScheduleActivityTask', 'scheduleActivityTaskDecisionAttributes': {
        'activityType': ACTIVITY, 'activityId': steps[len(done)], 'input': steps[len(done)]}}]


def run_decider(swf, steps):
    task = swf.poll_for_decision_task(domain=DOMAIN, taskList={'name': 'deciders'}, identity='decider')
    assert task['taskToken'], 'no decision task was queued'
    swf.respond_decision_task_completed(taskToken=task['taskToken'], decisions=decide(swf, task, steps))


def run_worker(swf):
    task = swf.poll_for_activity_task(domain=DOMAIN, taskList={'name': 'workers'}, identity='worker')
    assert task['taskToken'], 'no activity task was queued'
    swf.record_activity_task_heartbeat(taskToken=task['taskToken'], details='working')
    swf.respond_activity_task_completed(taskToken=task['taskToken'], result='sent ' + task['input'])
    return task['activityId']


def answer(swf, *decisions):
    """Take the next decision task, answer it, and return its new events."""
    task = swf.poll_for_decision_task(domain=DOMAIN, taskList={'name': 'deciders'}, identity='decider')
    assert task['taskToken'], 'no decision task was queued'
    swf.respond_decision_task_completed(taskToken=task['taskToken'], decisions=[
        {'decisionType': name, name[0].lower() + name[1:] + 'DecisionAttributes': attributes} for name, attributes in decisions])
    new = [e for e in task['events'] if e['eventId'] > task['previousStartedEventId']]
    return task['workflowExecution'], {e['eventType']: e for e in new}


def family(team, swf):
    """A parent starts a child, waits for a timer and continues as a new run."""
    first = swf.start_workflow_execution(domain=DOMAIN, workflowId='order-9', workflowType=WORKFLOW)['runId']
    parent, _ = answer(swf, ('ScheduleActivityTask', {'activityType': ACTIVITY, 'activityId': 'mail'}),
                       ('StartChildWorkflowExecution', {'workflowId': 'order-9-stock', 'workflowType': WORKFLOW, 'input': 'reserve'}))
    assert parent == {'workflowId': 'order-9', 'runId': first}, parent
    held = swf.poll_for_activity_task(domain=DOMAIN, taskList={'name': 'workers'}, identity='worker')
    # The child signals its parent and closes in one answer.
    child, events = answer(swf, ('SignalExternalWorkflowExecution', {'workflowId': 'order-9', 'runId': first, 'signalName': 'stock', 'input': 'reserved'}),
                           ('CompleteWorkflowExecution', {'result': 'reserved'}))
    started = events['WorkflowExecutionStarted']['workflowExecutionStartedEventAttributes']
    assert child['workflowId'] == 'order-9-stock' and started['input'] == 'reserve' and started['parentWorkflowExecution'] == parent, events
    _, events = answer(swf, ('RequestCancelActivityTask', {'activityId': 'mail'}))
    assert events['ChildWorkflowExecutionStarted']['childWorkflowExecutionStartedEventAttributes']['workflowExecution'] == child, events
    assert events['WorkflowExecutionSignaled']['workflowExecutionSignaledEventAttributes']['externalWorkflowExecution'] == child, events
    assert events['ChildWorkflowExecutionCompleted']['childWorkflowExecutionCompletedEventAttributes']['result'] == 'reserved', events
    assert swf.record_activity_task_heartbeat(taskToken=held['taskToken'])['cancelRequested'] is True
    swf.respond_activity_task_canceled(taskToken=held['taskToken'], details='stopped')
    _, events = answer(swf, ('StartTimer', {'timerId': 'reminder', 'startToFireTimeout': '1'}))
    assert events['ActivityTaskCanceled']['activityTaskCanceledEventAttributes']['details'] == 'stopped', events
    # The timer runs across the restart, and only it can queue the next decision task.
    team.stop()
    team.start()
    swf = team.client('swf')
    deadline = time.monotonic() + 30
    while not swf.count_pending_decision_tasks(domain=DOMAIN, taskList={'name': 'deciders'})['count']:
        assert time.monotonic() < deadline, 'the timer did not fire'
        time.sleep(0.2)
    _, events = answer(swf, ('ContinueAsNewWorkflowExecution', {'input': 'next month'}))
    assert events['TimerFired']['timerFiredEventAttributes']['timerId'] == 'reminder', events
    closed = swf.describe_workflow_execution(domain=DOMAIN, execution={'workflowId': 'order-9', 'runId': first})
    assert closed['executionInfo']['closeStatus'] == 'CONTINUED_AS_NEW' and not any(closed['openCounts'].values()), closed
    execution, events = answer(swf, ('StartChildWorkflowExecution', {'workflowId': 'order-9-stock', 'workflowType': WORKFLOW}))
    started = events['WorkflowExecutionStarted']['workflowExecutionStartedEventAttributes']
    assert execution['runId'] != first and started['continuedExecutionRunId'] == first and started['input'] == 'next month', events
    # The child policy TERMINATE closes the child with its parent.
    swf.terminate_workflow_execution(domain=DOMAIN, workflowId='order-9')
    since = {'oldestDate': 0}
    assert swf.count_open_workflow_executions(domain=DOMAIN, startTimeFilter=since)['count'] == 0
    ended = swf.list_closed_workflow_executions(domain=DOMAIN, startTimeFilter=since, closeStatusFilter={'status': 'TERMINATED'})['executionInfos']
    assert sorted(e['execution']['workflowId'] for e in ended) == ['order-9', 'order-9-stock'], ended


def main():
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        team, other = Team(first), Team(second)
        team.start()
        other.start()
        try:
            swf = team.client('swf')
            swf.register_domain(name=DOMAIN, workflowExecutionRetentionPeriodInDays='3')
            swf.register_workflow_type(domain=DOMAIN, name='invoice', version='1', defaultTaskList={'name': 'deciders'},
                defaultExecutionStartToCloseTimeout='600', defaultTaskStartToCloseTimeout='30', defaultChildPolicy='TERMINATE')
            swf.register_activity_type(domain=DOMAIN, name='send', version='1', defaultTaskList={'name': 'workers'},
                defaultTaskStartToCloseTimeout='60', defaultTaskScheduleToStartTimeout='120',
                defaultTaskScheduleToCloseTimeout='300', defaultTaskHeartbeatTimeout='30')
            steps = ['draft', 'review', 'mail']
            run = swf.start_workflow_execution(domain=DOMAIN, workflowId='invoice-7', workflowType=WORKFLOW)['runId']
            run_decider(swf, steps)
            assert run_worker(swf) == 'draft'
            # A decision task is open across the restart.
            decision = swf.poll_for_decision_task(domain=DOMAIN, taskList={'name': 'deciders'})
            team.stop()
            team.start()
            swf = team.client('swf')
            detail = swf.describe_workflow_execution(domain=DOMAIN, execution={'workflowId': 'invoice-7', 'runId': run})
            assert detail['executionInfo']['executionStatus'] == 'OPEN', detail
            swf.respond_decision_task_completed(taskToken=decision['taskToken'], decisions=decide(swf, decision, steps))
            assert run_worker(swf) == 'review'
            run_decider(swf, steps)
            assert run_worker(swf) == 'mail'
            run_decider(swf, steps)
            detail = swf.describe_workflow_execution(domain=DOMAIN, execution={'workflowId': 'invoice-7', 'runId': run})
            assert detail['executionInfo']['closeStatus'] == 'COMPLETED', detail
            history = swf.get_workflow_execution_history(domain=DOMAIN, execution={'workflowId': 'invoice-7', 'runId': run})['events']
            last = history[-1]
            assert last['eventType'] == 'WorkflowExecutionCompleted' and last['workflowExecutionCompletedEventAttributes']['result'] == 'draft,review,mail', last
            # The API reference and the console read the same execution.
            with Reference(team) as reference:
                seen = reference.target('swf', 'DescribeWorkflowExecution', {'domain': DOMAIN, 'execution': {'workflowId': 'invoice-7', 'runId': run}})
                assert seen['executionInfo']['execution'] == {'workflowId': 'invoice-7', 'runId': run} and seen['executionInfo']['closeStatus'] == 'COMPLETED', seen
                with reference.console('Amazon Simple Workflow Service') as page:
                    page.get_by_role('row', name=re.compile(DOMAIN)).get_by_role('radio').click()
                    expect_record(page, {'Workflow ID': 'invoice-7', 'Status': 'CLOSED / COMPLETED'})
            family(team, swf)
            try:
                other.client('swf').describe_domain(name=DOMAIN)
            except ClientError as error:
                assert error.response['Error']['Code'] == 'UnknownResourceFault', error.response
            else:
                raise AssertionError('another team sees this team domain')
        finally:
            team.stop()
            other.stop()
    print('SWF decider and worker completed a three step workflow and a parent with a child across restarts; another team sees none of it.')


if __name__ == '__main__':
    main()
