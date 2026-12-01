// Mirror the existing local Create/Put storage limits without treating
// HTTP header normalization as user input repair. Native validation is final.
export const blobMetadataMaxFields = 32;
const maxEncodedBytes = 8 * 1024;

export function blobUploadMetadata(rows) {
  const invalid = error => ({headers: null, error});
  if (rows.length > blobMetadataMaxFields) return invalid('size');
  const seen = new Set(), headers = [];
  let bytes = 2; // surrounding braces of the stored JSON object
  for (const {name, value} of rows) {
    if (name === '' && value === '') continue; // optional unused row
    if (typeof name !== 'string' || name.length > 128 ||
        !/^[A-Za-z_]/.test(name) || /[^A-Za-z0-9_]/.test(name)) return invalid('name');
    const key = name.toLowerCase();
    if (seen.has(key)) return invalid('duplicate');
    if (typeof value !== 'string' || /[^\x20-\x7e]/.test(value)) return invalid('characters');
    if (value !== value.trim()) return invalid('spacing');
    if (value.length > maxEncodedBytes) return invalid('size');
    // Go's metadata JSON also escapes <, > and &, which cost six bytes each.
    bytes += (headers.length ? 1 : 0) + key.length + 3 + JSON.stringify(value).length
      + 5 * (value.match(/[<>&]/g)?.length || 0);
    if (bytes > maxEncodedBytes) return invalid('size');
    seen.add(key);
    headers.push(['x-ms-meta-' + key, value]);
  }
  return {headers: Object.fromEntries(headers), error: ''};
}
