const BUCKETS = '/_simulator/providers/gcp/storage/v1/b';
const bucketSegment = /^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$/;
const locationCode = /^[A-Z][A-Z0-9-]{1,31}$/;
const positiveDecimal = /^[1-9]\d{0,19}$/;
const timestamp = /^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d{1,9})?Z$/;
const matches = (rule, value) => typeof value === 'string' && rule.test(value);
const isTimestamp = value => matches(timestamp, value) && Number.isFinite(Date.parse(value));

export class BucketConfigurationError extends Error {
  constructor(code) {
    super(code);
    this.code = code;
  }
}

// The list selection supplies a resource name and the native project number;
// neither supplies permission. The existing authenticated request and owner
// check are required on every read. No bucket incarnation token is supported.
export async function readBucketConfiguration(request, bucket, signal) {
  const name = bucket?.name, number = bucket?.projectNumber;
  if (typeof request !== 'function' || !matches(bucketSegment, name) || !matches(positiveDecimal, number)) {
    throw new BucketConfigurationError('selection');
  }
  const response = await request(`${BUCKETS}/${encodeURIComponent(name)}`, {method: 'GET', redirect: 'error', signal});
  if (!response?.ok) throw new BucketConfigurationError('request');
  let data;
  try { data = await response.json(); }
  catch { throw new BucketConfigurationError('metadata'); }
  if (data?.kind !== 'storage#bucket' || data.id !== name || data.name !== name || data.projectNumber !== number ||
      !matches(locationCode, data.location) || data.storageClass !== 'STANDARD' ||
      !matches(positiveDecimal, data.metageneration) || !isTimestamp(data.timeCreated) || !isTimestamp(data.updated)) {
    throw new BucketConfigurationError('metadata');
  }
  const {location, storageClass, metageneration, timeCreated, updated} = data;
  return {name, projectNumber: number, location, storageClass, metageneration, timeCreated, updated};
}
