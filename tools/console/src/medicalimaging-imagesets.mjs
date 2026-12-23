// Pure helpers for the AWS HealthImaging image sets panel. Every value shown
// comes from a response of the simulator's own REST API and is checked
// against the Region it was asked for before it is displayed.
export const medicalImagingOperations = ['ListDatastores', 'SearchImageSets', 'DeleteImageSet'];

const datastoreArn = /^arn:aws:medical-imaging:([a-z0-9-]+):([0-9]{12}):datastore\/([0-9a-z]{32})$/;
const imageSetId = /^[0-9a-z]{32}$/;
// A Region holds at most 100 data stores and a data store at most 1000 image
// sets (the quota and a simulator limit); a page lists at most 50.
export const maxPages = 21;

export function medicalImagingService(service) {
  return service?.model === 'medical-imaging' && medicalImagingOperations.every(operation => service.operations?.includes(operation));
}

// Data store options of the Region, named by their names.
export function datastoreOptions(output, region) {
  if (!Array.isArray(output?.datastoreSummaries)) throw Error('Invalid HealthImaging data store list.');
  return output.datastoreSummaries.map(item => {
    const m = datastoreArn.exec(item?.datastoreArn);
    if (!m || m[1] !== region || m[3] !== item.datastoreId) throw Error('HealthImaging returned a data store of another Region.');
    return {value: item.datastoreId, label: typeof item.datastoreName === 'string' ? item.datastoreName : item.datastoreId,
      description: typeof item.datastoreStatus === 'string' ? item.datastoreStatus : ''};
  });
}

const text = value => typeof value === 'string' ? value : '';

// One table row per image set summary.
export function imageSetRows(output) {
  if (!Array.isArray(output?.imageSetsMetadataSummaries)) throw Error('Invalid HealthImaging image set list.');
  return output.imageSetsMetadataSummaries.map(item => {
    if (!imageSetId.test(item?.imageSetId)) throw Error('HealthImaging returned an invalid image set ID.');
    const tags = item.DICOMTags && typeof item.DICOMTags === 'object' ? item.DICOMTags : {};
    return {key: item.imageSetId, id: item.imageSetId, patient: text(tags.DICOMPatientId), study: text(tags.DICOMStudyInstanceUID),
      series: text(tags.DICOMSeriesInstanceUID), modality: text(tags.DICOMSeriesModality),
      version: Number.isInteger(item.version) ? item.version : null, primary: item.isPrimary === true};
  });
}

// An answer with no body (HTTP 204, or 200 with nothing) is an empty result.
// An error is shown as the service reported it.
export async function readAnswer(response) {
  const body = await response.text();
  let value = {};
  if (body.trim()) {
    try { value = JSON.parse(body); } catch { value = null; }
  }
  if (response.ok === false) {
    throw Error(typeof value?.message === 'string' && value.message ? value.message : 'HealthImaging returned HTTP ' + response.status + '.');
  }
  if (value === null || typeof value !== 'object' || Array.isArray(value)) throw Error('HealthImaging returned an unreadable answer.');
  return value;
}

export function nextToken(output, seen) {
  const token = output?.nextToken;
  if (token === undefined || token === null) return '';
  if (typeof token !== 'string' || !token || seen.has(token)) throw Error('Invalid HealthImaging page token.');
  seen.add(token);
  return token;
}

// pages follows every page: the first request has no token and each later
// one sends the token the previous page returned.
export async function pages(fetchPage, read) {
  const items = [], seen = new Set();
  let token = '';
  for (let page = 0; ; page++) {
    if (page === maxPages) throw Error('HealthImaging returned more pages than a data store can hold.');
    const output = await fetchPage(token);
    items.push(...read(output));
    token = nextToken(output, seen);
    if (!token) return items;
  }
}
