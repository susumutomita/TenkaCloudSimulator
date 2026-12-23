import assert from 'node:assert/strict';
import test from 'node:test';
import {collect, editions, fabricOperations, fetchPage, headers, instanceTypes, invitationOperations, inviteActions, listPath, memberBody, networkBody, nextPage, nodeBody, parseBody, proposalBody, send, voteBody}
  from '../src/managedblockchain-fabric.mjs';

const reply = (status, body) => ({ok: status < 400, status, text: async () => body === undefined ? '' : JSON.stringify(body)});

test('an empty response body parses to an empty object', () => {
  assert.deepEqual(parseBody(''), {});
  assert.deepEqual(parseBody('{"a":1}'), {a: 1});
});

test('list paths carry the token and filters and the first page carries none', () => {
  assert.equal(listPath('/networks', ''), '/networks');
  assert.equal(listPath('/networks', 'abc'), '/networks?nextToken=abc');
  assert.equal(listPath('/networks/n-1/nodes', 'abc', {memberId: 'm-1'}), '/networks/n-1/nodes?memberId=m-1&nextToken=abc');
});

test('Next twice stores each returned token at the following page index', async () => {
  const calls = [];
  const pages = {'': {Networks: [{Id: 'n-1'}], NextToken: 't1'}, t1: {Networks: [{Id: 'n-2'}], NextToken: 't2'}, t2: {Networks: [{Id: 'n-3'}]}};
  const request = async (path, init) => {
    calls.push([path, init.headers['X-Simulator-Service'], init.headers['X-Simulator-Region']]);
    const token = new URL('http://x' + path).searchParams.get('nextToken') || '';
    return reply(200, pages[token]);
  };
  let tokens = [''], index = 0, seen = [];
  for (let step = 0; step < 3; step++) {
    const page = await fetchPage(request, 'us-east-1', '/networks', 'Networks', tokens[index], {});
    seen.push(...page.items.map(item => item.Id));
    tokens = nextPage(tokens, index, page.next);
    if (page.next) index++;
  }
  assert.deepEqual(seen, ['n-1', 'n-2', 'n-3']);
  assert.deepEqual(tokens, ['', 't1', 't2']);
  assert.deepEqual(calls.map(call => call[0]), ['/networks', '/networks?nextToken=t1', '/networks?nextToken=t2']);
  assert.ok(calls.every(call => call[1] === 'managedblockchain' && call[2] === 'us-east-1'));
  // Going back keeps the earlier tokens and drops the later ones.
  assert.deepEqual(nextPage(['', 't1', 't2'], 0, 'u1'), ['', 'u1']);
});

test('a failed list reports the service message, not an empty table', async () => {
  const request = async () => reply(400, {Message: 'bad token'});
  await assert.rejects(fetchPage(request, 'us-east-1', '/networks', 'Networks', 'x', {}), /bad token/);
});

test('a delete that answers with no body succeeds', async () => {
  const request = async () => reply(200);
  assert.deepEqual(await send(request, 'us-east-1', '/networks/n-1/members/m-1', 'DELETE'), {});
  const failing = async () => reply(404, {message: 'The member does not exist.'});
  await assert.rejects(send(failing, 'us-east-1', '/networks/n-1/members/m-1', 'DELETE'), /does not exist/);
});

test('request bodies use the official members and the pinned editions', () => {
  const body = networkBody({token: 'k', name: ' net ', version: '2.2', edition: 'STANDARD', member: ' org1 ', username: 'admin', password: 'x'});
  assert.equal(body.Name, 'net');
  assert.equal(body.MemberConfiguration.Name, 'org1');
  assert.equal(body.FrameworkConfiguration.Fabric.Edition, 'STANDARD');
  assert.equal(body.Framework, 'HYPERLEDGER_FABRIC');
  assert.deepEqual(nodeBody({token: 'k', member: 'm-1', instanceType: 'bc.t3.small'}), {ClientRequestToken: 'k', MemberId: 'm-1', NodeConfiguration: {InstanceType: 'bc.t3.small'}});
  assert.deepEqual([...editions], ['STARTER', 'STANDARD']);
  assert.deepEqual([...instanceTypes.STARTER], ['bc.t3.small', 'bc.t3.medium']);
  assert.equal(headers('eu-west-1')['X-Simulator-Region'], 'eu-west-1');
  assert.ok(fabricOperations.includes('ListNetworks'));
});

