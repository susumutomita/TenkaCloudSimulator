const endpoint = '/_simulator/providers/gcp/clouderrorreporting/v1beta1';
const reference = '/_simulator/docs/gcp-error-reporting.html';
const projectID = /^[a-z][a-z0-9-]{4,28}[a-z0-9]$/;
const groupID = /^[A-Za-z0-9_-]{22}$/;
const statuses = ['OPEN', 'ACKNOWLEDGED', 'RESOLVED', 'MUTED'];

export function errorReportingScope(scope) {
  return scope?.console === true && projectID.test(scope.project ?? '') && scope.location === 'global' &&
    scope.endpoint === endpoint && scope.reference === reference && Array.isArray(scope.methods) &&
    ['events.list', 'groupStats.list', 'groups.get', 'groups.update'].every(m => scope.methods.includes(m)) ? scope : null;
}

export function errorReportingClient(request, configuration) {
  const scope = errorReportingScope(configuration);
  if (!scope) throw Error('Error Reporting is unavailable for this project.');
  const base = endpoint + '/projects/' + scope.project;
  function groupPath(id) {
    if (!groupID.test(id)) throw Error('Invalid error group identifier.');
    return base + '/groups/' + id;
  }
  async function query(path, options) {
    const response = await request(path, {...options, redirect: 'error'});
    const body = await response.json();
    options.signal.throwIfAborted();
    if (!response.ok) throw Error('Error Reporting request failed.');
    return body;
  }
  async function list(kind, period, token, signal, id) {
    const args = new URLSearchParams({pageSize: '25', 'timeRange.period': period});
    const member = kind === 'groupStats' ? 'errorGroupStats' : 'errorEvents';
    if (token) args.set('pageToken', token);
    if (id) { groupPath(id); args.set('groupId', id); }
    const data = await query(base + '/' + kind + '?' + args, {method: 'GET', signal});
    if (!Array.isArray(data[member]) || typeof (data.nextPageToken ?? '') !== 'string') throw Error('Invalid Error Reporting response.');
    return {items: data[member], next: data.nextPageToken || ''};
  }
  return {
    groups: (period, token, signal) => list('groupStats', period, token, signal),
    events: (id, period, token, signal) => list('events', period, token, signal, id),
    get: (id, signal) => query(groupPath(id), {method: 'GET', signal}),
    update(group, status, signal) {
      if (!statuses.includes(status) || group.name !== 'projects/' + scope.project + '/groups/' + group.groupId) throw Error('Invalid group update.');
      return query(groupPath(group.groupId), {method: 'PUT', signal, headers: {'Content-Type':'application/json'},
        body: JSON.stringify({name: group.name, groupId: group.groupId, resolutionStatus: status, trackingIssues: group.trackingIssues || []})});
    }
  };
}
