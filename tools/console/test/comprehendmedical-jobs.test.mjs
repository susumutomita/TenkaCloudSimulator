import assert from 'node:assert/strict';
import test from 'node:test';
import {MedicalJobsView, errorMessage, formatTime, medicalCall, medicalJobs, medicalOperations, medicalPanel, readBody, startInput, validBucket, validJobName, validKey, validRole} from '../src/comprehendmedical-jobs.mjs';

const role = 'arn:aws:iam::000000000000:role/comprehend-medical';

// A fake request whose answers the test releases one by one, in any order.
function deferred() {
  const pending = [];
  const request = (path, init) => new Promise(resolve => {
    const operation = init.headers['X-Amz-Target'].split('.')[1];
    pending.push({operation, input: JSON.parse(init.body), headers: init.headers,
      answer: (body, status = 200) => resolve({ok: status < 400, status, text: async () => typeof body === 'string' ? body : JSON.stringify(body)})});
  });
  return {request, pending};
}

const tick = () => new Promise(resolve => setTimeout(resolve, 0));
const job = (JobId, extra) => ({JobId, JobStatus: 'FAILED', SubmitTime: 1793966400.123, ...extra});

test('the panel needs the model and every operation it calls', () => {
  const service = {model: 'comprehendmedical', operations: [...medicalOperations, 'StopPHIDetectionJob']};
  assert.equal(medicalPanel(service), true);
  for (const operation of medicalOperations) assert.equal(medicalPanel({...service, operations: service.operations.filter(name => name !== operation)}), false, operation);
  assert.equal(medicalPanel({...service, model: 'comprehend'}), false);
  assert.equal(medicalPanel(undefined), false);
});

test('inputs follow the official patterns and the guidelines', () => {
  for (const good of ['abc', 'a.b-c_9.', 'x'.repeat(63)]) assert.equal(validBucket(good), true, good);
  for (const bad of ['ab', 'Upper', 'has space', 'k@x', 'x'.repeat(64), undefined]) assert.equal(validBucket(bad), false, String(bad));
  assert.equal(validKey('in/notes/'), true);
  assert.equal(validKey('a//b'), false);
  assert.equal(validKey('x'.repeat(1025)), false);
  assert.equal(validRole(role), true);
  for (const bad of ['arn:aws:iam::000000000000:user/u', 'arn:aws:iam::0:role/r', 'role']) assert.equal(validRole(bad), false, bad);
  assert.equal(validJobName(''), true);
  assert.equal(validJobName('Notes 2026: batch/1 =+-%@'), true);
  assert.equal(validJobName('name#1'), false);
  assert.deepEqual(startInput({inputBucket: 'notes', inputKey: '', outputBucket: 'results', outputKey: 'out/', roleArn: role, name: ''}),
    {InputDataConfig: {S3Bucket: 'notes'}, OutputDataConfig: {S3Bucket: 'results', S3Key: 'out/'}, DataAccessRoleArn: role, LanguageCode: 'en'});
  assert.throws(() => startInput({inputBucket: 'notes', inputKey: 'a//b', outputBucket: 'results', roleArn: role}), /S3 key/);
  assert.throws(() => startInput({inputBucket: 'Notes', outputBucket: 'results', roleArn: role}), /bucket/);
  assert.equal(formatTime(1793966400.123), '2026-11-06T12:00:00.123Z');
  assert.equal(formatTime(undefined), '-');
});

test('a call is a JSON 1.1 target request for the Region; an empty body is an empty answer', async () => {
  assert.deepEqual(readBody(''), {});
  assert.deepEqual(readBody('[1]'), {unreadable: true});
  assert.equal(errorMessage(400, readBody('{"__type":"InvalidRequestException","Message":"No."}')), 'No.');
  assert.equal(errorMessage(502, readBody('<html>')), 'HTTP 502');
  const {request, pending} = deferred();
  const call = medicalCall(request, 'us-west-2', 'StopPHIDetectionJob', {JobId: 'x'});
  pending[0].answer('', 204);
  assert.deepEqual(await call, {});
  assert.equal(pending[0].headers['X-Amz-Target'], 'ComprehendMedical_20181030.StopPHIDetectionJob');
  assert.equal(pending[0].headers['X-Simulator-Region'], 'us-west-2');
  const refused = medicalCall(request, 'us-east-1', 'StopPHIDetectionJob', {});
  pending[1].answer({__type: 'InvalidRequestException', Message: 'Job is FAILED.'}, 400);
  await assert.rejects(refused, /Job is FAILED\./);
});

test('a list follows every NextToken, including twice, and stops when none is returned', async () => {
  const {request, pending} = deferred();
  const listing = medicalJobs(request, 'us-east-1', 'PHIDetection');
  await tick();
  assert.equal(pending[0].operation, 'ListPHIDetectionJobs');
  assert.deepEqual(pending[0].input, {});
  pending[0].answer({ComprehendMedicalAsyncJobPropertiesList: [job('a')], NextToken: 't1'});
  await tick();
  assert.deepEqual(pending[1].input, {NextToken: 't1'});
  pending[1].answer({ComprehendMedicalAsyncJobPropertiesList: [job('b')], NextToken: 't2'});
  await tick();
  assert.deepEqual(pending[2].input, {NextToken: 't2'});
  pending[2].answer({ComprehendMedicalAsyncJobPropertiesList: [job('c')]});
  assert.deepEqual((await listing).map(item => item.JobId), ['a', 'b', 'c']);
  const broken = deferred();
  const failed = medicalJobs(broken.request, 'us-east-1', 'PHIDetection');
  await tick();
  broken.pending[0].answer({});
  await assert.rejects(failed, /Unexpected ListPHIDetectionJobs response/);
});

