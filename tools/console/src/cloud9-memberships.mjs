export const membershipOperations = [
  'DescribeEnvironmentMemberships', 'CreateEnvironmentMembership',
  'UpdateEnvironmentMembership', 'DeleteEnvironmentMembership',
];

export async function cloud9MembershipCall(request, region, environmentId, operation, input, signal) {
  if (!membershipOperations.includes(operation)) throw Error('Unknown Cloud9 membership operation.');
  const response = await request('/', {
    method: 'POST', signal, redirect: 'error',
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Simulator-Region': region,
      'X-Amz-Target': 'AWSCloud9WorkspaceManagementService.' + operation},
    body: JSON.stringify({...input, environmentId}),
  });
  const output = await response.json();
  if (!response.ok) throw Error(output.message || output.__type || String(response.status));
  if (operation === 'DeleteEnvironmentMembership') return output;
  const rows = operation === 'DescribeEnvironmentMemberships' ? output.memberships : [output.membership];
  if (!Array.isArray(rows) || !rows.every(row => row?.environmentId === environmentId &&
      typeof row.userArn === 'string' && row.userArn && typeof row.userId === 'string' && row.userId &&
      ['owner','read-only','read-write'].includes(row.permissions))) throw Error('Invalid Cloud9 membership response.');
  if (operation !== 'DescribeEnvironmentMemberships' &&
      (rows[0].userArn !== input.userArn || rows[0].permissions !== input.permissions))
    throw Error('Cloud9 returned a different membership.');
  return output;
}
