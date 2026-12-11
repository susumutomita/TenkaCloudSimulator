// Native AWS CodeBuild build calls. The simulator runs one build fixture: the
// inline buildspec of a NO_SOURCE project whose commands are only true, false
// and sleep, evaluated on the simulator clock. The panel lists what the API
// lists and offers StartBuild, StopBuild and BatchDeleteBuilds.
export const codeBuildTarget = 'CodeBuild_20161006';
export const codeBuildOperations = ['ListProjects', 'ListBuildsForProject', 'BatchGetBuilds', 'StartBuild', 'StopBuild', 'BatchDeleteBuilds'];
const maxPages = 200;
// BatchGetBuilds takes at most 100 IDs.
const batch = 100;

// Whether the selected service is the one this panel drives.
export function codeBuildPanel(service) {
  return service?.model === 'codebuild' && codeBuildOperations.every(operation => service.operations?.includes(operation));
}

// An empty body is a valid answer (DeleteProject answers HTTP 200 without
// content). A body that is not a JSON object is marked, so the caller
// reports the status instead of a parser error.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' && !Array.isArray(body) ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  return (body && !body.unreadable && (body.message || body.Message)) || 'HTTP ' + status;
}

// One operation, returning its decoded output.
export async function codeBuildCall(request, region, operation, input, signal) {
  const response = await request('/', {method: 'POST', signal, redirect: 'error', body: JSON.stringify(input ?? {}),
    headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': codeBuildTarget + '.' + operation, 'X-Simulator-Service': 'codebuild', 'X-Simulator-Region': region}});
  const body = readBody(await response.text());
  if (!response.ok || body.unreadable) throw Error(errorMessage(response.status, body));
  return body;
}

// Follows nextToken until the list ends, so the console shows what the API lists.
export async function codeBuildPages(request, region, operation, input, member, signal) {
  const items = [];
  let token;
  for (let page = 0; page < maxPages; page++) {
    const output = await codeBuildCall(request, region, operation, token ? {...input, nextToken: token} : input, signal);
    if (!Array.isArray(output[member])) throw Error('Unexpected ' + operation + ' response.');
    items.push(...output[member]);
    token = output.nextToken;
    if (!token) return items;
  }
  throw Error(operation + ' did not finish within ' + maxPages + ' pages.');
}

export function listProjects(request, region, signal) {
  return codeBuildPages(request, region, 'ListProjects', {}, 'projects', signal);
}

// Every build of one project, newest build number first, as the API orders them.
export async function listBuilds(request, region, project, signal) {
  const ids = await codeBuildPages(request, region, 'ListBuildsForProject', {projectName: project}, 'ids', signal);
  const builds = [];
  for (let start = 0; start < ids.length; start += batch) {
    const output = await codeBuildCall(request, region, 'BatchGetBuilds', {ids: ids.slice(start, start + batch)}, signal);
    if (!Array.isArray(output.builds)) throw Error('Unexpected BatchGetBuilds response.');
    builds.push(...output.builds);
  }
  return builds;
}

// JSON 1.1 timestamps are epoch seconds.
export function buildTime(seconds) {
  return typeof seconds === 'number' && Number.isFinite(seconds) ? new Date(Math.round(seconds * 1000)).toISOString() : '-';
}

// The phases of a build as one line, for example "INSTALL SUCCEEDED 2s".
export function phaseSummary(build) {
  return (Array.isArray(build?.phases) ? build.phases : []).map(phase =>
    [phase.phaseType, phase.phaseStatus, typeof phase.durationInSeconds === 'number' ? phase.durationInSeconds + 's' : '']
      .filter(Boolean).join(' ')).join(' / ');
}

// BatchDeleteBuilds reports a build it kept in buildsNotDeleted.
export async function deleteBuild(request, region, id, signal) {
  const output = await codeBuildCall(request, region, 'BatchDeleteBuilds', {ids: [id]}, signal);
  const kept = Array.isArray(output.buildsNotDeleted) ? output.buildsNotDeleted[0] : null;
  if (kept) throw Error('The build was not deleted: ' + (kept.statusCode || 'unknown reason') + '.');
  return output;
}

// One list section of the panel. Each load aborts the load before it, and
// only the latest load may publish, so an answer for an earlier selection
// never replaces the current one. The section keeps its own error.
export function sectionLoader(publish) {
  let controller = null;
  return {
    load(key, work) {
      controller?.abort();
      const own = controller = new AbortController();
      publish({key, loading: true, items: null, error: null});
      return work(own.signal).then(
        items => {if (controller === own) publish({key, loading: false, items, error: null});},
        error => {if (controller === own) publish({key, loading: false, items: null, error: error.message});});
    },
    clear() {
      controller?.abort();
      controller = null;
      publish({key: null, loading: false, items: null, error: null});
    },
  };
}

// The build a write button acts on: only a build that was loaded for the
// project that is selected now.
export function writeTarget(section, project, buildId) {
  if (!project || section?.key !== project || section.loading || !Array.isArray(section.items)) return null;
  return section.items.find(build => build.id === buildId && build.projectName === project) ?? null;
}
