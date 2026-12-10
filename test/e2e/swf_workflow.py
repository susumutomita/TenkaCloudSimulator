"""Drive a decider and an activity worker through SWF against the built binary.

The decider and worker are ordinary boto3 polling loops. The simulator process
is stopped and started again between the two halves of the workflow, and a
second team's process (its own database and token authority) must not see the
first team's domain. Run by hand: python3 -B test/e2e/swf_workflow.py
"""
import tempfile

from botocore.exceptions import ClientError
from aws_catalog import Team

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
            try:
                other.client('swf').describe_domain(name=DOMAIN)
            except ClientError as error:
                assert error.response['Error']['Code'] == 'UnknownResourceFault', error.response
            else:
                raise AssertionError('another team sees this team domain')
        finally:
            team.stop()
            other.stop()
    print('SWF decider and worker completed a three step workflow across a restart; another team sees none of it.')


if __name__ == '__main__':
    main()
