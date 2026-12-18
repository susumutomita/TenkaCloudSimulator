// Request helpers and the view state of the Amazon Athena query panel. The
// state lives here, outside React, so the unit test can resolve requests in
// any order.
export const TARGET = 'AmazonAthena.';
export const WORKGROUP = /^[a-zA-Z0-9._-]{1,128}$/;
export const SAMPLE_QUERY = "SELECT product, quantity FROM SimulatorLocal.demo.sales WHERE region = 'tokyo' ORDER BY quantity DESC";
export const PAGE_SIZE = 10;

// An empty body is an empty object, never a crash.
export function parseBody(raw) {
  const value = String(raw ?? '').trim();
  return value ? JSON.parse(value) : {};
}

export async function call(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, headers: {'Content-Type': 'application/x-amz-json-1.1',
    'X-Amz-Target': TARGET + operation, 'X-Simulator-Service': 'athena', 'X-Simulator-Region': region}, body: JSON.stringify(input)});
  const body = parseBody(await response.text());
  if (!response.ok) throw Error(body.Message || body.message || 'HTTP ' + response.status);
  return body;
}

// Returns {body} for StartQueryExecution, or {error} naming the first problem.
export function startBody(group, statement) {
  if (!WORKGROUP.test(String(group ?? ''))) return {error: 'Show a workgroup first.'};
  const text = String(statement ?? '');
  if (!text.trim()) return {error: 'Enter a SELECT statement.'};
  return {body: {WorkGroup: group, QueryString: text}};
}

// JSON protocol timestamps are epoch seconds.
export function when(seconds) {
  return typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(Math.round(seconds * 1000)).toISOString() : '';
}

export function executionRow(execution) {
  const status = execution.Status || {};
  return {id: execution.QueryExecutionId, state: status.State || '', submitted: when(status.SubmissionDateTime), completed: when(status.CompletionDateTime),
    reason: status.StateChangeReason || '', query: execution.Query || ''};
}

// Splits GetQueryResults pages into column names and data rows. The first row
// of the first page is the header row and is not data.
export function resultTable(pages) {
  const columns = (pages[0]?.ResultSet?.ResultSetMetadata?.ColumnInfo || []).map(c => c.Name);
  const rows = pages.flatMap(page => (page.ResultSet?.Rows || []).map(row => (row.Data || []).map(d => d.VarCharValue ?? '')));
  return {columns, rows: rows.slice(1)};
}

const emptyList = () => ({items: [], error: '', loading: false, page: 0, tokens: [undefined]});
const emptyDetail = () => ({id: '', execution: null, table: null, error: '', loading: false});

