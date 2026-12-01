export const KEY_VAULT = 'Microsoft.KeyVault/vaults';

const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);

export function keyVaultInScope(item, subscription, group) {
  if (!subscription || item?.type !== KEY_VAULT || typeof item.id !== 'string') return false;
  const path = item.id.split('/');
  return path.length === 9 && path[0] === '' && path[1] === 'subscriptions' && path[2] === subscription &&
    path[3] === 'resourceGroups' && !!path[4] && (!group || path[4] === group) && path[5] === 'providers' &&
    path[6] + '/' + path[7] === KEY_VAULT && !!path[8] && path[8] === item.name;
}

export function keyVaultMatches(detail, item, subscription, group) {
  return keyVaultInScope(item, subscription, group) &&
    detail?.type === KEY_VAULT && detail.id === item.id && detail.name === item.name;
}

// Vaults_Get supplies only declared metadata. Do not compute an effective
// firewall, resolve references, expose rule members, or assume Azure defaults.
export function savedKeyVaultNetwork(detail) {
  const properties = detail?.properties;
  if (!object(properties)) return null;
  const hasACL = Object.hasOwn(properties, 'networkAcls');
  const acl = hasACL ? properties.networkAcls : {};
  if (!object(acl)) return null;
  const settings = {};
  for (const [source, key] of [[properties, 'publicNetworkAccess'], [acl, 'defaultAction'], [acl, 'bypass']]) {
    if (!Object.hasOwn(source, key)) continue;
    if (typeof source[key] !== 'string') return null;
    settings[key] = source[key];
  }
  return settings;
}
