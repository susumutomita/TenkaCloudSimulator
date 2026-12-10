// Pure helpers for the Outposts site address panel.
export const SITE_ID = /^(arn:aws([a-z-]+)?:outposts:[a-z\d-]+:\d{12}:site\/)?(os-[a-f0-9]{17})$/;
export const ADDRESS_TYPES = ['OPERATING_ADDRESS', 'SHIPPING_ADDRESS'];
// Member, English label, Japanese label, required by the official Address shape.
export const ADDRESS_FIELDS = [
  ['ContactName', 'Contact name', '連絡先の氏名', true], ['ContactPhoneNumber', 'Contact phone number', '連絡先の電話番号', true],
  ['AddressLine1', 'Address line 1', '住所 1', true], ['AddressLine2', 'Address line 2', '住所 2', false],
  ['AddressLine3', 'Address line 3', '住所 3', false], ['City', 'City', '市区町村', true],
  ['StateOrRegion', 'State or region', '都道府県', true], ['DistrictOrCounty', 'District or county', '地区', false],
  ['Municipality', 'Municipality', '市町村', false], ['PostalCode', 'Postal code', '郵便番号', true],
  ['CountryCode', 'Country code (two capital letters)', '国コード（大文字 2 文字）', true],
];

export function validSiteId(value) {
  return SITE_ID.test(String(value || '').trim());
}

export function addressPath(siteId, type) {
  return '/sites/' + encodeURIComponent(String(siteId).trim()) + '/address' + (type ? '?AddressType=' + encodeURIComponent(type) : '');
}

// The members the official shape requires and that are still empty.
export function missingRequired(values) {
  return ADDRESS_FIELDS.filter(([key, , , required]) => required && !String(values?.[key] ?? '').trim()).map(([key]) => key);
}

// Only members the person filled in are sent: a replacement carries the whole address.
export function addressBody(type, values) {
  const address = {};
  for (const [key] of ADDRESS_FIELDS) {
    const value = String(values?.[key] ?? '');
    if (value.trim()) address[key] = value;
  }
  return {AddressType: type, Address: address};
}

// An empty body is a valid answer (204 or 200 without content), not an error.
// A body that is not JSON (a proxy page, for example) is marked, never thrown,
// so the caller can report the HTTP status instead of a parser message.
export function readBody(text) {
  if (!text || !text.trim()) return {};
  try {
    const body = JSON.parse(text);
    return body && typeof body === 'object' ? body : {unreadable: true};
  } catch {
    return {unreadable: true};
  }
}

export function errorMessage(status, body) {
  return (body && !body.unreadable && (body.message || body.Message)) || 'HTTP ' + status;
}

export function formValues(address) {
  return Object.fromEntries(ADDRESS_FIELDS.filter(([key]) => address?.[key] !== undefined).map(([key]) => [key, address[key]]));
}