// The panel is compiled from its JSX and driven through a small hook runtime
// that reruns an effect when its dependencies change, so selections and clicks
// run the panel's own handlers. It is not a browser test.
async function panel(request, file = 'managedblockchain-fabric.jsx') {
  const {readFileSync} = await import('node:fs');
  const {createRequire} = await import('node:module');
  const {transformSync} = createRequire(import.meta.url)('esbuild');
  const code = transformSync(readFileSync(new URL('../src/' + file, import.meta.url), 'utf8'), {loader: 'jsx', format: 'cjs', target: 'es2022'}).code;
  const helpers = await import('../src/managedblockchain-fabric.mjs');
  const slots = [], effects = [];
  let cursor = 0;
  const same = (a, b) => a && b && a.length === b.length && a.every((x, i) => Object.is(x, b[i]));
  const react = {
    createElement: (type, props, ...children) => ({type, props: {...props, children: children.flat(Infinity)}}),
    useState(initial) { const i = cursor++; if (!slots[i]) slots[i] = {value: initial}; return [slots[i].value, v => { slots[i].value = typeof v === 'function' ? v(slots[i].value) : v; }]; },
    useRef(value) { const i = cursor++; return slots[i] || (slots[i] = {current: value}); },
    useCallback(fn, deps) { const i = cursor++; if (!slots[i] || !same(slots[i].deps, deps)) slots[i] = {deps, fn}; return slots[i].fn; },
    useEffect(fn, deps) { const i = cursor++; if (!slots[i] || !same(slots[i].deps, deps)) { const old = slots[i]; slots[i] = {deps, cleanup: old?.cleanup}; effects.push(() => { old?.cleanup?.(); slots[i].cleanup = fn(); }); } },
  };
  const module = {exports: {}};
  Function('require', 'module', 'exports', code)(name => {
    if (name === 'react') return react;
    if (name === './managedblockchain-fabric.mjs') return helpers;
    if (name === './i18n.jsx') return {useLocale: () => ({t: english => english})};
    if (name === './selectable-table.jsx') return {__esModule: true, default: 'table'};
    assert.match(name, /^@cloudscape-design\/components\/[a-z-]+$/);
    return {__esModule: true, default: name.split('/').pop()};
  }, module, module.exports);
  const onPending = () => {};
  const render = () => { let tree; for (let pass = 0; pass < 5; pass++) { cursor = 0; tree = module.exports.default({region: 'us-east-1', request, onPending}); if (!effects.length) break; for (const effect of effects.splice(0)) effect(); } return tree; };
  const settle = async () => { for (let i = 0; i < 12; i++) { await new Promise(resolve => setImmediate(resolve)); render(); } };
  const walk = (node, out) => {
    if (Array.isArray(node)) node.forEach(item => walk(item, out));
    else if (node && typeof node === 'object' && 'props' in node) { out.push(node); for (const value of Object.values(node.props)) walk(value, out); }
    return out;
  };
  const nodes = () => walk(render(), []);
  const tables = () => nodes().filter(n => n.type === 'table');
  await settle();
  return {
    async choose(id) { tables().find(t => t.props.rowName).props.onSelectionChange({detail: {selectedItems: [{Id: id}]}}); await settle(); },
    async chooseProposal(id) { tables().find(t => t.props.trackBy === 'ProposalId').props.onSelectionChange({detail: {selectedItems: [{ProposalId: id}]}}); await settle(); },
    async chooseInvitation(id) { tables().find(t => t.props.trackBy === 'InvitationId').props.onSelectionChange({detail: {selectedItems: [{InvitationId: id}]}}); await settle(); },
    table: track => tables().find(t => t.props.trackBy === track),
    boxes: () => nodes().filter(n => n.type === 'box').map(n => n.props.children.join('')),
    button: label => nodes().find(n => n.type === 'button' && n.props.children.join('').startsWith(label)),
    input: label => nodes().find(n => n.type === 'form-field' && n.props.label === label)?.props.children[0],
    alert: () => nodes().find(n => n.type === 'alert'),
    member: () => nodes().filter(n => n.type === 'box').map(n => n.props.children.join('')).find(text => text.includes('(m-')),
    nodeTable: () => tables().find(t => !t.props.rowName),
    settle,
  };
}

