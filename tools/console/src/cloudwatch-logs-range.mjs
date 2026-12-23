const minutes = {minute: 1, hour: 60, day: 1440, week: 10080};
export const relativeLogRanges = [['5m', 5, 'minute'], ['30m', 30, 'minute'], ['1h', 1, 'hour'], ['12h', 12, 'hour'], ['1d', 1, 'day'], ['1w', 1, 'week']]
  .map(([key, amount, unit]) => ({key, amount, unit, type: 'relative'}));
export const logRangeUnits = Object.keys(minutes);

// The bounds of GetLogEvents: startTime is included and endTime is not, so a
// range includes its last selected second.
export function logTimeBounds(value, now = Date.now()) {
  if (!value) return {};
  if (value.type === 'relative') return {startTime: Math.max(0, now - value.amount * minutes[value.unit] * 60000)};
  return {startTime: Date.parse(value.startDate), endTime: Date.parse(value.endDate) + 1000};
}

export function logTimeProblem(value) {
  if (!value) return 'choose';
  if (value.type === 'relative') return Number.isSafeInteger(value.amount) && value.amount > 0 && minutes[value.unit] ? '' : 'amount';
  const {startTime, endTime} = logTimeBounds(value);
  if (Number.isNaN(startTime) || Number.isNaN(endTime)) return 'dates';
  if (startTime < 0) return 'epoch';
  return startTime < endTime ? '' : 'order';
}
