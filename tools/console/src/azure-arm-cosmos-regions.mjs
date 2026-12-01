export const COSMOS_ACCOUNT_TYPE = 'Microsoft.DocumentDB/databaseAccounts';

const isObject = value => value !== null && typeof value === 'object' && !Array.isArray(value);

export function cosmosAccountInScope(item, subscription, group) {
  if (!subscription || item?.type !== COSMOS_ACCOUNT_TYPE || typeof item.id !== 'string') return false;
  const path = item.id.split('/');
  return path.length === 9 && path[0] === '' && path[1] === 'subscriptions' && path[2] === subscription &&
    path[3] === 'resourceGroups' && !!path[4] && (!group || path[4] === group) && path[5] === 'providers' &&
    path[6] + '/' + path[7] === COSMOS_ACCOUNT_TYPE && !!path[8] && path[8] === item.name;
}

export function cosmosAccountMatches(detail, item, subscription, group) {
  return cosmosAccountInScope(item, subscription, group) &&
    detail?.type === COSMOS_ACCOUNT_TYPE && detail.id === item.id && detail.name === item.name;
}

// Inspect saved settings only. The ARM provider can preserve an omitted
// priority or zone-redundancy flag; neither implies a stored value.
export function savedCosmosRegions(detail) {
  const settings = detail?.properties?.locations;
  if (!Array.isArray(settings) || !settings.length) return null;
  const regions = new Set(), priorities = new Set();
  const rows = [];
  for (const entry of settings) {
    if (!isObject(entry) || typeof entry.locationName !== 'string' || !entry.locationName.trim()) return null;
    // Region admission belongs to the provider. Preserve the actual saved
    // spelling rather than rebuilding a client Region allowlist or normalizer.
    const region = entry.locationName;
    if (regions.has(region)) return null;
    regions.add(region);
    const hasPriority = Object.hasOwn(entry, 'failoverPriority');
    const priority = hasPriority ? entry.failoverPriority : null;
    const hasZones = Object.hasOwn(entry, 'isZoneRedundant');
    if ((hasPriority && (!Number.isInteger(priority) || priority < 0 || priority >= settings.length || priorities.has(priority))) ||
      (hasZones && typeof entry.isZoneRedundant !== 'boolean')) return null;
    if (hasPriority) priorities.add(priority);
    rows.push({region:entry.locationName, priority, zoneRedundant:hasZones ? entry.isZoneRedundant : null});
  }
  // Numeric order for explicitly saved priorities. Missing settings stay
  // visibly unset and do not become a quota, role, or effective ordering.
  return rows.sort((a,b) => (a.priority ?? Infinity) - (b.priority ?? Infinity));
}
