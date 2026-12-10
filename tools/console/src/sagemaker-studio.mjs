// Pure helpers for the SageMaker projects and domains overview.
export const MAX_PAGES = 50;

// Follows the list operation's own continuation token until it ends, so the
// overview shows every stored row and not only the first page. A response
// with no body counts as an empty page; a token that repeats stops the walk.
export async function collectPages(fetchPage, list) {
  const rows = [];
  const seen = new Set();
  let token = '';
  for (let page = 0; page < MAX_PAGES; page++) {
    const out = (await fetchPage(token ? {[list.inputToken]: token} : {})) || {};
    rows.push(...(Array.isArray(out[list.items]) ? out[list.items] : []));
    token = out[list.outputToken] || '';
    if (!token) return {rows, complete: true};
    if (seen.has(token)) break;
    seen.add(token);
  }
  return {rows, complete: false};
}

// One row per domain: the connection metadata comes from DescribeDomain, a
// domain whose description failed keeps its listed identity and says so.
export function domainRows(listed, described, failures = {}) {
  return listed.map(item => {
    const detail = described[item.DomainId];
    return {
      id: item.DomainId,
      name: item.DomainName || '',
      status: detail?.Status || item.Status || '',
      vpc: detail?.VpcId || '',
      subnets: Array.isArray(detail?.SubnetIds) ? detail.SubnetIds.join(', ') : '',
      access: detail?.AppNetworkAccessType || '',
      unavailable: !detail,
      error: detail ? '' : failures[item.DomainId] || '',
    };
  });
}

export function projectRows(listed) {
  return listed.map(item => ({
    id: item.ProjectId || '',
    name: item.ProjectName || '',
    status: item.ProjectStatus || '',
    description: item.ProjectDescription || '',
  }));
}
