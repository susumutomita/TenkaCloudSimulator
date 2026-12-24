import {InvalidList} from './emulator-resources.mjs';

const text = value => typeof value === 'string';

// Reads the events, the resources or the outputs of one stack of the AWS
// Emulator. partial says that a part that the simulator makes is missing.
export async function readStack(request, list, region, stack, signal) {
  const response = await request('/_simulator/v1/emulator-resources/' + list + '?' + new URLSearchParams({region, stack}), {signal});
  const answer = await response.json().catch(failure => { throw failure instanceof SyntaxError ? new InvalidList() : failure; });
  const named = list === 'stack-outputs' ? item => text(item?.key) && text(item.value) : item => text(item?.logical) && text(item.status);
  if (answer?.Service !== list || answer.Region !== region || !Array.isArray(answer.Items) || !answer.Items.every(named)) throw new InvalidList();
  return {items: answer.Items, truncated: answer.Truncated === true, partial: answer.Partial === true};
}

// Whether the stack still changes. The console shows a rollback as a failure,
// but its events go on. An incomplete stack waits for the simulator's part.
export const stackChanges = status => status.endsWith('_IN_PROGRESS') || status === 'INCOMPLETE';

// The time as CloudFormation shows it, to the second and with the zone.
export function eventTime(value, locale) {
  const at = new Date(value);
  return !value || Number.isNaN(at.getTime()) ? '—' : at.toLocaleString(locale, {year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false, timeZoneName: 'short'});
}

// The rows that contain the words, in what the table shows or behind it.
export function matchingRows(items, words) {
  const wanted = words.trim().toLowerCase();
  return wanted ? items.filter(item => Object.values(item).some(value => text(value) && value.toLowerCase().includes(wanted))) : items;
}
