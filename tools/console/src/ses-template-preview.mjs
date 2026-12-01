const operation = 'TestRenderEmailTemplate';
const nativeTemplates = '/v2/email/templates';
const sourceDigest = '5a78307a831baa7f46132735d4b6eb56b10792a1596d342dfbe6586fca668f84';
// The ordinary SES name range includes a leading hyphen. Continue to exclude
// names starting with a dot and any path or delimiter characters.
const namePattern = /^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,127}$/;
const limit = 256 * 1024;
const size = text => new TextEncoder().encode(text).length;
const validName = name => typeof name === 'string' && namePattern.exec(name)?.[0] === name;
const plainObject = value => value !== null && typeof value === 'object' && !Array.isArray(value);

function failure(code) { return Object.assign(new Error('SES template preview: '+code),{previewCode:code}); }
export function sesPreviewFailure(error) { return error?.previewCode ?? 'unavailable'; }

export function sesPreviewSelection({capabilities,authenticationRequired,service,resource,selected,detail,region}) {
  const catalog = capabilities?.services?.catalog, template = selected?.TemplateName;
  // Presentation only. The existing native SES route authorizes the one
  // exact template ARN, independently of the normal List/Get permissions.
  if (authenticationRequired !== true || capabilities?.consoleScope != null ||
      !Array.isArray(capabilities?.regions) || !capabilities.regions.includes(region) || catalog?.descriptors !== '/_simulator/v1/catalog/aws' ||
      !Array.isArray(catalog.services) || !catalog.services.some(row=>row?.model === 'sesv2' &&
        row.serviceId === 'SESv2' && row.protocol === 'rest-json') ||
      service?.model !== 'sesv2' || service.serviceId !== 'SESv2' || service.protocol !== 'rest-json' ||
      service.apiVersion !== '2019-09-27' || service.iamPrefix !== 'ses' || service.signingName !== 'ses' || service.global ||
      service.source?.sha256 !== sourceDigest || !Array.isArray(service.operations) ||
      !['ListEmailTemplates','GetEmailTemplate',operation].every(name=>service.operations.filter(value=>value===name).length===1) ||
      resource?.kind !== 'emailTemplate' || resource.nameWire !== 'TemplateName' ||
      !Array.isArray(service.resources) || !service.resources.includes(resource) ||
      !validName(template) || detail?.TemplateName !== template || !plainObject(detail.TemplateContent)) return null;
  const {list,read} = resource.operations ?? {};
  if (list?.name !== 'ListEmailTemplates' || list.method !== 'GET' || list.uri !== nativeTemplates ||
      list.items !== 'TemplatesMetadata' || list.itemName !== 'TemplateName' ||
      read?.name !== 'GetEmailTemplate' || read.method !== 'GET' || read.uri !== nativeTemplates+'/{TemplateName}' ||
      read.lookup !== 'TemplateName') return null;
  return {template,region};
}

export function sesPreviewBody(data) {
  if (typeof data !== 'string' || data.length > limit || size(data) > limit) throw failure('invalid-data');
  let values;
  try { values = JSON.parse(data); } catch { throw failure('invalid-data'); }
  if (!plainObject(values) || Object.values(values).some(value=>typeof value !== 'string')) throw failure('invalid-data');
  // Preserve the inner JSON verbatim. Native SES, not JSON.parse, detects
  // duplicate keys and checks referenced names/unsupported template syntax.
  const body = JSON.stringify({TemplateData:data});
  if (size(body) > limit) throw failure('invalid-data');
  return body;
}

export async function renderSESTemplatePreview({request,selection,data,signal}) {
  if (typeof request !== 'function' || !validName(selection?.template) || typeof selection.region !== 'string') throw failure('unavailable');
  const body = sesPreviewBody(data);
  signal.throwIfAborted();
  const response = await request(nativeTemplates+'/'+encodeURIComponent(selection.template)+'/render',{
    method:'POST', signal, mode:'same-origin', credentials:'same-origin', redirect:'error',
    headers:{'Content-Type':'application/json','X-Simulator-Service':'ses','X-Simulator-Region':selection.region},
    body,
  });
  signal.throwIfAborted();
  if (response?.redirected || response?.status !== 200 || !response.ok) {
    const problems = {400:'invalid-preview',401:'denied',403:'denied',404:'missing',429:'busy'};
    throw failure(response?.redirected ? 'unavailable' : problems[response?.status] ?? 'unavailable');
  }
  if (response.headers.get('content-type')?.split(';')[0].trim().toLowerCase() !== 'application/json') throw failure('unavailable');
  let result;
  try { result = await response.json(); } catch { throw failure('unavailable'); }
  signal.throwIfAborted();
  const mime = result?.RenderedTemplate;
  if (!plainObject(result) || Object.keys(result).length !== 1 || typeof mime !== 'string' ||
      mime.length === 0 || mime.length > limit || size(mime) > limit || !mime.includes('MIME-Version: 1.0\r\n')) throw failure('unavailable');
  return mime;
}
