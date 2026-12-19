import assert from 'node:assert/strict';
import {test} from 'node:test';
import {find, loadPanel, text} from './panel-harness.mjs';
import {batches, collectPages, definitionText, errorText, fieldValue, operationRequest, parseBody, parseDefinition, pipelineRows, runRows, stateType, validationLines} from '../src/datapipeline.mjs';

test('an empty or 204 body parses to an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('  \n'), {});
  assert.deepEqual(parseBody(undefined), {});
  assert.throws(() => parseBody('[1]'));
});

test('a failure reports the service message or the status', () => {
  assert.equal(errorText(400, {message: 'bad'}), 'bad');
  assert.equal(errorText(403, {}), 'HTTP 403');
});

test('an operation is sent as the signed JSON 1.1 target with its Region', () => {
  const {path, options} = operationRequest('ListPipelines', 'ap-northeast-1', {marker: 'm'});
  assert.equal(path, '/');
  assert.equal(options.headers['X-Amz-Target'], 'DataPipeline.ListPipelines');
  assert.equal(options.headers['X-Simulator-Region'], 'ap-northeast-1');
  assert.equal(options.body, '{"marker":"m"}');
});

test('pages are followed from a tokenless first request until the service stops', async () => {
  const sent = [];
  const pages = [{pipelineIdList: [{id: 'a', name: 'A'}], hasMoreResults: true, marker: 'm1'},
    {pipelineIdList: [{id: 'b', name: 'B'}], hasMoreResults: true, marker: 'm2'},
    {pipelineIdList: [{id: 'c', name: 'C'}], hasMoreResults: false}];
  const {pages: got, truncated} = await collectPages(async marker => {sent.push(marker); return pages[sent.length - 1];});
  assert.deepEqual(sent, [undefined, 'm1', 'm2']);
  assert.equal(truncated, false);
  const rows = pipelineRows(got, [{pipelineDescriptionList: [{pipelineId: 'b', fields: [{key: '@pipelineState', stringValue: 'SCHEDULED'}]}]}]);
  assert.deepEqual(rows.map(r => [r.id, r.state]), [['a', ''], ['b', 'SCHEDULED'], ['c', '']]);
});

test('page collection stops at its bound and says more exist', async () => {
  const {pages, truncated} = await collectPages(async () => ({hasMoreResults: true, marker: 'again'}), 3);
  assert.equal(pages.length, 3);
  assert.equal(truncated, true);
});

test('ids are described in batches of 25', () => {
  const sizes = batches(Array.from({length: 60}, (_, i) => i)).map(b => b.length);
  assert.deepEqual(sizes, [25, 25, 10]);
  assert.deepEqual(batches([]), []);
});

test('run rows read status and times from the described instances', () => {
  const rows = runRows([{pipelineObjects: [{id: '@Copy_run1', fields: [
    {key: '@status', stringValue: 'FINISHED'}, {key: '@scheduledStartTime', stringValue: '2026-12-10T12:00:02'},
    {key: '@componentParent', refValue: 'Copy'}]}]}]);
  assert.deepEqual(rows, [{id: '@Copy_run1', status: 'FINISHED', scheduled: '2026-12-10T12:00:02', ended: '', error: ''}]);
  assert.equal(fieldValue([{key: 'x', refValue: 'Copy'}], 'x'), 'Copy');
  assert.equal(fieldValue(undefined, 'x'), '');
});

test('validation lines name the object and keep errors apart from warnings', () => {
  assert.deepEqual(validationLines({validationErrors: [{id: 'Copy', errors: ['bad']}, {errors: ['global']}], validationWarnings: [{id: 'In', warnings: ['hm']}]}),
    ['Error in Copy: bad', 'Error: global', 'Warning in In: hm']);
  assert.deepEqual(validationLines({}), []);
});

test('definitions round-trip through the editor text and must be lists', () => {
  const objects = [{id: 'Default', name: 'Default', fields: []}];
  assert.deepEqual(parseDefinition(definitionText(objects)), objects);
  assert.equal(definitionText(undefined), '[]');
  assert.throws(() => parseDefinition('{}'));
  assert.throws(() => parseDefinition('nope'));
});

test('states map to indicator types', () => {
  assert.equal(stateType('FAILED'), 'error');
  assert.equal(stateType('CANCELED'), 'stopped');
  assert.equal(stateType('DEACTIVATING'), 'in-progress');
  assert.equal(stateType(''), 'pending');
});