// A Managed Blockchain double: each answer waits a turn and honours the abort
// signal as fetch does; a path in held waits until it is released. With late,
// a held answer arrives even after its request was aborted.
function blockchain(late = false) {
  const sent = [], held = new Map();
  const network = id => ({Id: 'n-' + id, Name: 'net ' + id, FrameworkVersion: '2.2', Status: 'AVAILABLE'});
  const request = async (path, init) => {
    sent.push(init.method + ' ' + path);
    await new Promise(resolve => setImmediate(resolve));
    const wasHeld = held.has(path);
    if (wasHeld) await held.get(path).promise;
    if (init.signal?.aborted && !(late && wasHeld)) throw Object.assign(Error('The operation was aborted.'), {name: 'AbortError'});
    const [route, query] = path.split('?');
    const parts = route.split('/');
    let body;
    if (init.method === 'DELETE') body = undefined;
    else if (route === '/networks') body = {Networks: [network('a'), network('b')]};
    else if (parts.length === 3) body = {Network: {...network(parts[2].slice(2)), FrameworkAttributes: {Fabric: {Edition: 'STARTER'}}}};
    else if (parts[3] === 'members') body = {Members: [{Id: 'm-' + parts[2].slice(2), Name: 'member ' + parts[2].slice(2), Status: 'AVAILABLE'}]};
    else if (parts[3] === 'nodes' && query === 'memberId=m-' + parts[2].slice(2)) body = {Nodes: [{Id: 'nd-' + parts[2].slice(2), InstanceType: 'bc.t3.small', Status: 'AVAILABLE'}]};
    else if (parts[3] === 'proposals' && parts.length === 4 && init.method === 'GET') body = {Proposals: ['1', '2'].map(n => ({ProposalId: 'p-' + parts[2].slice(2) + n, ProposedByMemberName: 'member', Status: 'IN_PROGRESS'}))};
    else if (parts[3] === 'proposals' && parts.length === 4) body = {ProposalId: 'p-new'};
    else if (parts[3] === 'proposals' && parts.length === 5) body = {Proposal: {ProposalId: parts[4], Status: 'IN_PROGRESS', Actions: {Invitations: [{Principal: '000000000000'}]}, YesVoteCount: 0, NoVoteCount: 0, OutstandingVoteCount: 1}};
    else if (parts[5] === 'votes' && init.method === 'GET') body = {ProposalVotes: [{MemberId: 'm-' + parts[4], MemberName: 'voter of ' + parts[4], Vote: 'YES'}]};
    else if (parts[5] === 'votes') body = undefined;
    else return {ok: false, status: 404, text: async () => JSON.stringify({message: 'Not found: ' + path})};
    return {ok: true, status: 200, text: async () => body === undefined ? '' : JSON.stringify(body)};
  };
  const hold = path => { let release; held.set(path, {promise: new Promise(resolve => { release = resolve; })}); return () => { held.delete(path); release(); }; };
  return {request, sent, hold};
}

for (const late of [false, true]) test('a member list still loading for the previous network never fills the tables of the chosen one' + (late ? ', even if it answers after the abort' : ''), async () => {
  const api = blockchain(late);
  const ui = await panel(api.request);
  const release = api.hold('/networks/n-a/members');
  await ui.choose('n-a');
  await ui.choose('n-b');
  release();
  await ui.settle();
  assert.equal(ui.member(), 'member b (m-b) AVAILABLE');
  const table = ui.nodeTable();
  assert.deepEqual(table.props.items.map(n => n.Id), ['nd-b']);
  // The node's delete action names the chosen network and its member only.
  api.sent.splice(0);
  table.props.columnDefinitions.find(c => c.id === 'delete').cell(table.props.items[0]).props.onClick();
  await ui.settle();
  assert.equal(api.sent[0], 'DELETE /networks/n-b/nodes/nd-b?memberId=m-b');
});

