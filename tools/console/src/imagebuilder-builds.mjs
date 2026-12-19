// Pure helpers for the EC2 Image Builder panel. Every value shown comes from a
// response of the simulator's own REST API and is checked against the Region it
// was asked for before it is displayed.
export const imageBuilderOperations = ['ListImages', 'ListImageBuildVersions', 'ListImagePipelines', 'StartImagePipelineExecution', 'CancelImageCreation', 'DeleteImage'];

const imageArn = /^arn:aws:imagebuilder:([a-z0-9-]+):([0-9]{12}):image\/([a-z0-9_-]+)\/([0-9]+\.[0-9]+\.[0-9]+)\/([0-9]+)$/;
const pipelineArn = /^arn:aws:imagebuilder:([a-z0-9-]+):([0-9]{12}):image-pipeline\/([a-z0-9_-]+)$/;
const imageVersionArn = /^arn:aws:imagebuilder:([a-z0-9-]+):([0-9]{12}):image\/([a-z0-9_-]+)\/([0-9]+\.[0-9]+\.[0-9]+)$/;
// AVAILABLE, CANCELLED and FAILED are the statuses an image can end in.
const terminalStatuses = ['AVAILABLE', 'CANCELLED', 'FAILED'];
// A Region holds at most 200 local images, and a page lists at most 25.
export const maxImages = 200;
export const maxPages = 20;

export function imageBuilderService(service) {
  return service?.model === 'imagebuilder' && imageBuilderOperations.every(operation => service.operations?.includes(operation));
}

export const isTerminal = status => terminalStatuses.includes(status);

// The version ARNs of a ListImages response that belong to the Region.
export function versionArns(output, region) {
  if (!Array.isArray(output?.imageVersionList)) throw Error('Invalid Image Builder image list.');
  return output.imageVersionList.map(item => {
    const m = imageVersionArn.exec(item?.arn);
    if (!m || m[1] !== region) throw Error('Image Builder returned an image of another Region.');
    return item.arn;
  });
}

// One table row per build version, oldest first within a version.
export function buildRows(summaries, region) {
  const rows = [];
  for (const item of summaries) {
    const m = imageArn.exec(item?.arn);
    if (!m || m[1] !== region) throw Error('Image Builder returned an image of another Region.');
    const status = item.state?.status;
    if (typeof status !== 'string' || !status) throw Error('Image Builder returned an image without a status.');
    rows.push({key: item.arn, arn: item.arn, name: m[3], version: m[4], build: Number(m[5]), status,
      reason: typeof item.state.reason === 'string' ? item.state.reason : '', created: item.dateCreated || '',
      terminal: isTerminal(status), source: item.sourcePipelineName || ''});
  }
  return rows.sort((a, b) => a.name.localeCompare(b.name) || a.version.localeCompare(b.version, undefined, {numeric: true}) || a.build - b.build);
}

export function pipelineOptions(output, region) {
  if (!Array.isArray(output?.imagePipelineList)) throw Error('Invalid Image Builder pipeline list.');
  return output.imagePipelineList.map(item => {
    const m = pipelineArn.exec(item?.arn);
    if (!m || m[1] !== region) throw Error('Image Builder returned a pipeline of another Region.');
    return {value: item.arn, label: m[3], description: item.status === 'DISABLED' ? 'DISABLED' : ''};
  });
}

// An answer with no body (HTTP 204, or 200 with nothing) is an empty result.
// An error is shown as the service reported it.
export async function readAnswer(response) {
  const text = await response.text();
  let body = {};
  if (text.trim()) {
    try { body = JSON.parse(text); } catch { body = null; }
  }
  if (response.ok === false) {
    throw Error(typeof body?.message === 'string' && body.message ? body.message : 'Image Builder returned HTTP ' + response.status + '.');
  }
  if (body === null || typeof body !== 'object' || Array.isArray(body)) throw Error('Image Builder returned an unreadable answer.');
  return body;
}

export function nextToken(output, seen) {
  const token = output?.nextToken;
  if (token === undefined || token === null) return '';
  if (typeof token !== 'string' || !token || seen.has(token)) throw Error('Invalid Image Builder page token.');
  seen.add(token);
  return token;
}
