export const SERVICE_BUS_QUEUE = 'Microsoft.ServiceBus/namespaces/queues';

const object = value => value !== null && typeof value === 'object' && !Array.isArray(value);
const text = value => typeof value === 'string';
const boolean = value => typeof value === 'boolean';
const deliveryFields = {
  maxDeliveryCount: value => Number.isInteger(value) && value >= 1 && value <= 2000,
  lockDuration: text,
  defaultMessageTimeToLive: text,
  requiresSession: boolean,
  deadLetteringOnMessageExpiration: boolean,
  forwardTo: text,
  forwardDeadLetteredMessagesTo: text,
};

export function serviceBusQueueInScope(item, subscription, group, namespace) {
  if (!subscription || !group || !namespace || item?.type !== SERVICE_BUS_QUEUE || typeof item.id !== 'string') return false;
  const path = item.id.split('/');
  return path.length === 11 && path[0] === '' && path[1] === 'subscriptions' && path[2] === subscription &&
    path[3] === 'resourceGroups' && path[4] === group && path[5] === 'providers' &&
    path[6] === 'Microsoft.ServiceBus' && path[7] === 'namespaces' && path[8] === namespace &&
    path[9] === 'queues' && !!path[10] && path[10] === item.name;
}

export function serviceBusQueueMatches(detail, item, subscription, group, namespace) {
  return serviceBusQueueInScope(item, subscription, group, namespace) &&
    detail?.type === SERVICE_BUS_QUEUE && detail.id === item.id && detail.name === item.name;
}

// The existing native read is authoritative. Project only declared settings;
// never derive defaults, traverse forwarding targets, or infer runtime state.
export function savedServiceBusQueueDelivery(detail) {
  const properties = detail?.properties;
  if (!object(properties)) return null;
  const settings = {};
  for (const [field, admit] of Object.entries(deliveryFields)) {
    if (!Object.hasOwn(properties, field)) continue;
    if (!admit(properties[field])) return null;
    settings[field] = properties[field];
  }
  return settings;
}
