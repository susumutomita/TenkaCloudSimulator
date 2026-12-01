// Same bounded IDs as the native REST store. An opened Stage receipt, not
// the typed stage name or the latest deployment, selects the saved snapshot.
const localID = /^[a-f0-9]{10}$/;
const localStage = /^[A-Za-z0-9_-]{1,128}$/;
const regions = new Set(['us-east-1','us-west-2','ap-northeast-1','eu-west-1']);

export function activeDeploymentPath(region, apiId, stage) {
  if (!regions.has(region) || typeof apiId !== 'string' || !localID.test(apiId)
      || typeof stage?.stageName !== 'string' || !localStage.test(stage.stageName)
      || typeof stage?.deploymentId !== 'string' || !localID.test(stage.deploymentId)) return null;
  return '/restapis/' + apiId + '/deployments/' + stage.deploymentId;
}

export async function readActiveDeployment(request, {region, apiId, stage}, signal) {
  const path = activeDeploymentPath(region, apiId, stage);
  if (!path) throw Error('Invalid active deployment selection.');
  const expectedId = stage.deploymentId;
  signal.throwIfAborted();
  const reply = await request(path, {method:'GET', signal, cache:'no-store', credentials:'same-origin', redirect:'error',
    headers:{'X-Simulator-Service':'apigateway','X-Simulator-Region':region}});
  signal.throwIfAborted();
  if (!reply.ok || reply.status !== 200) throw Error('Active deployment read refused.');
  const value = await reply.json();
  signal.throwIfAborted();
  if (!value || typeof value !== 'object' || Array.isArray(value) || value.id !== expectedId
      || !Number.isFinite(value.createdDate) || value.createdDate <= 0
      || (Object.hasOwn(value,'description') && typeof value.description !== 'string')) {
    throw Error('Invalid active deployment response.');
  }
  // The local wire uses fractional Unix seconds from integer milliseconds.
  const created = new Date(Math.round(value.createdDate * 1000));
  if (!Number.isFinite(created.getTime()) || created.getTime() <= 0) throw Error('Invalid deployment creation time.');
  return {description:value.description ?? '', createdAt:created.toISOString()};
}
