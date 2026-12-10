// Requests and response checks of the Aurora DSQL cluster panel. The panel
// uses the same rest-json operations an SDK uses and shows what they return.

export const dsqlPanelOperations = ['GetCluster', 'GetClusterPolicy', 'PutClusterPolicy', 'DeleteClusterPolicy'];

const identifierPattern = /^[a-z0-9]{26}$/;

// dsqlPanelRequest builds one request. A policy change carries the version the
// panel read as expectedPolicyVersion, so a change made elsewhere in between is
// refused by the service instead of being overwritten. Without a read version
// the member is left out; an empty value is never sent.
export function dsqlPanelRequest(operation, identifier, region, input = {}) {
  if (!identifierPattern.test(identifier)) throw Error('Invalid Aurora DSQL cluster identifier.');
  const headers = {'X-Simulator-Service': 'dsql', 'X-Simulator-Region': region};
  const cluster = '/cluster/' + identifier;
  if (operation === 'GetCluster') return {path: cluster, options: {method: 'GET', headers}};
  if (operation === 'GetClusterPolicy') return {path: cluster + '/policy', options: {method: 'GET', headers}};
  if (operation === 'PutClusterPolicy') {
    if (typeof input.policy !== 'string' || !input.policy.trim()) throw Error('Enter a policy document.');
    const body = {policy: input.policy};
    if (input.version) body.expectedPolicyVersion = input.version;
    if (input.bypass) body.bypassPolicyLockoutSafetyCheck = true;
    return {path: cluster + '/policy', options: {method: 'POST',
      headers: {...headers, 'Content-Type': 'application/json'}, body: JSON.stringify(body)}};
  }
  if (operation === 'DeleteClusterPolicy') {
    const query = input.version ? '?expected-policy-version=' + encodeURIComponent(input.version) : '';
    return {path: cluster + '/policy' + query, options: {method: 'DELETE', headers}};
  }
  throw Error('Unknown Aurora DSQL panel operation.');
}

// clusterFacts checks that a GetCluster output describes the requested cluster
// and projects the members the panel shows. Peers are the named clusters other
// than the cluster itself, each with the Region its ARN carries.
export function clusterFacts(output, identifier) {
  const encryption = output?.encryptionDetails ?? {}, regional = output?.multiRegionProperties ?? {};
  const clusters = regional.clusters ?? [];
  if (output?.identifier !== identifier || typeof output.arn !== 'string' || !output.arn ||
      typeof output.status !== 'string' || !output.status || typeof output.deletionProtectionEnabled !== 'boolean' ||
      !Array.isArray(clusters) || !clusters.every(arn => typeof arn === 'string' && arn))
    throw Error('Invalid Aurora DSQL cluster response.');
  return {
    arn: output.arn, status: output.status, deletionProtection: output.deletionProtectionEnabled,
    encryptionType: encryption.encryptionType || '', encryptionStatus: encryption.encryptionStatus || '',
    kmsKeyArn: encryption.kmsKeyArn || '', witnessRegion: regional.witnessRegion || '',
    peers: clusters.filter(arn => arn !== output.arn).map(arn => ({arn, region: arn.split(':')[3] || ''})),
  };
}

function policyVersion(output) {
  if (typeof output?.policyVersion !== 'string' || !output.policyVersion) throw Error('Invalid Aurora DSQL policy response.');
  return output.policyVersion;
}

// dsqlPanelCall sends one operation and returns its checked result: the raw
// output and the projected facts for GetCluster, {policy, version} for
// GetClusterPolicy and {version} for the two policy changes.
export async function dsqlPanelCall(request, region, operation, identifier, input, signal) {
  const {path, options} = dsqlPanelRequest(operation, identifier, region, input);
  const response = await request(path, {...options, signal, redirect: 'error'});
  const text = await response.text();
  const output = text ? JSON.parse(text) : {};
  if (operation === 'GetCluster') return {output, facts: clusterFacts(output, identifier)};
  const version = policyVersion(output);
  if (operation !== 'GetClusterPolicy') return {version};
  if (typeof output.policy !== 'string' || !output.policy) throw Error('Invalid Aurora DSQL policy response.');
  return {policy: output.policy, version};
}

// readClusterPolicy reads the attached policy. ResourceNotFoundException for
// the resource type "policy" after a successful GetCluster means that no policy
// is attached; the service's own message is kept for display. Every other
// failure is thrown, including a ResourceNotFoundException for the cluster
// itself, which may have been deleted between the two reads.
export async function readClusterPolicy(request, region, identifier, signal) {
  try {
    return {...await dsqlPanelCall(request, region, 'GetClusterPolicy', identifier, {}, signal), attached: true};
  } catch (error) {
    if (error?.code !== 'ResourceNotFoundException' || error.resourceType !== 'policy') throw error;
    return {attached: false, policy: '', version: '', message: error.message};
  }
}
