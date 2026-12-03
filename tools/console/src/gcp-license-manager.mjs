const idPattern = /^[a-z](?:[a-z0-9-]{0,61}[a-z0-9])?$/;
const endpoint = '/_simulator/providers/gcp/licensemanager/v1';

export function licenseScope(value) {
  if (value?.endpoint !== endpoint || value.reference !== '/_simulator/docs/gcp-license-manager.html' ||
      !idPattern.test(value.project || '')) return null;
  for (const list of [value.regions,value.products]) {
    if (!Array.isArray(list) || list.length === 0 || list.length > 16 ||
        !list.every(id => typeof id === 'string' && idPattern.test(id)) || new Set(list).size !== list.length) return null;
  }
  return value;
}

export function licenseCapabilitiesForPrincipal(session,epoch,principal,discovered) {
  if (!session || epoch === 0) return session;
  const current=discovered?.epoch === epoch && discovered.principal === principal;
  return {...session,gcpLicenseManager:current ? discovered.license : undefined};
}
