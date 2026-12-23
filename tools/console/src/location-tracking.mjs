// Pure helpers of the Amazon Location geofence, tracker and place search panel.

export const SERVICE = 'geo';
export const eventsPath = region => '/_simulator/v1/location/' + encodeURIComponent(region) + '/events';

// Success bodies may be empty (AssociateTrackerConsumer answers 200 with no members).
export function parseBody(text) {
  return text ? JSON.parse(text) : {};
}

export function errorText(status, body) {
  return body?.Message || body?.message || 'HTTP ' + status;
}

// The console's shared request function throws Error("<status>: <message>")
// for a refused call; failureAnswer turns that back into a status and body.
export function failureAnswer(error) {
  const match = /^(\d{3}): ([\s\S]*)$/.exec(error?.message || '');
  if (!match) throw error;
  return {status: Number(match[1]), ok: false, body: {Message: match[2]}};
}

// collectPages follows NextToken until the last page: the first request is
// tokenless and each returned token is sent with the next one. fetchPage(token)
// resolves to one list body. A repeated token stops with an error.
export async function collectPages(fetchPage, member) {
  const items = [];
  const seen = new Set();
  let token;
  for (;;) {
    const body = await fetchPage(token);
    items.push(...(body[member] || []));
    token = body.NextToken;
    if (!token) return items;
    if (seen.has(token)) throw Error('The service repeated a page token.');
    seen.add(token);
  }
}

export function pageBody(token, extra = {}) {
  return JSON.stringify(token ? {...extra, NextToken: token} : extra);
}

// geometryInput builds the official Geometry member from the form. A polygon
// is one closed ring typed as JSON [[lon, lat], ...]; a circle is a center
// and a radius in meters. Validation of the rules stays with the service.
export function geometryInput(form) {
  if (form.kind === 'circle') {
    const lon = Number(form.lon), lat = Number(form.lat), radius = Number(form.radius);
    if (![form.lon, form.lat, form.radius].every(v => String(v).trim() !== '') || ![lon, lat, radius].every(Number.isFinite)) {
      throw Error('Enter the center longitude, latitude and the radius in meters.');
    }
    return {Circle: {Center: [lon, lat], Radius: radius}};
  }
  let ring;
  try {
    ring = JSON.parse(form.ring);
  } catch {
    throw Error('The ring must be JSON such as [[139.7,35.6],[139.8,35.6],[139.8,35.7],[139.7,35.6]].');
  }
  if (!Array.isArray(ring) || !ring.every(p => Array.isArray(p) && p.length === 2 && p.every(n => typeof n === 'number' && Number.isFinite(n)))) {
    throw Error('The ring must be a list of [longitude, latitude] pairs.');
  }
  return {Polygon: [ring]};
}

export function geometryText(geometry) {
  if (geometry?.Circle) return 'Circle ' + geometry.Circle.Center.join(', ') + ' r=' + geometry.Circle.Radius + ' m';
  if (geometry?.Polygon) return 'Polygon (' + geometry.Polygon.reduce((n, ring) => n + ring.length, 0) + ' vertices)';
  if (geometry?.MultiPolygon) return 'MultiPolygon (' + geometry.MultiPolygon.length + ' polygons)';
  return '';
}

export function fenceRows(entries) {
  return entries.map(e => ({key: e.GeofenceId, id: e.GeofenceId, geometry: geometryText(e.Geometry), status: e.Status, updated: e.UpdateTime,
    properties: Object.entries(e.GeofenceProperties || {}).map(([k, v]) => k + '=' + v).join(', ')}));
}

export function positionRows(entries) {
  return entries.map(e => ({key: e.DeviceId, device: e.DeviceId, position: (e.Position || []).join(', '), sample: e.SampleTime,
    accuracy: e.Accuracy ? String(e.Accuracy.Horizontal) + ' m' : ''}));
}

// Only Esri and Grab indexes return a relevance; a missing one is shown as such.
export function placeRows(results) {
  return results.map((r, i) => ({key: String(i), label: r.Place.Label, position: r.Place.Geometry.Point.join(', '), relevance: r.Relevance === undefined ? '-' : String(r.Relevance)}));
}

export function eventRows(data) {
  if (!Array.isArray(data?.events)) throw Error('Invalid event list response.');
  return data.events.map(e => ({key: e.id, time: e.time, type: e.detail?.EventType || '', kind: e['detail-type'] || '',
    device: e.detail?.DeviceId || '', geofence: e.detail?.GeofenceId || '', position: (e.detail?.Position || []).join(', ')}));
}

// Batch answers report refused entries in Errors; they are shown, never hidden by a success notice.
export function batchFailures(body, idMember) {
  return (body?.Errors || []).map(e => (e[idMember] || '') + ': ' + (e.Error?.Code || '') + ' ' + (e.Error?.Message || ''));
}

// Section state for one selected resource. Every selection starts from an
// empty state, so nothing of the previous resource can be shown or used.
export function selectResource(name) {
  return {name: name || '', status: name ? 'loading' : 'none', items: [], error: null};
}

// sectionResult applies a list answer for name. An answer for a resource that
// is no longer selected is ignored.
export function sectionResult(state, name, items, error) {
  if (state.name !== name) return state;
  if (error) return {...state, status: 'error', items: [], error};
  return {...state, status: 'loaded', items, error: null};
}

// A write uses only the resource whose own list answered.
export function canWrite(state) {
  return !!state.name && state.status === 'loaded';
}

// Collections a tracker can still be linked to, by name; a linked one is
// recognised by the name at the end of its ARN.
export function linkableCollections(collections, consumers) {
  const linked = new Set(consumers.map(c => c.arn.slice(c.arn.lastIndexOf('/') + 1)));
  return collections.map(c => c.CollectionName).filter(name => !linked.has(name));
}
