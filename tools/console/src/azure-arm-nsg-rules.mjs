// NetworkSecurityGroups_Get returns the canonical resource ID and inline
// properties.securityRules. Keep the projection tied to the selected ARM scope.
export const NETWORK_SECURITY_GROUP = 'Microsoft.Network/networkSecurityGroups';

const namePattern = /^[A-Za-z0-9](?:[A-Za-z0-9_.-]{0,78}[A-Za-z0-9_])?$/;
const protocols = new Set(['Tcp', 'Udp', 'Icmp', 'Esp', 'Ah', '*']);
const actions = new Set(['Allow', 'Deny']);
const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);

export function networkSecurityGroupInScope(item, subscription, group) {
  if (!subscription || item?.type !== NETWORK_SECURITY_GROUP || typeof item.id !== 'string') return false;
  const path = item.id.split('/');
  return path.length === 9 && path[0] === '' && path[1] === 'subscriptions' && path[2] === subscription &&
    path[3] === 'resourceGroups' && !!path[4] && (!group || path[4] === group) && path[5] === 'providers' &&
    path[6] + '/' + path[7] === NETWORK_SECURITY_GROUP && !!path[8] && path[8] === item.name;
}

export function networkSecurityGroupMatches(document, item, subscription, group) {
  return networkSecurityGroupInScope(item, subscription, group) &&
    document?.type === NETWORK_SECURITY_GROUP && document.id === item.id && document.name === item.name;
}

function savedValues(properties, singular, plural) {
  const single = properties[singular], values = properties[plural];
  if (single !== undefined && typeof single !== 'string') return null;
  if (values !== undefined && (!Array.isArray(values) || !values.every(x => typeof x === 'string'))) return null;
  return [...(single === undefined ? [] : [single]), ...(values ?? [])];
}

// A missing optional array on an otherwise valid document means no custom
// rules. A malformed array or row is not an empty or partial configuration.
export function savedNetworkSecurityRules(document) {
  const properties = document?.properties;
  if (!object(properties)) return null;
  const rules = properties.securityRules === undefined ? [] : properties.securityRules;
  if (!Array.isArray(rules)) return null;

  const result = {Inbound: [], Outbound: []};
  const names = new Set(), slots = new Set();
  for (const rule of rules) {
    const p = rule?.properties;
    if (!object(p) || typeof rule.name !== 'string' || !namePattern.test(rule.name) ||
      rule.id !== document.id + '/securityRules/' + rule.name ||
      (p.direction !== 'Inbound' && p.direction !== 'Outbound') || !actions.has(p.access) || !protocols.has(p.protocol) ||
      !Number.isInteger(p.priority) || p.priority < 100 || p.priority > 4096) return null;

    const name = rule.name.toLowerCase(), slot = p.direction + '/' + p.priority;
    if (names.has(name) || slots.has(slot)) return null;
    names.add(name);
    slots.add(slot);
    const source = savedValues(p, 'sourceAddressPrefix', 'sourceAddressPrefixes');
    const sourcePorts = savedValues(p, 'sourcePortRange', 'sourcePortRanges');
    const destination = savedValues(p, 'destinationAddressPrefix', 'destinationAddressPrefixes');
    const destinationPorts = savedValues(p, 'destinationPortRange', 'destinationPortRanges');
    if (!source || !sourcePorts || !destination || !destinationPorts) return null;
    result[p.direction].push({name: rule.name, priority: p.priority, protocol: p.protocol, action: p.access,
      source, sourcePorts, destination, destinationPorts});
  }
  for (const list of Object.values(result)) list.sort((a, b) => a.priority - b.priority);
  return result;
}
