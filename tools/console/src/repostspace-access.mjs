// Pure helpers for the re:Post Private access panel. Every request is the
// operation's modeled REST route; the panel stores nothing of its own.
export const accessorMax = 128;

// A space and a channel each hold their own role map. The operations, the
// roles and the member names of one never apply to the other. The panel reads
// the members in `shown` again after a change, so nothing else shows them.
const scopes = {
  space: {
    read: 'GetSpace', grant: 'BatchAddRole', revoke: 'BatchRemoveRole', held: 'roles', member: 'role',
    roles: ['ADMINISTRATOR', 'EXPERT', 'MODERATOR', 'SUPPORTREQUESTOR'], administrators: ['RegisterAdmin', 'DeregisterAdmin'], shown: ['userAdmins', 'roles'],
  },
  channel: {
    read: 'GetChannel', grant: 'BatchAddChannelRoleToAccessors', revoke: 'BatchRemoveChannelRoleFromAccessors', held: 'channelRoles', member: 'channelRole',
    roles: ['ASKER', 'EXPERT', 'MODERATOR', 'SUPPORTREQUESTOR'], administrators: [], shown: ['channelRoles'],
  },
};

// rePostTarget names the space or channel whose access records the detail page shows, or null.
export function rePostTarget(service, resource, detail) {
  if (service?.model !== 'repostspace' || !Object.hasOwn(scopes, resource?.kind)) return null;
  const scope = scopes[resource.kind];
  const ids = resource.kind === 'space' ? {spaceId: detail?.spaceId} : {spaceId: detail?.spaceId, channelId: detail?.channelId};
  const operations = [scope.read, scope.grant, scope.revoke, ...scope.administrators];
  if (!Object.values(ids).every(id => typeof id === 'string' && id) || !operations.every(name => service.operations.includes(name))) return null;
  return {...scope, ids, key: Object.values(ids).join('/')};
}

// accessorProblem mirrors the simulator's bound: 1 to 128 characters, no white space or control characters, no dot segment.
export function accessorProblem(text) {
  if (typeof text !== 'string' || !text) return 'empty';
  if ([...text].length > accessorMax) return 'long';
  if (text === '.' || text === '..') return 'dots';
  if (/[\s\u0000-\u001f\u007f-\u009f]/u.test(text)) return 'space';
  return '';
}

// accessRoute returns the method, path and body of one access operation.
export function accessRoute(operation, target, input) {
  const {spaceId, channelId} = target.ids;
  const base = '/spaces/' + encodeURIComponent(spaceId) + (channelId ? '/channels/' + encodeURIComponent(channelId) : '');
  const roles = method => ({method, path: base + '/roles', body: {accessorIds: input.accessorIds, [target.member]: input.role}});
  switch (operation) {
    case target.read: return {method: 'GET', path: base};
    case target.grant: return roles('POST');
    case target.revoke: return roles('PATCH');
  }
  if (!target.administrators.includes(operation)) throw Error('Unknown re:Post Private access operation.');
  return {method: operation === 'RegisterAdmin' ? 'POST' : 'DELETE', path: base + '/admins/' + encodeURIComponent(input.adminId)};
}

// accessView validates a GetSpace or GetChannel response and returns administrators and sorted role rows.
export function accessView(record, target) {
  if (!record || !Object.entries(target.ids).every(([member, id]) => record[member] === id)) throw Error('Invalid re:Post Private response.');
  const admins = record.userAdmins ?? [];
  if (!Array.isArray(admins) || !admins.every(id => typeof id === 'string' && id)) throw Error('Invalid administrator list.');
  const rows = Object.entries(record[target.held] ?? {}).map(([accessorId, held]) => {
    if (!Array.isArray(held) || !held.length || !held.every(role => target.roles.includes(role))) throw Error('Invalid role list.');
    return {accessorId, roles: [...held].sort((a, b) => target.roles.indexOf(a) - target.roles.indexOf(b))};
  }).sort((a, b) => a.accessorId < b.accessorId ? -1 : a.accessorId > b.accessorId ? 1 : 0);
  return {admins: [...admins], rows};
}

export async function accessCall(request, region, operation, target, input, signal) {
  const route = accessRoute(operation, target, input ?? {});
  const response = await request(route.path, {
    method: route.method, signal, redirect: 'error',
    // Without the service name an unsigned REST path is a request to Amazon S3.
    headers: {'Content-Type': 'application/json', 'X-Simulator-Service': 'repostspace', 'X-Simulator-Region': region},
    ...(route.body ? {body: JSON.stringify(route.body)} : {}),
  });
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.__type || String(response.status));
  if (operation === target.read) return accessView(output, target);
  if (operation === target.grant || operation === target.revoke) {
    const reported = output.addedAccessorIds ?? output.removedAccessorIds;
    if (!Array.isArray(reported) || !Array.isArray(output.errors) || output.errors.length ||
        reported.length !== input.accessorIds.length) throw Error('re:Post Private reported a different update.');
  }
  return output;
}
