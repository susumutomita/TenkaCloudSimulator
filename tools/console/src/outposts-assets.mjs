// Pure helpers and the panel state for the Outposts inventory reads.
// ListAssets and ListAssetInstances are bound to native handlers, so the
// generic catalog tables do not call them: this panel does, following every
// NextToken. The simulator installs no hardware, so a stored Outpost lists no
// assets and no asset instances; the panel shows what the API returns.
import {errorMessage, readBody} from './outposts-sites.mjs';

export const OUTPOST_ID = /^(arn:aws([a-z-]+)?:outposts:[a-z\d-]+:\d{12}:outpost\/)?op-[a-f0-9]{17}$/;
export const INVENTORY = [
  {operation: 'ListAssets', path: 'assets', member: 'Assets'},
  {operation: 'ListAssetInstances', path: 'assetInstances', member: 'AssetInstances'},
];
const maxPages = 200;

export function validOutpostId(value) {
  return OUTPOST_ID.test(String(value ?? '').trim());
}

export function inventoryPath(outpost, path, token) {
  return '/outposts/' + encodeURIComponent(String(outpost).trim()) + '/' + path + (token ? '?NextToken=' + encodeURIComponent(token) : '');
}

// The console's request helper throws "<status>: <body>" for an error reply
// and reads only a lowercase "message"; Outposts errors carry "Message". The
// panel shows the status and the service's message, never the raw JSON.
export function readableError(error) {
  const text = String(error?.message ?? error);
  const match = /^([^:]+): (\{[\s\S]*\})$/.exec(text);
  if (!match) return text;
  try {
    const body = JSON.parse(match[2]);
    const message = body.Message ?? body.message;
    return typeof message === 'string' ? match[1] + ': ' + message : text;
  } catch {
    return text;
  }
}

// Reads every page of one inventory list. The first request carries no token;
// each later one carries the NextToken of the page before it.
export async function inventoryList(request, region, outpost, list, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const response = await request(inventoryPath(outpost, list.path, token), {method: 'GET', signal,
      headers: {'X-Simulator-Service': 'outposts', 'X-Simulator-Region': region}});
    const body = readBody(await response.text());
    if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
    const rows = body[list.member];
    if (!Array.isArray(rows)) throw Error('Unexpected ' + list.operation + ' response.');
    items.push(...rows);
    token = body.NextToken;
    if (!token) return items;
  }
  throw Error(list.operation + ' did not finish within ' + maxPages + ' pages.');
}

// The panel state. Each list keeps its own rows and its own error; a list
// that failed shows its error and no table, never an empty inventory. Loading
// another Outpost aborts the requests for the previous one and drops their
// answers if they still arrive, so one Outpost's inventory never shows under
// another.
export class OutpostsInventoryView {
  constructor(request, region, notify) {
    this.request = request;
    this.region = region;
    this.notify = notify ?? (() => {});
    this.state = {outpost: '', Assets: null, AssetsError: null, AssetInstances: null, AssetInstancesError: null, loading: false};
    this.active = null;
    this.disposed = false;
  }

  set(patch) {
    this.state = {...this.state, ...patch};
    if (!this.disposed) this.notify(this.state);
  }

  dispose() {
    this.disposed = true;
    this.active?.abort();
  }

  async load(outpost) {
    this.active?.abort();
    const value = String(outpost ?? '').trim();
    this.active = null;
    this.set({outpost: value, Assets: null, AssetsError: null, AssetInstances: null, AssetInstancesError: null, loading: false});
    if (!validOutpostId(value)) return;
    const controller = new AbortController();
    this.active = controller;
    this.set({loading: true});
    await Promise.all(INVENTORY.map(async list => {
      try {
        const rows = await inventoryList(this.request, this.region, value, list, controller.signal);
        if (this.active === controller) this.set({[list.member]: rows});
      } catch (error) {
        if (this.active === controller) this.set({[list.member]: null, [list.member + 'Error']: readableError(error)});
      }
    }));
    if (this.active === controller) {
      this.active = null;
      this.set({loading: false});
    }
  }
}