test('a list for the previous job type that answers last is dropped', async () => {
  const {request, pending} = deferred();
  const view = new MedicalJobsView(request, 'us-east-1');
  view.load();
  await tick();
  view.selectType('RxNormInference');
  await tick();
  assert.deepEqual(pending.map(p => p.operation), ['ListEntitiesDetectionV2Jobs', 'ListRxNormInferenceJobs']);
  pending[1].answer({ComprehendMedicalAsyncJobPropertiesList: [job('rx')]});
  await tick();
  pending[0].answer({ComprehendMedicalAsyncJobPropertiesList: [job('old')]});
  await tick();
  assert.equal(view.state.type, 'RxNormInference');
  assert.deepEqual(view.state.jobs.map(item => item.JobId), ['rx']);
  // A failure of the previous type's list is dropped too.
  view.selectType('PHIDetection');
  await tick();
  view.selectType('SNOMEDCTInference');
  await tick();
  pending[3].answer({ComprehendMedicalAsyncJobPropertiesList: []});
  await tick();
  pending[2].answer({Message: 'old failure'}, 400);
  await tick();
  assert.equal(view.state.listError, null);
  assert.deepEqual(view.state.jobs, []);
});

test('changing the job type clears the detail and drops a describe that answers later', async () => {
  const {request, pending} = deferred();
  const view = new MedicalJobsView(request, 'us-east-1');
  view.load();
  await tick();
  pending[0].answer({ComprehendMedicalAsyncJobPropertiesList: [job('a')]});
  await tick();
  view.selectJob('a');
  await tick();
  assert.equal(pending[1].operation, 'DescribeEntitiesDetectionV2Job');
  view.selectType('PHIDetection');
  assert.equal(view.state.jobId, null);
  assert.equal(view.state.detail, null);
  pending[1].answer({ComprehendMedicalAsyncJobProperties: job('a')});
  await tick();
  assert.equal(view.state.detail, null);
  assert.equal(view.state.jobId, null);
});

test('selecting another job drops the earlier job detail when it answers last', async () => {
  const {request, pending} = deferred();
  const view = new MedicalJobsView(request, 'us-east-1');
  view.selectJob('a');
  view.selectJob('b');
  await tick();
  pending[1].answer({ComprehendMedicalAsyncJobProperties: job('b', {Message: 'second'})});
  await tick();
  pending[0].answer({ComprehendMedicalAsyncJobProperties: job('a', {Message: 'first'})});
  await tick();
  assert.equal(view.state.jobId, 'b');
  assert.equal(view.state.detail.Message, 'second');
  // An earlier job's failure does not replace the current detail either.
  view.selectJob('c');
  view.selectJob('b');
  await tick();
  pending[3].answer({ComprehendMedicalAsyncJobProperties: job('b')});
  await tick();
  pending[2].answer({Message: 'gone'}, 400);
  await tick();
  assert.equal(view.state.detailError, null);
  assert.equal(view.state.detail.JobId, 'b');
});

test('each section keeps its own error and a start reloads the list of its type', async () => {
  const {request, pending} = deferred();
  const view = new MedicalJobsView(request, 'us-east-1');
  view.load();
  await tick();
  pending[0].answer({Message: 'list denied'}, 403);
  await tick();
  assert.equal(view.state.listError, 'list denied');
  const form = {inputBucket: 'notes', inputKey: 'in/', outputBucket: 'results', outputKey: '', roleArn: role, name: 'n'};
  const refused = view.start(form);
  await tick();
  pending[1].answer({Message: 'start denied'}, 403);
  await refused;
  assert.equal(view.state.startError, 'start denied');
  assert.equal(view.state.listError, 'list denied');
  const started = view.start(form);
  await tick();
  assert.equal(pending[2].operation, 'StartEntitiesDetectionV2Job');
  assert.deepEqual(pending[2].input.InputDataConfig, {S3Bucket: 'notes', S3Key: 'in/'});
  pending[2].answer({JobId: 'new'});
  await tick();
  assert.equal(pending[3].operation, 'ListEntitiesDetectionV2Jobs');
  pending[3].answer({ComprehendMedicalAsyncJobPropertiesList: [job('new')]});
  await started;
  assert.equal(view.state.started, 'new');
  assert.equal(view.state.startError, null);
  assert.equal(view.state.listError, null);
  assert.deepEqual(view.state.jobs.map(item => item.JobId), ['new']);
  assert.equal(view.state.starting, false);
});

test('a start that answers after dispose reports nothing and requests no reload', async () => {
  const form = {inputBucket: 'notes', inputKey: '', outputBucket: 'results', outputKey: '', roleArn: role, name: ''};
  for (const answer of [[{JobId: 'late'}, 200], [{Message: 'start denied'}, 403]]) {
    const {request, pending} = deferred();
    const reported = [];
    const view = new MedicalJobsView(request, 'us-east-1', state => reported.push(state));
    const loading = view.load();
    await tick();
    pending[0].answer({ComprehendMedicalAsyncJobPropertiesList: []});
    await loading;
    view.start(form);
    await tick();
    assert.equal(pending[1].operation, 'StartEntitiesDetectionV2Job');
    assert.equal(reported.at(-1).starting, true);
    const before = reported.length;
    view.dispose();
    pending[1].answer(...answer);
    await tick();
    await tick();
    assert.equal(reported.length, before, 'notify ran after dispose');
    assert.equal(pending.length, 2, 'a request was sent after dispose');
  }
});
