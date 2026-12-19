// Native AWS IoT Wireless calls for the wireless device panel. Every value
// shown comes from a response of the simulator's own REST API. The generic
// catalog descriptors leave out ListWirelessDevices, TestWirelessDevice and
// GetWirelessDeviceStatistics, which have custom handlers.
export const wirelessDeviceOperations = ['ListWirelessDevices', 'TestWirelessDevice', 'GetWirelessDeviceStatistics'];

export function wirelessDevicePanel(service, resource) {
  return service?.model === 'iotwireless' && resource?.kind === 'wirelessDevice' &&
    wirelessDeviceOperations.every(operation => service.operations?.includes(operation));
}

// An empty body (HTTP 204, or 200 without content) is an empty object.
export function parseBody(text) {
  if (typeof text !== 'string' || !text.trim()) return {};
  return JSON.parse(text);
}

export async function call(request, region, method, path, query = {}, signal) {
  const suffix = Object.keys(query).length ? '?' + new URLSearchParams(query).toString() : '';
  const response = await request(path + suffix, {method, signal, redirect: 'error',
    headers: {'X-Simulator-Service': 'iotwireless', 'X-Simulator-Region': region}});
  let body;
  try { body = parseBody(await response.text()); } catch { body = null; }
  if (response.ok === false) {
    const message = typeof body?.Message === 'string' && body.Message ? body.Message : typeof body?.message === 'string' && body.message ? body.message : '';
    throw Error(message || 'AWS IoT Wireless returned HTTP ' + response.status + '.');
  }
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('Invalid AWS IoT Wireless response.');
  return body;
}

// One element of a ListWirelessDevices page.
export function deviceRow(item) {
  if (typeof item?.Id !== 'string' || !item.Id || typeof item.Arn !== 'string') throw Error('Invalid AWS IoT Wireless device.');
  const text = value => typeof value === 'string' ? value : '';
  return {id: item.Id, arn: item.Arn, name: text(item.Name), type: text(item.Type), destination: text(item.DestinationName),
    devEui: text(item.LoRaWAN?.DevEui), lastUplink: text(item.LastUplinkReceivedAt)};
}

// One page of devices. token is the NextToken of the previous page, or ''
// for the first page, which is sent without a token.
export async function listDevicesPage(request, region, token, signal) {
  const output = await call(request, region, 'GET', '/wireless-devices', token ? {nextToken: token} : {}, signal);
  if (!Array.isArray(output.WirelessDeviceList)) throw Error('Invalid AWS IoT Wireless device list.');
  const next = output.NextToken;
  if (next !== undefined && next !== null && (typeof next !== 'string' || !next || next === token)) throw Error('Invalid AWS IoT Wireless page token.');
  return {rows: output.WirelessDeviceList.map(deviceRow), next: next || ''};
}

// Page tokens: index 0 is always the tokenless first page; the NextToken a
// page returns is stored at the following index.
export function nextPages(pages, index, next) {
  const kept = pages.slice(0, index + 1);
  if (next) kept[index + 1] = next;
  return kept;
}

export async function deviceStatistics(request, region, id, signal) {
  const output = await call(request, region, 'GET', '/wireless-devices/' + encodeURIComponent(id) + '/statistics', {}, signal);
  if (output.WirelessDeviceId !== id) throw Error('Invalid AWS IoT Wireless device statistics.');
  return {id, lastUplink: typeof output.LastUplinkReceivedAt === 'string' ? output.LastUplinkReceivedAt : ''};
}

export async function testDevice(request, region, id, signal) {
  const output = await call(request, region, 'POST', '/wireless-devices/' + encodeURIComponent(id) + '/test', {}, signal);
  return typeof output.Result === 'string' ? output.Result : '';
}