test('invitation proposals take 12-digit account IDs and the bodies use the official members', () => {
  assert.deepEqual(inviteActions('111111111111, 222222222222'), {Invitations: [{Principal: '111111111111'}, {Principal: '222222222222'}]});
  assert.throws(() => inviteActions(''), /at least one/);
  assert.throws(() => inviteActions('12345678901'), /12-digit/);
  assert.throws(() => inviteActions('1234567890123'), /12-digit/);
  assert.throws(() => inviteActions('12345678901a'), /12-digit/);
  assert.deepEqual(proposalBody({token: 'k', member: 'm-1', actions: {Removals: [{MemberId: 'm-2'}]}}), {ClientRequestToken: 'k', MemberId: 'm-1', Actions: {Removals: [{MemberId: 'm-2'}]}});
  assert.equal(proposalBody({token: 'k', member: 'm-1', actions: {}, description: 'd'}).Description, 'd');
  assert.deepEqual(voteBody('m-1', 'NO'), {VoterMemberId: 'm-1', Vote: 'NO'});
  assert.deepEqual(memberBody({token: 'k', invitation: 'in-1', name: ' org2 ', username: 'admin', password: 'x'}),
    {ClientRequestToken: 'k', InvitationId: 'in-1', MemberConfiguration: {Name: 'org2', FrameworkConfiguration: {Fabric: {AdminUsername: 'admin', AdminPassword: 'x'}}}});
  assert.deepEqual(invitationOperations, ['ListInvitations', 'RejectInvitation', 'CreateMember']);
});

test('collect follows every NextToken of a list', async () => {
  const pages = {'': {Proposals: [{ProposalId: 'p-1'}], NextToken: 't1'}, t1: {Proposals: [{ProposalId: 'p-2'}], NextToken: 't2'}, t2: {Proposals: [{ProposalId: 'p-3'}]}};
  const request = async path => reply(200, pages[new URL('http://x' + path).searchParams.get('nextToken') || '']);
  assert.deepEqual((await collect(request, 'us-east-1', '/networks/n-1/proposals', 'Proposals', {})).map(p => p.ProposalId), ['p-1', 'p-2', 'p-3']);
});

for (const late of [false, true]) test('a proposal still loading for the previous network or proposal never shows under the chosen one' + (late ? ', even if it answers after the abort' : ''), async () => {
  const api = blockchain(late);
  const ui = await panel(api.request);
  // Another network chosen while the proposals of the first one load.
  const releaseList = api.hold('/networks/n-a/proposals');
  await ui.choose('n-a');
  await ui.choose('n-b');
  releaseList();
  await ui.settle();
  assert.deepEqual(ui.table('ProposalId').props.items.map(p => p.ProposalId), ['p-b1', 'p-b2']);
  // Another proposal chosen while the votes of the first one load.
  const releaseVotes = api.hold('/networks/n-b/proposals/p-b1/votes');
  await ui.chooseProposal('p-b1');
  await ui.chooseProposal('p-b2');
  releaseVotes();
  await ui.settle();
  assert.ok(ui.boxes().some(text => text.includes('YES 0 / NO 0')));
  assert.deepEqual(ui.table('MemberId').props.items.map(v => v.MemberName), ['voter of p-b2']);
  // A vote names the chosen network, proposal and acting member.
  await ui.chooseProposal('p-b2');
  api.sent.splice(0);
  ui.button('Vote NO').props.onClick();
  await ui.settle();
  assert.equal(api.sent[0], 'POST /networks/n-b/proposals/p-b2/votes');
  assert.ok(ui.alert().props.children.join('').includes('Vote recorded'));
});

