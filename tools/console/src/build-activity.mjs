import {codeBuildPages, describeBuilds} from './codebuild-builds.mjs';

// Every build that the simulator runs or ran in the Region, the newest first.
export async function recentBuilds(request, region, signal) {
  const ids = await codeBuildPages(request, region, 'ListBuilds', {}, 'ids', signal);
  return (await describeBuilds(request, region, ids, signal)).sort((a, b) => (b.startTime ?? 0) - (a.startTime ?? 0));
}

const lineLimit = 1000;

// The last lines of a build's log, the oldest one first. It is null if the
// build has no log, or has none yet.
export async function buildLog(request, region, logs, inEmulator, signal) {
  const {groupName: group, streamName: stream} = logs ?? {};
  if (!group || !stream) return null;
  try {
    if (inEmulator) {
      const response = await request('/_simulator/v1/emulator-resources/log-events?' + new URLSearchParams({region, group, stream}), {signal});
      const answer = await response.json();
      return {lines: answer.Items.map(event => event.message), truncated: answer.Truncated === true};
    }
    const response = await request('/', {method: 'POST', signal, body: JSON.stringify({logGroupName: group, logStreamName: stream, startFromHead: false, limit: lineLimit}),
      headers: {'Content-Type': 'application/x-amz-json-1.1', 'X-Amz-Target': 'Logs_20140328.GetLogEvents', 'X-Simulator-Service': 'logs', 'X-Simulator-Region': region}});
    const {events} = await response.json();
    return {lines: events.map(event => event.message), truncated: events.length >= lineLimit};
  } catch (failure) {
    if (failure.status === 404 || /ResourceNotFoundException/.test(failure.code ?? failure.message)) return null;
    throw failure;
  }
}

export function buildKind(build) {
  return {IN_PROGRESS: 'in-progress', SUCCEEDED: 'success', STOPPED: 'stopped'}[build.buildStatus] ?? 'error';
}

// The time that a build or a phase took, or has taken until now.
export function elapsed(work, now) {
  if (typeof work.startTime !== 'number') return '—';
  const seconds = Math.max(0, Math.round((work.endTime ?? now / 1000) - work.startTime));
  return Math.floor(seconds / 60) + ':' + String(seconds % 60).padStart(2, '0');
}

// Why a phase did not succeed.
export function phaseReason(phase) {
  return (phase.contexts ?? []).map(context => context.message).filter(Boolean).join(' ');
}
