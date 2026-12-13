// Pure helpers for the re:Post Private access panel. Every request is the
// operation's modeled REST route; the panel stores nothing of its own.
export const spaceRoles = ['ADMINISTRATOR', 'EXPERT', 'MODERATOR', 'SUPPORTREQUESTOR'];
export const accessorMax = 128;
export const accessOperations = ['RegisterAdmin', 'DeregisterAdmin', 'BatchAddRole', 'BatchRemoveRole', 'GetSpace'];

// accessorProblem mirrors the simulator's bound: 1 to 128 characters, no white space or control characters.
export function accessorProblem(text) {
  if (typeof text !== 'string' || !text) return 'empty';
  if ([...text].length > accessorMax) return 'long';
  if (/[\s\u0000-\u001f\u007f-\u009f]/u.test(text)) return 'space';
  return '';
}

// accessRoute returns the method, path and body of one access operation.
export function accessRoute(operation, spaceId, input) {
  const base = '/spaces/' + encodeURIComponent(spaceId);
  switch (operation) {
    case 'GetSpace': return {method: 'GET', path: base};
    case 'RegisterAdmin': return {method: 'POST', path: base + '/admins/' + encodeURIComponent(input.adminId)};
    case 'DeregisterAdmin': return {method: 'DELETE', path: base + '/admins/' + encodeURIComponent(input.adminId)};
    case 'BatchAddRole': return {method: 'POST', path: base + '/roles', body: {accessorIds: input.accessorIds, role: input.role}};
    case 'BatchRemoveRole': return {method: 'PATCH', path: base + '/roles', body: {accessorIds: input.accessorIds, role: input.role}};
    default: throw Error('Unknown re:Post Private access operation.');
  }
}

// accessView validates a GetSpace response and returns sorted administrator and role rows.
export function accessView(space, spaceId) {
  if (!space || space.spaceId !== spaceId) throw Error('Invalid re:Post Private space response.');
  const admins = space.userAdmins ?? [];
  if (!Array.isArray(admins) || !admins.every(id => typeof id === 'string' && id)) throw Error('Invalid administrator list.');
  const roles = space.roles ?? {};
  const rows = Object.entries(roles).map(([accessorId, held]) => {
    if (!Array.isArray(held) || !held.length || !held.every(role => spaceRoles.includes(role))) throw Error('Invalid role list.');
    return {accessorId, roles: [...held].sort((a, b) => spaceRoles.indexOf(a) - spaceRoles.indexOf(b))};
  }).sort((a, b) => a.accessorId < b.accessorId ? -1 : a.accessorId > b.accessorId ? 1 : 0);
  return {admins: [...admins], rows};
}

export async function accessCall(request, region, operation, spaceId, input, signal) {
  const route = accessRoute(operation, spaceId, input ?? {});
  const response = await request(route.path, {
    method: route.method, signal, redirect: 'error',
    headers: {'Content-Type': 'application/json', 'X-Simulator-Region': region},
    ...(route.body ? {body: JSON.stringify(route.body)} : {}),
  });
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (!response.ok) throw Error(output.message || output.__type || String(response.status));
  if (operation === 'GetSpace') return accessView(output, spaceId);
  if (operation === 'BatchAddRole' || operation === 'BatchRemoveRole') {
    const reported = output.addedAccessorIds ?? output.removedAccessorIds;
    if (!Array.isArray(reported) || !Array.isArray(output.errors) || output.errors.length ||
        reported.length !== input.accessorIds.length) throw Error('re:Post Private reported a different update.');
  }
  return output;
}
