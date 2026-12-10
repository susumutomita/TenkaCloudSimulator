// Shapes the EventBridge delivery listing of the simulator. The rows are what
// the engine recorded; nothing is derived from the event or the target.
export const deliveriesPath = region => '/_simulator/v1/events/' + encodeURIComponent(region) + '/deliveries';

const text = value => typeof value === 'string';

export function deliveryRows(data) {
  if (!Array.isArray(data?.deliveries)) throw Error('Invalid delivery list response.');
  return data.deliveries.map(item => {
    if (!item || !Number.isInteger(item.sequence) || !['DELIVERED', 'FAILED'].includes(item.status)
        || !['eventBus', 'rule', 'targetId', 'targetArn', 'eventId', 'detail', 'at'].every(name => text(item[name]))) {
      throw Error('Invalid delivery record.');
    }
    return {sequence: item.sequence, bus: item.eventBus, rule: item.rule, targetId: item.targetId, targetArn: item.targetArn,
      eventId: item.eventId, status: item.status, detail: item.detail, at: item.at};
  });
}

export function deliverySummary(rows) {
  const failed = rows.filter(row => row.status === 'FAILED').length;
  return {delivered: rows.length - failed, failed};
}