// createQueries keeps three independent sections: the execution list of the
// shown workgroup, the opened execution, and the start form. Each has its own
// error and its own in-flight request; a response for a selection that is no
// longer current is dropped.
export function createQueries({request, region, onChange = () => {}}) {
  const state = {group: '', list: emptyList(), detail: emptyDetail(), start: {error: '', message: '', busy: false}, stop: {error: '', busy: false}};
  let listRun = null, detailRun = null;
  const emit = () => onChange(snapshot());
  const snapshot = () => JSON.parse(JSON.stringify(state));
  const failed = error => error?.name !== 'AbortError';

  async function loadPage(page) {
    listRun?.abort();
    const run = listRun = new AbortController();
    const group = state.group;
    state.list = {...state.list, loading: true, error: ''};
    emit();
    try {
      const input = {WorkGroup: group, MaxResults: PAGE_SIZE};
      if (state.list.tokens[page]) input.NextToken = state.list.tokens[page];
      const listed = await call(request, region, 'ListQueryExecutions', input, run.signal);
      const items = [];
      for (const id of listed.QueryExecutionIds || []) {
        try {
          const detail = await call(request, region, 'GetQueryExecution', {QueryExecutionId: id}, run.signal);
          items.push(executionRow(detail.QueryExecution || {QueryExecutionId: id}));
        } catch (error) {
          if (!failed(error) || listRun !== run) return;
          items.push({...executionRow({QueryExecutionId: id}), error: error.message});
        }
      }
      if (listRun !== run || state.group !== group) return;
      const tokens = state.list.tokens.slice(0, page + 1);
      if (listed.NextToken) tokens[page + 1] = listed.NextToken;
      state.list = {items, error: '', loading: false, page, tokens};
    } catch (error) {
      if (listRun !== run || state.group !== group || !failed(error)) return;
      state.list = {...state.list, items: [], loading: false, error: error.message};
    }
    emit();
  }

  async function loadDetail(id) {
    detailRun?.abort();
    const run = detailRun = new AbortController();
    state.detail = {...emptyDetail(), id, loading: true};
    state.stop = {error: '', busy: false};
    emit();
    let row = null;
    try {
      const execution = (await call(request, region, 'GetQueryExecution', {QueryExecutionId: id}, run.signal)).QueryExecution;
      row = executionRow(execution || {QueryExecutionId: id});
      let table = null;
      if (execution?.Status?.State === 'SUCCEEDED') {
        const pages = [];
        let token;
        do {
          const input = {QueryExecutionId: id};
          if (token) input.NextToken = token;
          const page = await call(request, region, 'GetQueryResults', input, run.signal);
          pages.push(page);
          token = page.NextToken;
        } while (token);
        table = resultTable(pages);
      }
      if (detailRun !== run || state.detail.id !== id) return;
      state.detail = {id, execution: row, table, error: '', loading: false};
    } catch (error) {
      if (detailRun !== run || state.detail.id !== id || !failed(error)) return;
      state.detail = {...emptyDetail(), id, execution: row, error: error.message};
    }
    emit();
  }

  return {
    snapshot,
    // showGroup changes the selection: the previous list and the opened
    // execution belong to the old workgroup and are cleared at once.
    showGroup(name) {
      const group = String(name ?? '').trim();
      detailRun?.abort();
      detailRun = null;
      state.group = WORKGROUP.test(group) ? group : '';
      state.list = emptyList();
      state.detail = emptyDetail();
      state.start = {error: '', message: '', busy: false};
      state.stop = {error: '', busy: false};
      if (!state.group) {
        listRun?.abort();
        listRun = null;
        state.list.error = 'Enter a workgroup name of letters, digits, dots, hyphens and underscores.';
        emit();
        return Promise.resolve();
      }
      return loadPage(0);
    },
    refresh: () => state.group ? loadPage(state.list.page) : Promise.resolve(),
    next: () => state.list.tokens[state.list.page + 1] ? loadPage(state.list.page + 1) : Promise.resolve(),
    previous: () => state.list.page > 0 ? loadPage(state.list.page - 1) : Promise.resolve(),
    open: id => loadDetail(id),
    async start(statement) {
      if (state.start.busy) return;
      const group = state.group;
      const parsed = startBody(group, statement);
      if (parsed.error) { state.start = {error: parsed.error, message: '', busy: false}; emit(); return; }
      state.start = {error: '', message: '', busy: true};
      emit();
      try {
        const started = await call(request, region, 'StartQueryExecution', parsed.body);
        // The write happened in the workgroup it was sent to; report it only there.
        if (state.group !== group) return;
        state.start = {error: '', message: started.QueryExecutionId, busy: false};
        emit();
        await loadPage(0);
      } catch (error) {
        if (state.group !== group) return;
        state.start = {error: error.message, message: '', busy: false};
        emit();
      }
    },
    async stop() {
      const id = state.detail.id;
      if (!id || state.stop.busy || state.detail.loading) return;
      state.stop = {error: '', busy: true};
      emit();
      try {
        await call(request, region, 'StopQueryExecution', {QueryExecutionId: id});
        if (state.detail.id !== id) return;
        state.stop = {error: '', busy: false};
        await Promise.all([loadDetail(id), state.group ? loadPage(state.list.page) : null]);
      } catch (error) {
        if (state.detail.id !== id) return;
        state.stop = {error: error.message, busy: false};
        emit();
      }
    },
    dispose() { listRun?.abort(); detailRun?.abort(); listRun = detailRun = null; },
  };
}
