// Only the four network configuration resources of Sakura IaaS. The host
// request authenticates the caller, the public Basic marker selects Sakura.
const marker = 'Basic ' + btoa('TCSIMSAKURA:dummy-local-only');
const endpointPattern = /^\/_simulator\/providers\/sakura\/cloud\/zone\/([a-z0-9][a-z0-9-]{0,31})\/api\/cloud\/1\.1$/;
const kinds = new Map([
  ['switch', {one: 'Switch', many: 'Switches', limit: 20, links: ['bridge']}],
  ['bridge', {one: 'Bridge', many: 'Bridges', limit: 4}],
  ['interface', {one: 'Interface', many: 'Interfaces', limit: 1000, links: ['switch', 'packetfilter']}],
  ['packetfilter', {one: 'PacketFilter', many: 'PacketFilters', limit: 100}],
]);

export function sakuraNetworkEndpoint(capabilities) {
  const scope = capabilities?.sakuraNetwork;
  return Array.isArray(capabilities?.providers) && capabilities.providers.includes('sakura') && !capabilities.consoleScope &&
    scope?.console === true && scope.service === 'IaaS network and shared resource configuration' && scope.apiVersion === '1.1' &&
    Array.isArray(scope.resources) && [...kinds.keys()].every(kind => scope.resources.includes(kind)) &&
    typeof scope.endpoint === 'string' && typeof scope.zone === 'string' &&
    endpointPattern.exec(scope.endpoint)?.[1] === scope.zone ? scope.endpoint : null;
}

function check(ok) {
  if (!ok) throw new Error('Invalid Sakura network configuration');
}

function resourceID(id) {
  check(typeof id === 'string' && /^[1-9]\d{0,18}$/.test(id) && (id.length < 19 || id <= '9223372036854775807'));
  return id;
}

function text(value, max, min = 0) {
  check(typeof value === 'string' && !/[\p{Cc}\p{Cs}]/u.test(value) && value.length >= min && [...value].length <= max);
  return value;
}

function hash(value) {
  check(typeof value === 'string' && /^[a-f0-9]{32}$/.test(value));
  return value;
}

function address(value) {
  if (value === null || value === '') return value;
  check(typeof value === 'string' && /^(\d{1,3}\.){3}\d{1,3}$/.test(value) &&
    value.split('.').every(n => String(Number(n)) === n && Number(n) <= 255));
  return value;
}

function reference(row) {
  return row === null ? null : {ID: resourceID(row?.ID), Name: text(row.Name, 64, 1)};
}

function connectedSwitch(row) {
  if (row === null) return null;
  const {ID, Scope} = row ?? {};
  if (Scope === 'shared') {
    check(ID === '100000000000');
    return {ID, Scope};
  }
  check(Scope === 'user');
  return {...reference(row), Scope};
}

const ruleFields = ['Protocol', 'SourceNetwork', 'SourcePort', 'DestinationPort', 'Action', 'Description'];
function only(data, allowed) {
  check(data && typeof data === 'object' && !Array.isArray(data) && Object.keys(data).every(key => allowed.includes(key)));
}

function expression(rules, input = false) {
  check(Array.isArray(rules) && rules.length <= 30);
  return Array.from(rules, rule => {
    if (input) only(rule, ruleFields);
    const row = {};
    for (const key of ruleFields) {
      const value = rule?.[key];
      row[key] = text(input && value === undefined ? '' : value, key === 'Description' ? 512 : 8192);
    }
    check(['tcp', 'udp', 'icmp', 'fragment', 'ip'].includes(row.Protocol) && ['allow', 'deny'].includes(row.Action));
    return row;
  });
}

function project(kind, row) {
  const ID = resourceID(row?.ID);
  if (kind === 'interface') {
    const {MACAddress, UserIPAddress, Server, Switch, PacketFilter} = row;
    check(typeof MACAddress === 'string' && /^02(:[0-9A-F]{2}){5}$/.test(MACAddress));
    return {ID, MACAddress, UserIPAddress: address(UserIPAddress), Server: reference(Server),
      Switch: connectedSwitch(Switch), PacketFilter: reference(PacketFilter)};
  }
  const named = {ID, Name: text(row.Name, 64, 1), Description: text(row.Description, 512)};
  if (kind === 'switch') {
    check(Number.isSafeInteger(row.ServerCount) && row.ServerCount >= 0);
    return {...named, Bridge: reference(row.Bridge), ServerCount: row.ServerCount};
  }
  if (kind === 'bridge') return {...named, SwitchInZone: reference(row.SwitchInZone)};
  return {...named, Expression: expression(row.Expression), ExpressionHash: hash(row.ExpressionHash)};
}

