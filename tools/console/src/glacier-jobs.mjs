// Native Amazon Glacier calls for the jobs of one vault. Every value shown by
// the panel comes from a response of the simulator's own REST API and is
// checked against the vault it was asked for before it is displayed.
export const glacierJobOperations = ['DescribeVault', 'ListJobs', 'InitiateJob', 'GetJobOutput'];

const vaultName = /^[A-Za-z0-9._-]{1,255}$/;
const opaqueId = /^[A-Za-z0-9_-]{1,138}$/;
const treeHash = /^[0-9a-f]{64}$/;
const actions = ['ArchiveRetrieval', 'InventoryRetrieval'];
const statuses = ['InProgress', 'Succeeded', 'Failed'];
// A vault holds at most 50 local jobs; four pages of 50 is already more than the API can return.
const maxPages = 4;

// The vault of a DescribeVault detail row, or null when the row is not a
// vault of the selected Region that this panel can address.
export function glacierVault(service, resource, detail, region) {
  if (service?.model !== 'glacier' || resource?.kind !== 'vault' ||
      !glacierJobOperations.every(operation => service.operations?.includes(operation))) return null;
  const name = detail?.VaultName, arn = detail?.VaultARN;
  if (typeof name !== 'string' || !vaultName.test(name) || typeof arn !== 'string') return null;
  const parts = arn.split(':');
  if (parts.length !== 6 || parts[0] !== 'arn' || parts[2] !== 'glacier' || parts[3] !== region ||
      !/^[0-9]{12}$/.test(parts[4]) || parts[5] !== 'vaults/' + name) return null;
  return {name, arn};
}

async function send(request, region, method, path, body, signal) {
  const options = {method, signal, redirect: 'error',
    headers: {'X-Simulator-Service': 'glacier', 'X-Simulator-Region': region}};
  if (body !== undefined) {
    options.headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(body);
  }
  return request(path, options);
}

function jobsPath(vault, suffix = '') {
  if (!vaultName.test(vault.name)) throw Error('Invalid vault name.');
  return '/-/vaults/' + vault.name + '/jobs' + suffix;
}

export function jobRow(row, vault) {
  if (!row || typeof row !== 'object' || typeof row.JobId !== 'string' || !opaqueId.test(row.JobId) ||
      row.VaultARN !== vault.arn || !actions.includes(row.Action) || !statuses.includes(row.StatusCode) ||
      typeof row.Completed !== 'boolean' || typeof row.CreationDate !== 'string' ||
      row.Completed !== (row.StatusCode !== 'InProgress') ||
      row.Completed !== (typeof row.CompletionDate === 'string' && row.CompletionDate !== ''))
    throw Error('Invalid Glacier job description.');
  const inventory = row.Action === 'InventoryRetrieval';
  return {
    id: row.JobId, inventory, status: row.StatusCode, created: row.CreationDate, completed: row.CompletionDate || '',
    description: typeof row.JobDescription === 'string' ? row.JobDescription : '',
    archive: !inventory && typeof row.ArchiveId === 'string' ? row.ArchiveId : '',
    // Only a succeeded inventory-retrieval job has JSON output this panel can show.
    inventoryReady: inventory && row.StatusCode === 'Succeeded',
  };
}

export async function listJobs(request, region, vault, signal) {
  const rows = [], seen = new Set(), markers = new Set();
  let marker = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('Glacier returned more job pages than a vault can hold.');
    const response = await send(request, region, 'GET', jobsPath(vault, marker ? '?marker=' + encodeURIComponent(marker) : ''), undefined, signal);
    const output = await response.json();
    if (!Array.isArray(output?.JobList)) throw Error('Invalid Glacier job list.');
    for (const item of output.JobList) {
      const row = jobRow(item, vault);
      if (seen.has(row.id)) throw Error('Glacier listed a job twice.');
      seen.add(row.id);
      rows.push(row);
    }
    marker = output.Marker;
    if (marker === undefined || marker === null) return rows;
    if (typeof marker !== 'string' || !marker || markers.has(marker) || !output.JobList.length)
      throw Error('Invalid Glacier job list marker.');
    markers.add(marker);
  }
}

// Starts an inventory-retrieval job and returns its ID from the response header.
export async function startInventoryJob(request, region, vault, signal) {
  const response = await send(request, region, 'POST', jobsPath(vault), {Type: 'inventory-retrieval'}, signal);
  const id = response.headers.get('x-amz-job-id');
  if (response.status !== 202 || typeof id !== 'string' || !opaqueId.test(id))
    throw Error('Glacier did not confirm the inventory job.');
  return id;
}

export function parseInventory(text, vault) {
  let document;
  try { document = JSON.parse(text); } catch { throw Error('The inventory output is not JSON.'); }
  if (!document || typeof document !== 'object' || document.VaultARN !== vault.arn ||
      typeof document.InventoryDate !== 'string' || !document.InventoryDate || !Array.isArray(document.ArchiveList))
    throw Error('Invalid Glacier vault inventory.');
  const ids = new Set();
  const archives = document.ArchiveList.map(item => {
    if (!item || typeof item !== 'object' || typeof item.ArchiveId !== 'string' || !opaqueId.test(item.ArchiveId) ||
        ids.has(item.ArchiveId) || typeof item.ArchiveDescription !== 'string' || typeof item.CreationDate !== 'string' ||
        !Number.isSafeInteger(item.Size) || item.Size < 1 ||
        typeof item.SHA256TreeHash !== 'string' || !treeHash.test(item.SHA256TreeHash))
      throw Error('Invalid Glacier vault inventory.');
    ids.add(item.ArchiveId);
    return {id: item.ArchiveId, description: item.ArchiveDescription, created: item.CreationDate,
      size: item.Size, hash: item.SHA256TreeHash};
  });
  return {date: document.InventoryDate, archives, bytes: archives.reduce((sum, archive) => sum + archive.size, 0)};
}

// Reads the output of a succeeded inventory-retrieval job.
export async function readInventory(request, region, vault, job, signal) {
  if (!opaqueId.test(job)) throw Error('Invalid Glacier job ID.');
  const response = await send(request, region, 'GET', jobsPath(vault, '/' + job + '/output'), undefined, signal);
  if (response.status !== 200) throw Error('Glacier returned a partial inventory.');
  return parseInventory(await response.text(), vault);
}

// Reads the vault again so its inventory date and totals can be shown after a job was started.
export async function readVault(request, region, vault, signal) {
  if (!vaultName.test(vault.name)) throw Error('Invalid vault name.');
  const response = await send(request, region, 'GET', '/-/vaults/' + vault.name, undefined, signal);
  const output = await response.json();
  if (output?.VaultARN !== vault.arn || output.VaultName !== vault.name) throw Error('Glacier returned a different vault.');
  return output;
}
