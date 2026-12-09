const nameSegment = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/;
const namespace = 'http://s3.amazonaws.com/doc/2006-03-01/';
const xmlns = 'http://www.w3.org/2000/xmlns/';

// The two classes the simulator saves as a bucket default and object label.
export const savedStorageClasses = ['STANDARD', 'INTELLIGENT_TIERING'];

export function defaultStorageClassPath(bucket) {
  return typeof bucket==='string' && nameSegment.exec(bucket)?.[0]===bucket ? '/'+bucket+'?default-storage-class' : null;
}

// Only the simulator's successful DefaultStorageClassConfiguration names a
// saved class. An error envelope, extra content or an unknown value is never
// shown as the bucket default.
export function savedDefaultStorageClass(xml) {
  const root=xml?.documentElement;
  if (xml?.doctype || root?.localName!=='DefaultStorageClassConfiguration' || root.namespaceURI!==namespace ||
      !Array.from(root.attributes).every(attribute=>attribute.namespaceURI===xmlns)) return null;
  const elements=Array.from(root.childNodes).filter(node=>node.nodeType!==3);
  if (elements.length!==1 || Array.from(root.childNodes).some(node=>node.nodeType===3 && node.textContent.trim()!=='')) return null;
  const [field]=elements;
  if (field.nodeType!==1 || field.localName!=='DefaultStorageClass' || field.namespaceURI!==namespace ||
      field.attributes.length!==0 || !Array.from(field.childNodes).every(node=>node.nodeType===3)) return null;
  return savedStorageClasses.includes(field.textContent) ? field.textContent : null;
}

export function defaultStorageClassBody(value) {
  return savedStorageClasses.includes(value)
    ? '<DefaultStorageClassConfiguration xmlns="'+namespace+'"><DefaultStorageClass>'+value+'</DefaultStorageClass></DefaultStorageClassConfiguration>'
    : null;
}

// Saves the selected class, then reads the bucket again. matches is false
// when the simulator reports a different class than the one sent, so the
// page never shows that as a successful save. read throws when the saved
// value cannot be read.
export async function saveDefaultStorageClass(request,path,value,read) {
  const body=defaultStorageClassBody(value);
  if (!path || !body) throw Error('Choose a default storage class.');
  // The operation requires a body checksum, as SDKs send for it.
  const digest=await crypto.subtle.digest('SHA-256',new TextEncoder().encode(body));
  const checksum=btoa(String.fromCharCode(...new Uint8Array(digest)));
  await request(path,{method:'PUT',body,headers:{'Content-Type':'application/xml','x-amz-checksum-sha256':checksum}});
  const saved=await read(request,path);
  return {saved,matches:saved===value};
}