// Send only supplied fields, leaving tags, icons and subnet settings untouched.
function changes(kind, fields, create) {
  const data = {};
  if (kind === 'interface') {
    only(fields, create ? ['Server', 'UserIPAddress'] : ['UserIPAddress']);
    if (create) {
      only(fields.Server, ['ID']);
      data.Server = {ID: resourceID(fields.Server.ID)};
    }
    if (Object.hasOwn(fields, 'UserIPAddress')) data.UserIPAddress = address(fields.UserIPAddress);
  } else {
    only(fields, kind === 'packetfilter' ? ['Name', 'Description', 'Expression'] : ['Name', 'Description']);
    if (create || Object.hasOwn(fields, 'Name')) data.Name = text(fields.Name, 64, 1);
    if (Object.hasOwn(fields, 'Description')) data.Description = text(fields.Description, 512);
    if (Object.hasOwn(fields, 'Expression')) data.Expression = expression(fields.Expression, true);
  }
  check(Object.keys(data).length > 0);
  return data;
}

export function networkClient(request, endpoint, signal) {
  async function call(kind, suffix = '', method = 'GET', body) {
    check(typeof endpoint === 'string' && endpointPattern.test(endpoint) && kinds.has(kind));
    const options = {method, signal, redirect: 'error', headers: {Authorization: marker}};
    if (body) {
      options.headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify(body);
    }
    const response = await request(endpoint + '/' + kind + suffix, options);
    check(response?.status === (method === 'POST' ? 201 : 200));
    const data = await response.json();
    check(data?.is_ok === true && (method === 'GET' || data.Success === true));
    return data;
  }

  async function save(kind, id, fields, originalHash) {
    const create = id === null;
    check(kinds.has(kind));
    const {one} = kinds.get(kind);
    const values = changes(kind, fields, create);
    const body = {[one]: values};
    if (!create && kind === 'packetfilter') body.OriginalExpressionHash = hash(originalHash);
    const data = await call(kind, create ? '' : '/' + id, create ? 'POST' : 'PUT', body);
    const saved = project(kind, data[one]);
    check(create || saved.ID === id);
    for (const [key, value] of Object.entries(values)) {
      if (key === 'Server') check(saved.Server?.ID === value.ID);
      else if (key === 'UserIPAddress') check(saved.UserIPAddress === (value || null));
      else check(JSON.stringify(saved[key]) === JSON.stringify(value));
    }
    return saved;
  }

  function link(kind, id, to) {
    check(kinds.get(kind)?.links?.includes(to));
    return '/' + resourceID(id) + '/to/' + to;
  }

  return {
    async list(kind) {
      // With no Count the service returns every row up to its per-kind limit.
      const data = await call(kind);
      const {many, limit} = kinds.get(kind);
      const rows = data[many];
      check(Array.isArray(rows) && rows.length <= limit && data.From === 0 &&
        data.Count === rows.length && data.Total === data.Count);
      const items = rows.map(row => project(kind, row));
      check(new Set(items.map(item => item.ID)).size === items.length);
      return items;
    },
    async get(kind, id) {
      const data = await call(kind, '/' + resourceID(id));
      const row = project(kind, data[kinds.get(kind).one]);
      check(row.ID === id);
      return row;
    },
    async create(kind, fields) {
      return save(kind, null, fields);
    },
    async update(kind, id, fields, originalHash) {
      return save(kind, resourceID(id), fields, originalHash);
    },
    async remove(kind, id) {
      await call(kind, '/' + resourceID(id), 'DELETE');
    },
    async connect(kind, id, to, targetID) {
      const target = to === 'switch' && targetID === 'shared' ? targetID : resourceID(targetID);
      await call(kind, link(kind, id, to) + '/' + target, 'PUT');
    },
    async disconnect(kind, id, to) {
      await call(kind, link(kind, id, to), 'DELETE');
    }
  };
}