test('a failed run shows the errorMessage of its own attempt only', () => {
  const instances = [{pipelineObjects: [
    {id: '@Copy_run1', fields: [{key: '@status', stringValue: 'FAILED'}]},
    {id: '@Copy_run2', fields: [{key: '@status', stringValue: 'FINISHED'}]}]}];
  const attempts = [{pipelineObjects: [{id: '@Copy_run1_Attempt=1', fields: [
    {key: '@instanceParent', refValue: '@Copy_run1'}, {key: 'errorMessage', stringValue: 'The input object does not exist.'}]}]}];
  const rows = runRows(instances, attempts);
  assert.equal(rows[0].error, 'The input object does not exist.');
  assert.equal(rows[1].error, '');
  assert.equal(runRows(instances)[0].error, '');
});

// The pipelines a Data Pipeline service lists, answering GetPipelineDefinition
// only when the test releases it, and recording every operation sent.
function pipelineService(definitions) {
  const sent = [], held = new Map();
  const answer = body => ({ok: true, status: 200, text: async () => JSON.stringify(body)});
  const request = async (path, options) => {
    assert.equal(path, '/');
    const operation = options.headers['X-Amz-Target'].replace(/^DataPipeline\./, ''), input = JSON.parse(options.body);
    sent.push({operation, input});
    switch (operation) {
    case 'ListPipelines': return answer({pipelineIdList: Object.keys(definitions).map(id => ({id, name: id})), hasMoreResults: false});
    case 'DescribePipelines': return answer({pipelineDescriptionList: input.pipelineIds.map(id => ({pipelineId: id, name: id, fields: [{key: '@pipelineState', stringValue: 'PENDING'}]}))});
    case 'GetPipelineDefinition':
      await new Promise(release => held.set(input.pipelineId, release));
      return answer({pipelineObjects: definitions[input.pipelineId]});
    case 'QueryObjects': return answer({ids: [], hasMoreResults: false});
    case 'PutPipelineDefinition': return answer({errored: false});
    default: return assert.fail('unexpected ' + operation);
    }
  };
  return {request, sent, held, sentOf: operation => sent.filter(s => s.operation === operation).map(s => s.input)};
}

test('the Data Pipeline panel keeps its selection while a detail load runs, so no definition is shown or saved under another pipeline', async () => {
  const definitions = {'df-A': [{id: 'Default', name: 'A', fields: []}], 'df-B': [{id: 'Default', name: 'B', fields: []}]};
  const service = pipelineService(definitions);
  const panel = (await loadPanel('src/datapipeline.jsx'))({region: 'us-east-1', request: service.request, onPending: () => {}});
  panel.render();
  await panel.settle();
  let tree = panel.render();
  const table = () => find(tree, 'table')[0];
  const editor = () => find(tree, 'textarea')[0];
  const choose = items => {table().props.onSelectionChange({detail: {selectedItems: items}}); tree = panel.render();};
  const release = async id => {service.held.get(id)(); service.held.delete(id); await panel.settle(); tree = panel.render();};
  const [a, b] = table().props.items;
  assert.deepEqual([a.id, b.id], ['df-A', 'df-B']);
  assert.equal(table().props.isItemDisabled(b), false);
  choose([a]);
  assert.deepEqual(table().props.selectedItems, [a]);
  assert.equal(editor().props.value, '');
  // While A's definition loads the rows are disabled, and a click on B that
  // reaches the table anyway neither moves the selection nor starts a load.
  assert.equal(table().props.isItemDisabled(b), true);
  choose([b]);
  assert.deepEqual(table().props.selectedItems, [a]);
  assert.deepEqual([...service.held.keys()], ['df-A']);
  await release('df-A');
  assert.deepEqual(table().props.selectedItems, [a]);
  assert.equal(editor().props.value, definitionText(definitions['df-A']));
  assert.equal(table().props.isItemDisabled(b), false);
  // Once the load has ended the selection moves and B gets its own definition.
  choose([b]);
  assert.deepEqual(table().props.selectedItems, [b]);
  assert.equal(editor().props.value, '');
  await release('df-B');
  assert.equal(editor().props.value, definitionText(definitions['df-B']));
  find(tree, 'button').find(button => text(button) === 'Save definition').props.onClick();
  await panel.settle();
  await release('df-B');
  assert.deepEqual(service.sentOf('PutPipelineDefinition'), [{pipelineId: 'df-B', pipelineObjects: definitions['df-B']}]);
  assert.deepEqual(service.sentOf('GetPipelineDefinition').map(input => input.pipelineId), ['df-A', 'df-B', 'df-B']);
  // Clearing the selection removes the editor and loads nothing.
  choose([]);
  assert.deepEqual(table().props.selectedItems, []);
  assert.equal(find(tree, 'textarea').length, 0);
  assert.equal(service.held.size, 0);
});
