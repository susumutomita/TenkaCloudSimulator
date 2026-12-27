// Native devops-agent REST JSON calls. Local spaces, tasks and executions use UUIDs.
export const validId = value => typeof value === 'string' && /^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$/.test(value);
export const validAlarm = value => typeof value === 'string' && /^[ -~]{1,255}$/.test(value) && !!value.trim();

function check(ok) {
  if (!ok) throw Error('Invalid investigation data.');
}

function journal(records, task, prefix) {
  check(Array.isArray(records) && records.length === 2 && records.every(record =>
    record?.agentSpaceId === task.agentSpaceId && record.executionId === task.executionId
    && typeof record.recordId === 'string' && record.recordId));
  const [observation, conclusion] = records;
  check(observation.recordType === 'EVIDENCE' && conclusion.recordType === 'FINDING'
    && observation.recordId !== conclusion.recordId);
  const evidence = observation.content, finding = conclusion.content;
  check(typeof evidence?.alarmArn === 'string' && evidence.alarmArn.startsWith(prefix)
    && validAlarm(evidence.alarmArn.slice(prefix.length)) && task.description === 'Investigate ' + evidence.alarmArn
    && [evidence.namespace,evidence.metricName,evidence.statistic,evidence.unit].every(name => typeof name === 'string' && name)
    && [evidence.start,evidence.end].every(time => typeof time === 'string' && time.endsWith('Z'))
    && Date.parse(evidence.end) - Date.parse(evidence.start) === 60000
    && Number.isSafeInteger(evidence.sampleCount) && evidence.sampleCount >= 0);
  check(Number.isFinite(finding?.threshold)
    && ['GreaterThanThreshold','GreaterThanOrEqualToThreshold','LessThanThreshold','LessThanOrEqualToThreshold'].includes(finding.comparisonOperator));
  check(evidence.sampleCount === 0
    ? evidence.value === null && finding.state === 'INSUFFICIENT_DATA'
    : Number.isFinite(evidence.value) && ['OK','ALARM'].includes(finding.state));
  return {task, evidence, finding};
}

export function investigationClient(request, region) {
  const prefix = 'arn:aws:cloudwatch:' + region + ':000000000000:alarm:';
  async function call(signal, path, body, status = 200) {
    signal.throwIfAborted();
    const headers = {'X-Simulator-Region':region, 'X-Simulator-Service':'aidevops'};
    const options = {method:'GET', headers, signal, mode:'same-origin', redirect:'error', cache:'no-store'};
    if (body) {
      options.method = 'POST';
      headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify(body);
    }
    const response = await request(path, options);
    signal.throwIfAborted();
    if (!response.ok) throw Object.assign(Error('Investigation request failed.'), {status:response.status});
    check(response.status === status);
    const output = await response.json();
    signal.throwIfAborted();
    return output;
  }

  // Retry an unconfirmed write with its original token. A confirmed creation
  // remains available by task ID even if the caller cannot read its journal.
  let pending;
  async function task(signal, space, {taskId, alarm}) {
    check(validId(space));
    const path = '/backlog/agent-space/' + space + '/tasks';
    if (taskId !== undefined) {
      check(validId(taskId));
      const {task} = await call(signal, path + '/' + taskId);
      check(task?.agentSpaceId === space && task.taskId === taskId);
      return task;
    }
    check(validAlarm(alarm));
    const description = 'Investigate ' + prefix + alarm;
    if (pending?.space !== space || pending.description !== description) {
      pending = {space, description, token:crypto.randomUUID()};
    }
    const {task} = await call(signal, path, {
      taskType:'INVESTIGATION', title:'Investigate ' + alarm, priority:'MEDIUM', description, clientToken:pending.token,
    }, 201);
    check(task?.agentSpaceId === space && validId(task.taskId) && task.description === description);
    pending = undefined;
    return task;
  }

  async function results(signal, task) {
    check(validId(task?.agentSpaceId) && validId(task.taskId));
    if (['PENDING_START','CANCELED'].includes(task.status) && !task.executionId) return {task};
    check(task.taskType === 'INVESTIGATION' && task.status === 'COMPLETED' && validId(task.executionId));
    const path = '/journal/agent-space/' + task.agentSpaceId;
    const page = await call(signal, path + '/executions', {taskId:task.taskId});
    const execution = page.executions?.[0];
    check(Array.isArray(page.executions) && page.executions.length === 1 && !page.nextToken
      && execution?.agentSpaceId === task.agentSpaceId && execution.executionId === task.executionId
      && execution.agentSubTask === 'CloudWatchAlarm' && execution.executionStatus === 'STOPPED');
    // The bounded investigation always fits in the default 100-record page.
    const log = await call(signal, path + '/journalRecords', {executionId:execution.executionId, order:'ASC'});
    check(!log.nextToken);
    return journal(log.records, task, prefix);
  }
  return {task, results};
}
