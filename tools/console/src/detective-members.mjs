// Request state and pure helpers for the Amazon Detective member panel.
// The store is free of React so that its ordering rules can be tested: the
// graph list, the member list and the last write each keep their own state,
// and an answer for a graph or page that is no longer shown is dropped.
export const ACCOUNT_ID = /^[0-9]{12}$/;
export const PAGE_SIZE = 25;

export function validAccountId(value) {
  return ACCOUNT_ID.test(String(value ?? ''));
}

// The official EmailAddress pattern as the server applies it (detectiveEmail):
// a local part without a line break (CR, LF, U+0085, U+2028 or U+2029) or any
// other ASCII control character (U+0000 to U+001F and U+007F, a tab among
// them), labels of letters, digits or inner hyphens, and a top-level label of
// letters.
export function validEmail(value) {
  const text = String(value ?? '');
  if (text.length < 1 || text.length > 64) return false;
  return /^[^\u0000-\u001f\u007f\u0085\u2028\u2029]+@(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+[A-Za-z]{2,63}$/.test(text);
}

// An empty body is a valid answer, not an error. A body that is not a JSON
// object is marked, never thrown, so the caller reports the HTTP status.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  return (body && !body.unreadable && (body.message || body.Message)) || 'HTTP ' + status;
}

const noMembers = () => ({status: 'idle', items: [], error: null, page: 0, tokens: [undefined], hasNext: false});

export function initialState() {
  return {graphs: {status: 'idle', items: [], error: null}, graphArn: null, members: noMembers(), write: {busy: false, error: null, notice: null}};
}

// What CreateMembers did with the one account the form sent.
export function inviteNotice(account, result) {
  const member = (result.Members || []).find(item => item.AccountId === account);
  if (member) return {kind: member.Status === 'INVITED' ? 'invited' : 'unverified', account, status: member.Status};
  const skipped = (result.UnprocessedAccounts || []).find(item => item.AccountId === account);
  return {kind: 'unprocessed', account, reason: skipped?.Reason || ''};
}

export function removeNotice(account, result) {
  if ((result.AccountIds || []).includes(account)) return {kind: 'removed', account};
  const skipped = (result.UnprocessedAccounts || []).find(item => item.AccountId === account);
  return {kind: 'unprocessed', account, reason: skipped?.Reason || ''};
}

export function createMembersStore({request, region, notify}) {
  let state = initialState();
  let graphLoad = null;
  let memberLoad = null;
  let disposed = false;
  // After disposal nothing is published and no request is started.
  const set = patch => {
    if (disposed) return;
    state = {...state, ...patch};
    notify(state);
  };

  async function call(path, body, signal) {
    const response = await request(path, {method: 'POST', signal,
      headers: {'X-Simulator-Service': 'detective', 'X-Simulator-Region': region, 'Content-Type': 'application/json'}, body: JSON.stringify(body)});
    const parsed = readBody(await response.text());
    if (!response.ok || parsed.unreadable) throw Error(errorMessage(response.status, parsed));
    return parsed;
  }

  function dropMemberLoad() {
    if (memberLoad) { memberLoad.abort(); memberLoad = null; }
  }

  async function loadMembers(page) {
    const arn = state.graphArn;
    if (!arn || disposed) return;
    dropMemberLoad();
    const controller = new AbortController();
    memberLoad = controller;
    const tokens = state.members.tokens;
    set({members: {...state.members, status: 'loading', error: null}});
    const current = () => memberLoad === controller && state.graphArn === arn;
    try {
      const body = await call('/graph/members/list', {GraphArn: arn, MaxResults: PAGE_SIZE, ...(tokens[page] && {NextToken: tokens[page]})}, controller.signal);
      if (!current()) return;
      memberLoad = null;
      // The first page has no token; each NextToken opens the page after it.
      const known = tokens.slice(0, page + 1);
      if (body.NextToken) known[page + 1] = body.NextToken;
      set({members: {status: 'ready', items: body.MemberDetails || [], error: null, page, tokens: known, hasNext: Boolean(body.NextToken)}});
    } catch (error) {
      if (!current()) return;
      memberLoad = null;
      set({members: {...state.members, status: 'error', items: [], error: error.message}});
    }
  }

  async function loadGraphs() {
    if (disposed) return;
    if (graphLoad) graphLoad.abort();
    const controller = new AbortController();
    graphLoad = controller;
    set({graphs: {...state.graphs, status: 'loading', error: null}});
    try {
      const items = [];
      let token;
      do {
        const body = await call('/graphs/list', token ? {NextToken: token} : {}, controller.signal);
        items.push(...(body.GraphList || []));
        token = body.NextToken;
      } while (token);
      if (graphLoad !== controller) return;
      graphLoad = null;
      const arn = items[0]?.Arn || null;
      if (arn === state.graphArn) {
        set({graphs: {status: 'ready', items, error: null}});
        return;
      }
      // Another graph, or none: what was loaded for the previous one goes.
      dropMemberLoad();
      set({graphs: {status: 'ready', items, error: null}, graphArn: arn, members: noMembers()});
      if (arn) await loadMembers(0);
    } catch (error) {
      if (graphLoad !== controller) return;
      graphLoad = null;
      // Whether the graph still exists is unknown, so neither it nor the
      // members loaded for it are shown as current beside the error.
      dropMemberLoad();
      set({graphs: {status: 'error', items: [], error: error.message}, graphArn: null, members: noMembers()});
    }
  }

  async function write(path, body, describe, after) {
    if (state.write.busy || disposed) return;
    const arn = state.graphArn;
    set({write: {busy: true, error: null, notice: null}});
    try {
      const result = await call(path, body(arn));
      set({write: {busy: false, error: null, notice: describe(result)}});
    } catch (error) {
      set({write: {busy: false, error: error.message, notice: null}});
      return;
    }
    if (!disposed) await after(arn);
  }

  async function reloadFirstPage(arn) {
    if (state.graphArn !== arn) return;
    dropMemberLoad();
    set({members: noMembers()});
    await loadMembers(0);
  }

  return {
    state: () => state,
    loadGraphs,
    refreshMembers: () => loadMembers(state.members.page),
    // The graph can be deleted or replaced elsewhere, so a refresh asks for it
    // again and reloads the shown page only when it is still the same graph.
    async refresh() {
      const arn = state.graphArn;
      await loadGraphs();
      if (arn && state.graphArn === arn && state.graphs.status === 'ready') await loadMembers(state.members.page);
    },
    next: () => state.members.hasNext ? loadMembers(state.members.page + 1) : undefined,
    previous: () => state.members.page > 0 ? loadMembers(state.members.page - 1) : undefined,
    enable: () => write('/graph', () => ({}), result => ({kind: 'enabled', graphArn: result.GraphArn}), loadGraphs),
    invite: (account, email) => state.graphArn && write('/graph/members',
      arn => ({GraphArn: arn, DisableEmailNotification: true, Accounts: [{AccountId: account, EmailAddress: email}]}),
      result => inviteNotice(account, result), reloadFirstPage),
    remove: account => state.graphArn && write('/graph/members/removal', arn => ({GraphArn: arn, AccountIds: [account]}),
      result => removeNotice(account, result), reloadFirstPage),
    dispose() {
      disposed = true;
      if (graphLoad) graphLoad.abort();
      graphLoad = null;
      dropMemberLoad();
    },
  };
}
