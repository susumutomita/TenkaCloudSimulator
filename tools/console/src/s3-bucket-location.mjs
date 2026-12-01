const nameSegment = /^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$/;
const namespace = 'http://s3.amazonaws.com/doc/2006-03-01/';
const xmlns = 'http://www.w3.org/2000/xmlns/';
const supportedRegions = new Set(['us-east-1','us-west-2','ap-northeast-1','eu-west-1']);

export function bucketLocationPath(bucket) {
  return typeof bucket==='string' && nameSegment.exec(bucket)?.[0]===bucket ? '/'+bucket+'?location' : null;
}

// Only the simulator's successful LocationConstraint XML can state a
// region. Its empty element is the documented us-east-1 representation;
// a missing response, error envelope, or unknown value is never that default.
export function savedBucketRegion(xml) {
  const root=xml?.documentElement;
  if (xml?.doctype || root?.localName!=='LocationConstraint' || root.namespaceURI!==namespace ||
      !Array.from(root.attributes).every(attribute=>attribute.namespaceURI===xmlns) ||
      !Array.from(root.childNodes).every(node=>node.nodeType===3)) return null;
  if (root.textContent==='') return 'us-east-1';
  return supportedRegions.has(root.textContent) ? root.textContent : null;
}
