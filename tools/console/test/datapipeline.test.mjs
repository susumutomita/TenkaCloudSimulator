import assert from 'node:assert/strict';
import {test} from 'node:test';
import {selectWhenIdle} from '../src/idle-selection.mjs';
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

// The panel as far as its selection goes: the one-at-a-time runner of
// datapipeline.jsx, a detail load that answers when the test lets it, the
// table's selection handler and Save.
function selectionModel(definitions) {
  const active = {current: null};
  const screen = {chosen: [], text: ''};
  const shown = [], sent = [], waiting = new Map();
  const show = change => {Object.assign(screen, change); shown.push({id: screen.chosen[0]?.id, text: screen.text});};
  async function run(work) {
    if (active.current) return;
    const mine = active.current = {};
    try {await work();} finally {if (active.current === mine) active.current = null;}
  }
  const loadDetail = async id => {
    await new Promise(answer => waiting.set(id, answer));
    show({text: definitionText(definitions[id])});
  };
  return {screen, shown, sent, waiting,
    select: items => selectWhenIdle(active, items, next => show({chosen: next, text: ''}), item => run(() => loadDetail(item.id))),
    save: () => run(async () => {sent.push({pipelineId: screen.chosen[0].id, pipelineObjects: parseDefinition(screen.text)});}),
    answer: async id => {waiting.get(id)(); waiting.delete(id); await new Promise(setImmediate);}};
}

test('the selection stays while a detail load runs, so no definition is shown or saved under another pipeline', async () => {
  const definitions = {'df-A': [{id: 'Default', name: 'A', fields: []}], 'df-B': [{id: 'Default', name: 'B', fields: []}]};
  const a = {id: 'df-A'}, b = {id: 'df-B'};
  const own = state => state.text === '' || state.text === definitionText(definitions[state.id]);
  const panel = selectionModel(definitions);
  assert.equal(panel.select([a]), true);
  assert.deepEqual(panel.screen, {chosen: [a], text: ''});
  // B is clicked before A's definition has answered. The runner would drop
  // B's load, so the selection does not move and nothing is started for B.
  assert.equal(panel.select([b]), false);
  assert.deepEqual(panel.screen, {chosen: [a], text: ''});
  assert.deepEqual([...panel.waiting.keys()], ['df-A']);
  await panel.answer('df-A');
  assert.deepEqual(panel.screen, {chosen: [a], text: definitionText(definitions['df-A'])});
  await panel.save();
  // Once the load has ended the selection moves and B gets its own definition.
  assert.equal(panel.select([b]), true);
  assert.deepEqual(panel.screen, {chosen: [b], text: ''});
  await panel.answer('df-B');
  await panel.save();
  assert.deepEqual(panel.sent, [{pipelineId: 'df-A', pipelineObjects: definitions['df-A']}, {pipelineId: 'df-B', pipelineObjects: definitions['df-B']}]);
  // Nothing the screen passed through held a definition under a pipeline it does not belong to.
  for (const state of panel.shown) assert.ok(own(state), JSON.stringify(state));
  // Clearing the selection empties the editor and loads nothing.
  assert.equal(panel.select([]), true);
  assert.deepEqual(panel.screen, {chosen: [], text: ''});
  assert.equal(panel.waiting.size, 0);
});
