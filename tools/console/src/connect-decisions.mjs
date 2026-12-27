export function connectDecisionsAdvertised(capabilities) {
  const service = capabilities?.services?.['connect-decisions'];
  return !capabilities?.consoleScope && service?.console === true && service.scope === 'operator'
    && Array.isArray(service.operations)
    && ['ListInstances','ListInsights','UpdateInsight'].every(op => service.operations.includes(op));
}

function check(condition) {
  if (!condition) throw Error('Invalid Connect Decisions data.');
}

const stringMatches = (value, pattern) => typeof value === 'string' && pattern.test(value);
const uuid = value => stringMatches(value, /^[a-f\d]{8}(?:-[a-f\d]{4}){3}-[a-f\d]{12}$/i);
const quantity = value => Number.isInteger(value) && value >= 0 && value <= 1_000_000;

function checkInsight(row) {
  check(stringMatches(row?.sku, /^[a-zA-Z0-9_-]{1,64}$/)
    && stringMatches(row.revision, /^[a-zA-Z0-9_-]{1,128}$/)
    && quantity(row.stock) && quantity(row.target) && row.target > 0
    && row.shortfall === Math.max(0, row.target - row.stock)
    && (row.shortfall === 0 ? row.status === 'Completed'
      : ['NotStarted','InProgress','PendingResolution'].includes(row.status)));
}

// Only these actions can be recorded manually. The stock data decides completion.
export function insightActions(status) {
  return status === 'NotStarted' ? ['Accept','ActionTaken'] : status === 'InProgress' ? ['ActionTaken'] : [];
}

export function connectDecisionsClient(request, region) {
  async function call(signal, path = '', body) {
    signal.throwIfAborted();
    check(stringMatches(region, /^[a-z]{2}(?:-[a-z]+)+-\d+$/));
    const options = {method:'GET', signal, mode:'same-origin', redirect:'error', cache:'no-store'};
    if (body) {
      options.method = 'POST';
      options.headers = {'Content-Type':'application/json'};
      options.body = JSON.stringify(body);
    }
    const response = await request('/_simulator/v1/connect-decisions/' + region + '/instances' + path, options);
    signal.throwIfAborted();
    if (!response.ok) throw Object.assign(Error('Connect Decisions request failed.'), {status:response.status});
    check(response.status === 200);
    const result = await response.json();
    signal.throwIfAborted();
    return result;
  }

  async function instances(signal) {
    const rows = (await call(signal))?.instances;
    check(Array.isArray(rows) && rows.length <= 5
      && rows.every(row => uuid(row?.instanceId) && typeof row.instanceName === 'string' && typeof row.hasDataset === 'boolean')
      && new Set(rows.map(row => row.instanceId)).size === rows.length);
    return rows;
  }

  function instance(id) {
    check(uuid(id));
    const path = '/' + id + '/insights';
    return {
      async list(signal) {
        const rows = (await call(signal, path))?.insights;
        check(Array.isArray(rows) && rows.length <= 100);
        rows.forEach(checkInsight);
        check(new Set(rows.map(row => row.sku)).size === rows.length);
        return rows;
      },
      async update(row, action, signal) {
        checkInsight(row);
        check(insightActions(row.status).includes(action));
        const saved = await call(signal, path + '/' + row.sku, {action, revision:row.revision});
        checkInsight(saved);
        check(saved.sku === row.sku && saved.stock === row.stock && saved.target === row.target
          && saved.revision !== row.revision && saved.status === (action === 'Accept' ? 'InProgress' : 'PendingResolution'));
      },
    };
  }

  return {instances, instance};
}

export async function shortageBoard(client, instanceId, signal) {
  const instances = await client.instances(signal);
  const selected = instances.find(row => row.instanceId === instanceId) ?? instances.find(row => row.hasDataset) ?? instances[0];
  if (!selected?.hasDataset) return {instances, selected};
  const api = client.instance(selected.instanceId);
  try {
    return {instances, selected, api, insights:await api.list(signal)};
  } catch (error) {
    signal.throwIfAborted();
    // A bad dataset in one instance must not hide the instance picker.
    return {instances, selected, error};
  }
}