test('an invitation proposal is refused in the panel unless every ID has 12 digits', async () => {
  const api = blockchain();
  const ui = await panel(api.request);
  await ui.choose('n-a');
  ui.input('Invite AWS account IDs').props.onChange({detail: {value: '1234'}});
  await ui.settle();
  api.sent.splice(0);
  ui.button('Propose invitation').props.onClick();
  await ui.settle();
  assert.deepEqual(api.sent, []);
  assert.equal(ui.alert().props.type, 'error');
  ui.input('Invite AWS account IDs').props.onChange({detail: {value: '000000000000'}});
  await ui.settle();
  ui.button('Propose invitation').props.onClick();
  await ui.settle();
  assert.equal(api.sent[0], 'POST /networks/n-a/proposals');
});

// An invitations double: three pages, RejectInvitation answers 200 with no body.
function invitations() {
  const sent = [];
  const pages = {'': {Invitations: [{InvitationId: 'in-1', Status: 'PENDING', NetworkSummary: {Id: 'n-1', Name: 'one'}}], NextToken: 't1'},
    t1: {Invitations: [{InvitationId: 'in-2', Status: 'PENDING', NetworkSummary: {Id: 'n-2', Name: 'two'}}], NextToken: 't2'},
    t2: {Invitations: [{InvitationId: 'in-3', Status: 'EXPIRED', NetworkSummary: {Id: 'n-3', Name: 'three'}}]}};
  const request = async (path, init) => {
    sent.push(init.method + ' ' + path + (init.body ? ' ' + init.body : ''));
    await new Promise(resolve => setImmediate(resolve));
    if (init.method === 'DELETE') return reply(200);
    if (init.method === 'POST' && path === '/networks/n-2/members') return reply(429, {Message: 'A STARTER network can have at most 5 members.'});
    return reply(200, pages[new URL('http://x' + path).searchParams.get('nextToken') || '']);
  };
  return {request, sent};
}

test('the invitations panel pages with Next twice, rejects with an empty 200 reply and creates a member in the invitation network', async () => {
  const api = invitations();
  const ui = await panel(api.request, 'managedblockchain-invitations.jsx');
  const ids = () => ui.table('InvitationId').props.items.map(i => i.InvitationId);
  assert.deepEqual(ids(), ['in-1']);
  ui.button('Next page').props.onClick(); await ui.settle();
  assert.deepEqual(ids(), ['in-2']);
  ui.button('Next page').props.onClick(); await ui.settle();
  assert.deepEqual(ids(), ['in-3']);
  assert.ok(ui.button('Next page').props.disabled);
  // An expired invitation offers neither rejection nor a member.
  await ui.chooseInvitation('in-3');
  assert.ok(ui.button('Reject invitation').props.disabled);
  assert.equal(ui.button('Create member'), undefined);
  ui.button('Previous page').props.onClick(); await ui.settle();
  assert.deepEqual(ids(), ['in-2']);
  assert.deepEqual(api.sent.filter(s => s.startsWith('GET')), ['GET /invitations', 'GET /invitations?nextToken=t1', 'GET /invitations?nextToken=t2', 'GET /invitations?nextToken=t1']);
  await ui.chooseInvitation('in-2');
  api.sent.splice(0);
  ui.button('Reject invitation').props.onClick(); await ui.settle();
  assert.equal(api.sent[0], 'DELETE /invitations/in-2');
  assert.equal(ui.alert().props.type, 'success');
  // CreateMember goes to the invitation's network; its failure stays shown.
  ui.input('Member name').props.onChange({detail: {value: 'org2'}});
  ui.input('Administrator password').props.onChange({detail: {value: 'generated'}});
  await ui.settle();
  api.sent.splice(0);
  ui.button('Create member').props.onClick(); await ui.settle();
  assert.match(api.sent[0], /^POST \/networks\/n-2\/members .*"InvitationId":"in-2"/);
  assert.equal(ui.alert().props.type, 'error');
  assert.match(ui.alert().props.children.join(''), /at most 5 members/);
});
