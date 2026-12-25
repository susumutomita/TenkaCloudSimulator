// The canonical text of an IPv6 CIDR block without host bits, or ''.
export function ec2IPv6Prefix(raw) {
  const [address,bits,...rest]=typeof raw==='string'?raw.split('/'):[];
  if (rest.length||!/^[0-9a-f:]{2,39}$/i.test(address)||!/^(0|[1-9][0-9]?|1[01][0-9]|12[0-8])$/.test(bits)) return '';
  let host;
  try {host=new URL('http://['+address+']/').hostname.slice(1,-1);} catch {return '';}
  const [head,tail]=host.split('::').map(part=>part?part.split(':'):[]);
  const groups=tail?[...head,...Array(8-head.length-tail.length).fill('0'),...tail]:head;
  const value=groups.reduce((sum,group)=>sum<<16n|BigInt('0x'+group),0n);
  return value&((1n<<BigInt(128-bits))-1n)?'':host+'/'+bits;
}
