// The public keys, signatures and certificates of node:crypto that the Lambda
// runtime of the AWS Emulator lacks (docs/aws-service-routing.md). This file
// changes nothing by itself: node_compat.cjs loads it when a function uses one
// of its parts. It is for tests on one computer, because the time of a
// calculation depends on the secret numbers in it.
"use strict";

const {createHash, randomBytes} = require("node:crypto");
const {Writable} = require("node:stream");
const {inspect} = require("node:util");

const unsupported = what => new Unsupported(`The AWS Emulator's Lambda runtime does not support ${what}`);
class Unsupported extends Error {}
class Broken extends Error {} // Bytes that are no key, certificate or signature. No caller sees it.

const failure = (Type, code, message) => Object.assign(new Type(message), {code});
// A long text is cut, because it can be a private key.
const cut = (text, longest, size) => text.length > longest ? `${text.slice(0, size)}...` : text;
const received = value => {
  if (value === undefined || value === null) return `${value}`;
  if (typeof value === "function") return `function ${value.name}`;
  if (typeof value === "object") return value.constructor?.name ? `an instance of ${value.constructor.name}` : inspect(value, {depth: -1});
  return `type ${typeof value} (${typeof value === "string" ? `'${cut(value, 28, 25)}'` : String(value)})`;
};
const place = name => name.includes(".") ? "property" : "argument";
const wrongType = (name, kind, value) => failure(TypeError, "ERR_INVALID_ARG_TYPE", `The "${name}" ${place(name)} must be ${kind}. Received ${received(value)}`);
const wrongValue = (name, value, reason = "is invalid") => failure(TypeError, "ERR_INVALID_ARG_VALUE", `The ${place(name)} '${name}' ${reason}. Received ${cut(inspect(value), 128, 128)}`);
const openssl = (number, library, reason, prefix = "") => Object.assign(
  failure(Error, `ERR_OSSL_${prefix}${reason.toUpperCase().replaceAll(" ", "_")}`, `error:${number}:${library} routines::${reason}`), {library: `${library} routines`, reason});
const unreadable = () => openssl("1E08010C", "DECODER", "unsupported");
const invalidJwk = message => failure(TypeError, "ERR_CRYPTO_INVALID_JWK", message);
const incompatible = message => failure(Error, "ERR_CRYPTO_INCOMPATIBLE_KEY_OPTIONS", `The selected key encoding ${message}.`);

// Bytes and numbers.
const buffers = "an instance of ArrayBuffer, Buffer, TypedArray, or DataView";
const isArrayBuffer = value => value instanceof ArrayBuffer || value instanceof SharedArrayBuffer;
const isBytes = value => typeof value === "string" || ArrayBuffer.isView(value) || isArrayBuffer(value);
const bytes = view => Buffer.from(new Uint8Array(view.buffer, view.byteOffset, view.byteLength)); // The caller can change its own later.
const digits64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

// Node.js passes over what is no digit, stops at the first "=" and drops bits
// that fill no byte. The runtime throws an error for some of these texts.
function base64(text) {
  let digits = text.split("=", 1)[0].replace(/-/g, "+").replace(/_/g, "/").replace(/[^A-Za-z0-9+/]/g, "");
  const rest = digits.length % 4;
  if (rest > 0) digits = digits.slice(0, -1) + (rest === 1 ? "" : digits64[digits64.indexOf(digits.at(-1)) & (rest === 2 ? 0x30 : 0x3c)]);
  return Buffer.from(digits, "base64");
}
// The runtime also reads lone surrogates and "ascii" in another way.
function textBytes(text, encoding) {
  if (/^base64(url)?$/i.test(encoding)) return base64(text);
  if (/^ascii$/i.test(encoding)) return Buffer.from(text, "latin1");
  return Buffer.from(typeof encoding !== "string" || /^(utf-?8|buffer)$/i.test(encoding) ? text.toWellFormed() : text, encoding === "buffer" ? "utf8" : encoding);
}
function binary(value, name, encoding) {
  if (typeof value === "string") return textBytes(value, encoding);
  if (isArrayBuffer(value)) return Buffer.from(new Uint8Array(value));
  if (!ArrayBuffer.isView(value)) throw wrongType(name, `of type string or ${buffers}`, value);
  return bytes(value);
}

const number = buffer => BigInt("0x" + (buffer.toString("hex") || "0"));
const bitLength = value => value === 0n ? 0 : value.toString(2).length;
const fixed = (value, size) => Buffer.from(value.toString(16).padStart(size * 2, "0"), "hex");
const shortest = value => value === 0n ? Buffer.alloc(0) : fixed(value, Math.ceil(value.toString(16).length / 2));
const little = buffer => number(Buffer.from(buffer).reverse());
const mod = (value, modulus) => (value % modulus + modulus) % modulus;

function power(base, exponent, modulus) {
  let result = 1n;
  base %= modulus;
  for (const bit of exponent.toString(2)) {
    result = result * result % modulus;
    if (bit === "1") result = result * base % modulus;
  }
  return result % modulus;
}
function inverse(value, modulus) {
  let [a, b, x, y] = [mod(value, modulus), modulus, 1n, 0n];
  while (a > 1n) {
    const quotient = b / a;
    [a, b, x, y] = [b % a, a, y - quotient * x, x];
  }
  return mod(x, modulus);
}
const random = limit => 1n + number(randomBytes(Math.ceil(bitLength(limit) / 8) + 8)) % (limit - 1n); // From 1 to limit - 1.

// Digests by the names that Node.js accepts. The runtime knows only these five.
// The prefixes of a DigestInfo are from RFC 8017, section 9.2.
const digests = {
  md5: {size: 16, info: "3020300c06082a864886f70d020505000410", names: ["ssl3-md5"]},
  sha1: {size: 20, info: "3021300906052b0e03021a05000414", names: ["sha-1", "ssl3-sha1", "rsa-sha1-2"]},
  sha256: {size: 32, info: "3031300d060960864801650304020105000420", names: ["sha-256", "sha2-256", "rsa-sha2-256"]},
  sha384: {size: 48, info: "3041300d060960864801650304020205000430", names: ["sha-384", "sha2-384", "rsa-sha2-384"]},
  sha512: {size: 64, info: "3051300d060960864801650304020305000440", names: ["sha-512", "sha2-512", "rsa-sha2-512"]},
};
const digestNames = new Map(Object.entries(digests).flatMap(([name, {names}]) => [name, `rsa-${name}`, `${name}withrsaencryption`, ...names].map(alias => [alias, name])));
const otherDigest = /sha-?224|sha-?512[-/](224|256)|sha2-(224|512\/)|sha3|shake|keccak|blake2|ripemd|rmd160|sm3|md5-sha1/i;
function digestName(algorithm, error) {
  const name = digestNames.get(algorithm.toLowerCase());
  if (name) return name;
  throw otherDigest.test(algorithm) ? unsupported(`the digest ${algorithm}`) : error;
}
const invalidDigest = algorithm => failure(TypeError, "ERR_CRYPTO_INVALID_DIGEST", `Invalid digest${algorithm === undefined ? "" : `: ${algorithm}`}`);
const digest = (name, ...parts) => {
  const hash = createHash(name);
  for (const part of parts) hash.update(part);
  return hash.digest();
};

// DER. A length has only one form, and nothing may follow the last element of
// a sequence. Node.js accepts bytes after the outermost element.
function element(der, at = 0) {
  let start = at + 2;
  let length = der[at + 1];
  if (length >= 0x80) {
    const size = length & 0x7f;
    if (der[start] === 0) throw new Broken();
    length = Number(number(der.subarray(start, start + size)));
    if (length < 0x80) throw new Broken();
    start += size;
  }
  if (!(start + length <= der.length)) throw new Broken(); // Without a length, this is no number.
  return {tag: der[at], value: der.subarray(start, start + length), raw: der.subarray(at, start + length), end: start + length};
}
function elements(der) {
  const list = [];
  for (let at = 0; at < der.length; at = list.at(-1).end) list.push(element(der, at));
  return list;
}
const inside = (part, tag) => {
  if (part?.tag !== tag) throw new Broken();
  return part.value;
};
const sequence = part => elements(inside(part, 0x30));
const only = ({value}) => {
  const [part, ...rest] = elements(value);
  if (!part || rest.length > 0) throw new Broken();
  return part;
};
// Reads parts that can be missing, each with its tag and its reader, in this order.
const optional = (parts, forms) => {
  let at = 0;
  for (const part of parts) {
    at = forms.findIndex(([tag], index) => index >= at && tag === part.tag) + 1;
    if (at === 0) throw new Broken();
    forms[at - 1][1](part);
  }
};
// The digits of a number have no needless byte in front.
function integer(part) {
  const value = inside(part, 2);
  if (value.length === 0 || value[0] === 0 && value[1] < 0x80 || value[0] === 0xff && value[1] >= 0x80) throw new Broken();
  return value[0] < 0x80 ? number(value) : number(value) - (1n << BigInt(value.length * 8));
}
function bitString(part, tag = 3) {
  const value = inside(part, tag);
  if (value[0] !== 0) throw new Broken();
  return value.subarray(1);
}
function objectId(value) {
  const numbers = [];
  let current = 0n;
  if (value.length === 0 || value.at(-1) >= 0x80) throw new Broken();
  for (const [at, byte] of value.entries()) {
    if (byte === 0x80 && !(value[at - 1] >= 0x80)) throw new Broken(); // A needless zero.
    current = current << 7n | BigInt(byte & 0x7f);
    if (byte < 0x80) {
      numbers.push(current);
      current = 0n;
    }
  }
  const first = numbers[0] < 80n ? numbers[0] / 40n : 2n;
  return [first, numbers[0] - first * 40n, ...numbers.slice(1)].join(".");
}

const tlv = (tag, ...parts) => {
  const value = Buffer.concat(parts);
  const size = shortest(BigInt(value.length));
  return Buffer.concat([Buffer.from(value.length < 0x80 ? [tag, value.length] : [tag, 0x80 + size.length, ...size]), value]);
};
const writtenInteger = value => {
  const content = shortest(value);
  return tlv(2, content[0] < 0x80 ? Buffer.alloc(0) : Buffer.alloc(1), content);
};
const hex = text => Buffer.from(text, "hex");

// PEM. A text can hold several blocks, and lines of text around them.
function* blocks(text) {
  let block;
  for (const line of text.replace(/^\xef\xbb\xbf/, "").split("\n").map(line => line.replace(/[\0-\x20]+$/, ""))) {
    const [, edge, label] = /^-----(BEGIN|END) ([^-]+)-----$/.exec(line) ?? [];
    if (!block) {
      if (edge === "BEGIN") block = {label, lines: []};
    } else if (edge === "END" && label === block.label) {
      yield block;
      block = undefined;
    } else {
      block.lines.push(line);
    }
  }
  if (block) throw new Broken("bad end line");
}
function decoded({lines}) {
  if (lines[0]?.startsWith("Proc-Type:")) throw unsupported("encrypted private keys");
  if (lines[0] === "") lines = lines.slice(1);
  const digits = lines.join("").replace(/\s/g, "");
  if (lines.includes("") || digits.length % 4 > 0 || !/^[A-Za-z0-9+/]*={0,2}$/.test(digits)) throw new Broken("bad base64 decode");
  return base64(digits);
}
const pem = (label, der) => `-----BEGIN ${label}-----\n${der.toString("base64").replace(/.{1,64}/g, "$&\n")}-----END ${label}-----\n`;

// Points of a curve, for ECDSA in Jacobian coordinates [x, y, z] of x/z², y/z³.
const curve = (name, alias, id, size, p, b, n, x, y) => {
  const double = point => {
    const [x1, y1, z1] = point;
    const zz = z1 * z1 % p, yy = y1 * y1 % p, s = 4n * x1 * yy % p, m = 3n * (x1 - zz) * (x1 + zz) % p;
    const x3 = (m * m - 2n * s) % p;
    return [x3, (m * (s - x3) - 8n * yy * yy) % p, 2n * y1 * z1 % p];
  };
  const add = (one, other) => { // The other point is not the one at infinity.
    if (one[2] === 0n) return other;
    const [x1, y1, z1] = one, [x2, y2, z2] = other;
    const zz1 = z1 * z1 % p, zz2 = z2 * z2 % p, u = x1 * zz2 % p, s = y1 * zz2 % p * z2 % p;
    const h = (x2 * zz1 - u) % p, r = (y2 * zz1 % p * z1 - s) % p;
    if (h === 0n) return r === 0n ? double(one) : [1n, 1n, 0n];
    const hh = h * h % p, hhh = h * hh % p, v = u * hh % p;
    const x3 = (r * r - hhh - 2n * v) % p;
    return [x3, (r * (v - x3) - s * hhh) % p, h * z1 % p * z2 % p];
  };
  return {name, alias, id: hex(id), size, p, n, double, add, zero: [1n, 1n, 0n], base: [x, y, 1n], right: value => ((value * value - 3n) * value + b) % p};
};
const curves = [
  curve("P-256", "prime256v1", "2a8648ce3d030107", 32, 2n ** 256n - 2n ** 224n + 2n ** 192n + 2n ** 96n - 1n,
    0x5ac635d8aa3a93e7b3ebbd55769886bc651d06b0cc53b0f63bce3c3e27d2604bn, 0xffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632551n,
    0x6b17d1f2e12c4247f8bce6e563a440f277037d812deb33a0f4a13945d898c296n, 0x4fe342e2fe1a7f9b8ee7eb4a7c0f9e162bce33576b315ececbb6406837bf51f5n),
  curve("P-384", "secp384r1", "2b81040022", 48, 2n ** 384n - 2n ** 128n - 2n ** 96n + 2n ** 32n - 1n,
    0xb3312fa7e23ee7e4988e056be3f82d19181d9c6efe8141120314088f5013875ac656398d8a2ed19d2a85c8edd3ec2aefn,
    0xffffffffffffffffffffffffffffffffffffffffffffffffc7634d81f4372ddf581a0db248b0a77aecec196accc52973n,
    0xaa87ca22be8b05378eb1c71ef320ad746e1d3b628ba79b9859f741e082542a385502f25dbf55296c3a545e3872760ab7n,
    0x3617de4a96262c6f5d9e98bf9292dc29f8f41dbd289a147ce9da3113b5f0b8c00a60b1ce1d7e819d7a431d7c90ea0e5fn),
  curve("P-521", "secp521r1", "2b81040023", 66, 2n ** 521n - 1n,
    0x51953eb9618e1c9a1f929a21a0b68540eea2da725b99b315f3b8b489918ef109e156193951ec7e937b1652c0bd3bb1bf073573df883d2c34f1ef451fd46b503f00n,
    0x1fffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffa51868783bf2f966b7fcc0148f709a5d03bb5c9b8899c47aebb6fb71e91386409n,
    0xc6858e06b70404e9cd9e3ecb662395b4429c648139053fb521f828af606b4d3dbaa14b5e77efe75928fe1dc127a2ffa8de3348b3c1856a429bf97e7e31c2e5bd66n,
    0x11839296a789a3bc0045c8a5fb42c7d1bd998f54449579b446817afbd17273e662c97ee72995ef42640c550b9013fad0761353c7086a272c24088be94769fd16650n),
];

// The sum of each number times its point, four bits of all numbers at a time.
function combine(group, ...pairs) {
  const parts = pairs.map(([value, point]) => {
    const multiples = [group.zero, point];
    while (multiples.length < 16) multiples.push(group.add(multiples.at(-1), point));
    return {digits: value.toString(16), multiples};
  });
  let sum = group.zero;
  for (let left = Math.max(...parts.map(({digits}) => digits.length)); left > 0; left--) {
    for (let bit = 0; bit < 4; bit++) sum = group.double(sum);
    for (const {digits, multiples} of parts) {
      const digit = left > digits.length ? 0 : parseInt(digits[digits.length - left], 16);
      if (digit > 0) sum = group.add(sum, multiples[digit]);
    }
  }
  return sum;
}
const affine = ({p}, [x, y, z]) => {
  const one = inverse(z, p), square = one * one % p;
  return {x: mod(x * square, p), y: mod(y * square % p * one, p)};
};
const onCurve = ({p, right}, x, y) => x < p && y < p && mod(y * y - right(x), p) === 0n;

function point(curve, data) {
  const {size, p} = curve;
  const compressed = data[0] === 2 || data[0] === 3;
  if (data.length !== (compressed ? 1 + size : 1 + 2 * size) || !compressed && data[0] !== 4) throw new Broken();
  const x = number(data.subarray(1, 1 + size));
  let y = compressed ? power(mod(curve.right(x), p), (p + 1n) / 4n, p) : number(data.subarray(1 + size));
  if (compressed && y % 2n !== BigInt(data[0] & 1)) y = p - y;
  if (!onCurve(curve, x, y)) throw new Broken();
  return {type: "ec", curve, x, y, compressed};
}
const writtenPoint = ({curve, x, y}, compressed) => compressed ?
  Buffer.concat([Buffer.from([y % 2n === 0n ? 2 : 3]), fixed(x, curve.size)]) : Buffer.concat([Buffer.from([4]), fixed(x, curve.size), fixed(y, curve.size)]);

// Ed25519 (RFC 8032) with points [x, y, z, t] of x/z, y/z and t = x·y/z.
const edwards = (() => {
  const p = 2n ** 255n - 19n, n = 2n ** 252n + 27742317777372353535851937790883648493n;
  const d = 37095705934669439343138083508754565189542113879843219016388785533085940283555n;
  const root = 19681161376707505956807079304988542015446066515923890162744021073123829784752n; // Its square is -1.
  const base = [15112221349535400772501151409588531511454012693041857206046113283949847762202n, 46316835694926478169428394003475163141307993866256225615783033603165251855960n];
  return {
    p, n, base: [...base, 1n, base[0] * base[1] % p], zero: [0n, 1n, 1n, 0n],
    double([x, y, z]) {
      const a = x * x % p, b = y * y % p, h = a + b, e = h - (x + y) ** 2n % p, g = a - b, f = 2n * z * z % p + g;
      return [e * f % p, g * h % p, f * g % p, e * h % p];
    },
    add([x1, y1, z1, t1], [x2, y2, z2, t2]) {
      const a = (y1 - x1) * (y2 - x2) % p, b = (y1 + x1) * (y2 + x2) % p, c = 2n * d * t1 % p * t2 % p, e = 2n * z1 * z2 % p;
      return [(b - a) * (e - c) % p, (e + c) * (b + a) % p, (e - c) * (e + c) % p, (b - a) * (b + a) % p];
    },
    // Like OpenSSL, this takes a y of p or more for its remainder.
    read(data) {
      const value = little(data), sign = value >> 255n, y = value % 2n ** 255n % p;
      const u = y * y - 1n, v = d * y * y + 1n;
      let x = u * v ** 3n % p * power(mod(u * v ** 7n, p), (p - 5n) / 8n, p) % p;
      if (mod(v * x * x + u, p) === 0n) x = x * root % p;
      if (mod(v * x * x - u, p) !== 0n) return undefined;
      x = mod(x, p);
      if (x % 2n !== sign) x = mod(-x, p);
      return [x, y, 1n, x * y % p];
    },
    write([x, y, z]) {
      const one = inverse(z, p);
      return fixed(mod(y * one, p) | mod(x * one, p) % 2n << 255n, 32).reverse();
    },
  };
})();
function edwardsSecret(seed) {
  const hash = digest("sha512", seed);
  const scalar = little(hash.subarray(0, 32)) % 2n ** 254n / 8n * 8n + 2n ** 254n;
  return {scalar, prefix: hash.subarray(32), x: edwards.write(combine(edwards, [scalar, edwards.base]))};
}

// Signatures. A signature that is wrong in any way is false, never an error.
const paddings = {pkcs1: 1, pss: 6};
const saltLengths = {digest: -1, auto: -2, longest: -3, autoDigest: -4};

const modulusSize = ({n}) => Math.ceil(bitLength(n) / 8);
// OpenSSL calculates with no other public numbers.
const usable = ({n, e}) => n % 2n === 1n && e < n && bitLength(n) <= 16384 && (bitLength(n) <= 3072 || bitLength(e) <= 64);

function pkcs1Block(key, name, hash) {
  const info = Buffer.concat([hex(digests[name].info), hash]);
  const fill = modulusSize(key) - info.length - 3;
  return fill < 8 ? undefined : Buffer.concat([Buffer.from([0, 1]), Buffer.alloc(fill, 0xff), Buffer.alloc(1), info]);
}
const mask = (name, seed, length) => {
  const parts = [];
  for (let at = 0; at * digests[name].size < length; at++) parts.push(digest(name, seed, fixed(BigInt(at), 4)));
  return Buffer.concat(parts).subarray(0, length);
};
const mixed = (one, other) => Buffer.from(one.map((byte, at) => byte ^ other[at]));

// EMSA-PSS (RFC 8017, section 9.1). A block has one bit less than the modulus.
function pssBlock(key, name, hash, saltLength) {
  const {size} = digests[name];
  const bits = bitLength(key.n) - 1;
  const length = Math.ceil(bits / 8);
  const longest = length - size - 2;
  if (saltLength < saltLengths.autoDigest) throw openssl("1C800070", "Provider", "invalid salt length");
  if (saltLength === saltLengths.digest) saltLength = size;
  else if (saltLength === saltLengths.autoDigest) saltLength = Math.min(size, longest);
  else if (saltLength < 0) saltLength = longest;
  if (longest < 0 || saltLength > longest) throw openssl("0200006E", "rsa", "data too large for key size", "RSA_");
  const salt = randomBytes(saltLength);
  const check = digest(name, Buffer.alloc(8), hash, salt);
  const data = Buffer.concat([Buffer.alloc(longest - saltLength), Buffer.from([1]), salt]);
  const masked = mixed(data, mask(name, check, data.length));
  masked[0] &= 0xff >> (8 * length - bits);
  return Buffer.concat([Buffer.alloc(modulusSize(key) - length), masked, check, Buffer.from([0xbc])]);
}
function pssMatches(key, name, hash, saltLength, block, maskName) {
  const {size} = digests[name];
  const bits = bitLength(key.n) - 1;
  const unused = 8 * Math.ceil(bits / 8) - bits;
  if (bits % 8 === 0) {
    if (block[0] !== 0) return false;
    block = block.subarray(1);
  }
  const longest = block.length - size - 2;
  if (longest < 0 || block.at(-1) !== 0xbc || block[0] >> (8 - unused) !== 0) return false;
  const check = block.subarray(-1 - size, -1);
  const data = mixed(block.subarray(0, longest + 1), mask(maskName, check, longest + 1));
  data[0] &= 0xff >> unused;
  const start = data.findIndex(byte => byte !== 0);
  if (data[start] !== 1) return false;
  const salt = data.subarray(start + 1);
  const wanted = {[saltLengths.digest]: size, [saltLengths.longest]: longest, [saltLengths.auto]: salt.length, [saltLengths.autoDigest]: salt.length}[saltLength] ?? saltLength;
  return salt.length === wanted && digest(name, Buffer.alloc(8), hash, salt).equals(check);
}

function signRsa(key, name, hash, {padding = paddings.pkcs1, saltLength = saltLengths.auto}) {
  if (padding === 3) throw openssl("1C8000A8", "Provider", "invalid padding mode");
  if (padding === 5) throw unsupported("RSA_X931_PADDING");
  if (padding !== paddings.pkcs1 && padding !== paddings.pss) throw openssl("1C8000A5", "Provider", "illegal or unsupported padding mode");
  const block = padding === paddings.pss ? pssBlock(key, name, hash, saltLength) : pkcs1Block(key, name, hash);
  if (!block) throw openssl("02000070", "rsa", "digest too big for rsa key", "RSA_");
  if (!usable(key)) throw openssl("02000065", "rsa", "bad e value", "RSA_");
  const {n, e, d, p, q, dp, dq, qi} = key;
  const value = number(block);
  if (p > 0n && q > 0n) {
    const low = power(value, dq, q);
    const signature = low + mod((power(value, dp, p) - low) * qi, p) * q;
    // One wrong part of the key would reveal the others through this result.
    if (signature < n && power(signature, e, n) === value) return fixed(signature, block.length);
  }
  return fixed(power(value, d, n), block.length);
}
function verifyRsa(key, name, hash, signature, {padding = paddings.pkcs1, saltLength = saltLengths.auto, maskName = name}) {
  const value = number(signature);
  if (signature.length !== modulusSize(key) || value >= key.n || !usable(key)) return false;
  const block = fixed(power(value, key.e, key.n), signature.length);
  if (padding === paddings.pss) return pssMatches(key, name, hash, saltLength, block, maskName);
  return padding === paddings.pkcs1 && pkcs1Block(key, name, hash)?.equals(block) === true;
}

// The first bits of the digest, as many as the order of the curve has.
const shortened = ({n}, hash) => number(hash) >> BigInt(Math.max(0, hash.length * 8 - bitLength(n)));

function signEcdsa({curve, d}, hash, encoding) {
  const {n, size} = curve;
  for (;;) {
    const once = random(n);
    const r = affine(curve, combine(curve, [once, curve.base])).x % n;
    const s = inverse(once, n) * (shortened(curve, hash) + r * d) % n;
    if (r === 0n || s === 0n) continue;
    return encoding === "ieee-p1363" ? Buffer.concat([fixed(r, size), fixed(s, size)]) : tlv(0x30, writtenInteger(r), writtenInteger(s));
  }
}
function ecdsaNumbers({size}, signature, encoding) {
  if (encoding === "ieee-p1363") {
    return signature.length === size * 2 ? [number(signature.subarray(0, size)), number(signature.subarray(size))] : [];
  }
  try {
    const whole = element(signature);
    const parts = sequence(whole);
    return whole.end === signature.length && parts.length === 2 ? parts.map(integer) : [];
  } catch {
    return [];
  }
}
function verifyEcdsa({curve, x, y}, hash, signature, encoding) {
  const {n, p} = curve;
  const [r = 0n, s = 0n] = ecdsaNumbers(curve, signature, encoding);
  if (r <= 0n || r >= n || s <= 0n || s >= n) return false;
  const one = inverse(s, n);
  const [px, , z] = combine(curve, [shortened(curve, hash) * one % n, curve.base], [r * one % n, [x, y, 1n]]);
  if (z === 0n) return false;
  // r is x/z² modulo n. Compare without the division.
  return [r, r + n].some(value => value < p && (value * z % p * z - px) % p === 0n);
}

function signEdwards({d, x}, message) {
  const {n, base} = edwards;
  const {scalar, prefix} = edwardsSecret(d);
  const once = little(digest("sha512", prefix, message)) % n;
  const first = edwards.write(combine(edwards, [once, base]));
  return Buffer.concat([first, fixed((once + little(digest("sha512", first, x, message)) * scalar) % n, 32).reverse()]);
}
// Like OpenSSL, this refuses the eight points that fit to many messages. Eight
// times such a point is zero, the only result whose x is 0.
const small = point => mod(edwards.double(edwards.double(edwards.double(point)))[0], edwards.p) === 0n;
function verifyEdwards({x}, message, signature) {
  const {n, p, base} = edwards;
  const key = edwards.read(x);
  const first = signature.subarray(0, 32);
  const s = little(signature.subarray(32));
  if (signature.length !== 64 || s >= n || !key) return false;
  const negative = [p - key[0], key[1], 1n, p - key[3]];
  const point = combine(edwards, [s, base], [little(digest("sha512", first, x, message)) % n, negative]);
  return !small(key) && !small(point) && edwards.write(point).equals(first);
}

const signDigest = (key, name, hash, options) => key.type === "rsa" ? signRsa(key, name, hash, options) : signEcdsa(key, hash, options.dsaEncoding);
const verifyDigest = (key, name, hash, signature, options) => key.type === "rsa" ? verifyRsa(key, name, hash, signature, options) : verifyEcdsa(key, hash, signature, options.dsaEncoding);

// Keys. The content of a key is {type: "rsa", n, e, d, p, q, dp, dq, qi},
// {type: "ec", curve, x, y, compressed, bare, d} or {type: "ed25519", x, d}, where
// only a private key has d, or the bytes of a secret key.
const publicPart = ({type, n, e, curve, x, y, compressed}) => ({rsa: {type, n, e}, ec: {type, curve, x, y, compressed}, ed25519: {type, x}})[type];
const ids = {
  rsa: hex("2a864886f70d010101"), pss: hex("2a864886f70d01010a"), mask: hex("2a864886f70d010108"), ec: hex("2a8648ce3d0201"), ed25519: hex("2b6570"),
};
const otherKeys = {"1.2.840.113549.1.1.10": "RSA-PSS", "1.2.840.10040.4.1": "DSA", "1.2.840.113549.1.3.1": "DH", "1.3.101.110": "X25519", "1.3.101.111": "X448", "1.3.101.113": "Ed448"};
const curveOf = part => {
  if (part?.tag !== 6) throw unsupported("the parameters of this elliptic curve");
  return curves.find(({id}) => id.equals(part.value)) ?? (() => { throw unsupported(`the elliptic curve ${objectId(part.value)}`); })();
};
// Returns the type of a key, and its curve.
function algorithmOf(part) {
  const [id, parameters, ...rest] = sequence(part);
  const value = inside(id, 6);
  if (rest.length > 0) throw new Broken();
  if (value.equals(ids.ec)) return {type: "ec", curve: curveOf(parameters)};
  if (value.equals(ids.ed25519) && !parameters) return {type: "ed25519"};
  if (value.equals(ids.rsa)) {
    if (parameters && !parameters.raw.equals(tlv(5))) throw new Broken();
    return {type: "rsa"};
  }
  throw unsupported(`keys of the type ${otherKeys[objectId(value)] ?? objectId(value)}`);
}

const rsaNumbers = (names, parts) => {
  if (parts.length !== names.length) throw new Broken();
  return Object.fromEntries(parts.map((part, at) => [names[at], number(inside(part, 2))]));
};
const rsaPublic = der => ({type: "rsa", ...rsaNumbers(["n", "e"], sequence(element(der)))});
function rsaPrivate(parts) {
  if (integer(parts[0]) === 1n && parts.length > 9) throw unsupported("RSA keys with more than two primes");
  if (integer(parts[0]) !== 0n) throw new Broken();
  const {version, ...numbers} = rsaNumbers(["version", "n", "e", "d", "p", "q", "dp", "dq", "qi"], parts);
  if (["d", "p", "q", "dp", "dq", "qi"].some(name => bitLength(numbers[name]) > bitLength(numbers.n))) throw new Broken();
  return {type: "rsa", ...numbers};
}
const secretPoint = (curve, d) => {
  if (d <= 0n || d >= curve.n) throw new Broken();
  return {type: "ec", curve, ...affine(curve, combine(curve, [d, curve.base])), compressed: false, d};
};
function ecPrivate(parts, curve) {
  const [version, secret, ...rest] = parts;
  if (integer(version) !== 1n) throw new Broken();
  const parameters = rest[0]?.tag === 0xa0 && only(rest.shift());
  const written = rest[0]?.tag === 0xa1 && only(rest.shift());
  if (rest.length > 0) throw new Broken();
  const own = parameters ? curveOf(parameters) : curve;
  if (!own || curve && own !== curve) throw new Broken();
  const key = secretPoint(own, number(inside(secret, 4)));
  return written ? {...point(own, bitString(written)), d: key.d} : {...key, bare: true}; // Without the public key, also when written again.
}
function edwardsPrivate(seed) {
  if (seed.length !== 32) throw new Broken();
  return {type: "ed25519", x: edwardsSecret(seed).x, d: seed};
}
function pkcs8(parts) {
  const [version, algorithm, secret, ...rest] = parts;
  // Attributes may follow, and in version 1 the public key.
  if (rest[0]?.tag === 0xa0) for (const attribute of elements(rest.shift().value)) if (sequence(attribute).map(({tag}) => tag).join() !== "6,49") throw new Broken();
  if (integer(version) === 1n && rest[0]?.tag === 0x81) bitString(rest.shift(), 0x81);
  if (![0n, 1n].includes(integer(version)) || rest.length > 0) throw new Broken();
  const {type, curve} = algorithmOf(algorithm);
  const value = inside(secret, 4);
  if (type === "ed25519") return edwardsPrivate(Buffer.from(inside(element(value), 4)));
  return type === "rsa" ? rsaPrivate(sequence(element(value))) : ecPrivate(sequence(element(value)), curve);
}
function spki(der) {
  const parts = sequence(element(der));
  const {type, curve} = algorithmOf(parts[0]);
  const value = bitString(parts[1]);
  if (parts.length !== 2) throw new Broken();
  if (type === "ec") return point(curve, value);
  if (type === "rsa") return rsaPublic(value);
  if (value.length !== 32) throw new Broken();
  return {type, x: Buffer.from(value)};
}
// The second element tells the three structures of a private key apart.
function privateKey(der, structure) {
  const parts = sequence(element(der));
  const [first, second] = parts.map(({tag}) => tag);
  if (first === 0x30 && second === 4) throw unsupported("encrypted private keys");
  if (second === 0x30) return pkcs8(parts);
  if (structure === "pkcs8") throw new Broken("wrong tag");
  return second === 2 ? rsaPrivate(parts) : ecPrivate(parts);
}

const reading = (read, error) => {
  try {
    return read();
  } catch (cause) {
    throw cause instanceof Broken ? error(cause.message) : cause;
  }
};
const certificateLabels = ["CERTIFICATE", "X509 CERTIFICATE"];
const privateLabels = {"PRIVATE KEY": "pkcs8", "RSA PRIVATE KEY": "pkcs1", "EC PRIVATE KEY": "sec1"};
function fromPem(text, wantsPrivate) {
  const all = [...blocks(text)];
  if (!wantsPrivate) {
    for (const [labels, read] of [[["PUBLIC KEY"], spki], [["RSA PUBLIC KEY"], rsaPublic], [certificateLabels, der => certificateKey(certificate(der))]]) {
      const block = all.find(({label}) => labels.includes(label));
      if (block) return read(decoded(block));
    }
  }
  const block = all.find(({label}) => label.endsWith("PRIVATE KEY"));
  if (block?.label === "ENCRYPTED PRIVATE KEY") throw unsupported("encrypted private keys");
  if (block?.label === "DSA PRIVATE KEY") throw unsupported("keys of the type DSA");
  if (!block || !Object.hasOwn(privateLabels, block.label)) throw new Broken();
  return privateKey(decoded(block), privateLabels[block.label]);
}
function fromDer(der, type, wantsPrivate) {
  if (!wantsPrivate && (type === "spki" || type === "pkcs1")) {
    const read = () => {
      if (type === "spki") return spki(der);
      // The numbers of a private key start with a version.
      const [first] = sequence(element(der));
      return integer(first) < 2n ? privateKey(der, type) : rsaPublic(der);
    };
    return reading(read, () => new Error("Failed to read asymmetric key"));
  }
  reading(() => element(der), () => openssl("0680008E", "asn1 encoding", "not enough data", "ASN1_"));
  return reading(() => privateKey(der, type), reason => reason ? openssl("068000A8", "asn1 encoding", reason, "ASN1_") : unreadable());
}

function fromJwk(jwk, wantsPrivate) {
  const texts = (...names) => names.every(name => typeof jwk[name] === "string");
  const optional = name => jwk[name] === undefined || texts(name);
  const secret = jwk.d !== undefined;
  const invalid = () => invalidJwk(`Invalid JWK ${jwk.kty} key`);
  const made = content => {
    if (wantsPrivate && !secret) throw invalidJwk("JWK does not contain private key material");
    return content;
  };
  if (!texts("kty")) throw invalidJwk("Invalid JWK format");
  if (jwk.kty === "RSA") {
    if (!texts("n", "e") || !optional("d") || secret && !texts("p", "q", "dp", "dq", "qi")) throw invalid();
    if (secret && jwk.oth !== undefined) throw unsupported("RSA keys with more than two primes");
    const names = secret ? ["n", "e", "d", "p", "q", "dp", "dq", "qi"] : ["n", "e"];
    return made({type: "rsa", ...Object.fromEntries(names.map(name => [name, number(base64(jwk[name]))]))});
  }
  if (jwk.kty === "EC") {
    if (!texts("crv", "x", "y") || !optional("d")) throw invalid();
    const curve = curves.find(({name, alias}) => jwk.crv === name || jwk.crv === alias);
    if (!curve) throw /^(sec|prime|brainpool|K-|B-)/.test(jwk.crv) ? unsupported(`the elliptic curve ${jwk.crv}`) : failure(TypeError, "ERR_CRYPTO_INVALID_CURVE", "Invalid EC curve name");
    const [x, y, d] = [jwk.x, jwk.y, jwk.d ?? ""].map(text => number(base64(text)));
    if (!onCurve(curve, x, y) || secret && (d <= 0n || d >= curve.n)) throw invalid();
    return made({type: "ec", curve, x, y, compressed: false, ...secret && {d}});
  }
  if (jwk.kty === "OKP") {
    if (!texts("crv", "x") || !optional("d")) throw invalid();
    if (["X25519", "X448", "Ed448"].includes(jwk.crv)) throw unsupported(`keys of the type ${jwk.crv}`);
    const [x, d] = [jwk.x, jwk.d ?? ""].map(base64);
    if (jwk.crv !== "Ed25519" || (secret ? d : x).length !== 32) throw invalid(); // Node.js does not compare x with d.
    return made(secret ? edwardsPrivate(d) : {type: "ed25519", x});
  }
  throw jwk.kty === "AKP" ? unsupported("keys of the type AKP") : invalidJwk(`${jwk.kty} is not a supported JWK key type`);
}

// What a caller cannot reach of a KeyObject or CryptoKey: its type, "secret",
// "public" or "private", and its content.
const held = new WeakMap();
const owned = key => {
  const own = held.get(key);
  if (!own) throw failure(TypeError, "ERR_INVALID_THIS", "Value of \"this\" must be of type KeyObject");
  return own;
};

// Reads the key argument of a function and returns the content of the key, which
// can be private when the function needs only the public part. createPublicKey
// takes a KeyObject only when it is private, and createPrivateKey none.
function readKey(key, name, {wantsPrivate = false, creates = false} = {}) {
  const forms = `of type string or an instance of ArrayBuffer, Buffer, TypedArray, ${wantsPrivate && creates ? "or DataView" : "DataView, KeyObject, or CryptoKey"}`;
  const existing = value => {
    const own = held.get(value);
    if (own && wantsPrivate && creates) throw wrongType(name, forms, value);
    const wanted = wantsPrivate || creates ? ["private"] : ["private", "public"];
    if (own && !wanted.includes(own.type)) throw failure(TypeError, "ERR_CRYPTO_INVALID_KEY_OBJECT_TYPE", `Invalid key object type ${own.type}, expected ${wanted.join(" or ")}.`);
    return own?.content;
  };
  const text = (value, encoding) => reading(() => fromPem(binary(value, name, encoding).toString("latin1"), wantsPrivate), unreadable);
  const own = existing(key);
  if (own) return own;
  if (isBytes(key)) return text(key);
  if (typeof key !== "object") throw wrongType(name, forms, key);
  const {key: data, encoding, format = "pem", type, passphrase} = key;
  const inner = existing(data);
  if (inner) return inner;
  if (format === "jwk") {
    if (typeof data !== "object" || data === null || Array.isArray(data)) throw wrongType(`${name}.key`, "of type object", data);
    return fromJwk(data, wantsPrivate);
  }
  if (["raw-public", "raw-private", "raw-seed"].includes(format)) throw unsupported(`the key format ${format}`);
  if (!isBytes(data)) throw wrongType(`${name}.key`, forms, data);
  if (format !== "pem" && format !== "der") throw wrongValue(`${name}.format`, format);
  if (!["pkcs1", "pkcs8", "sec1", ...wantsPrivate ? [] : ["spki"], ...format === "pem" ? [undefined] : []].includes(type)) throw wrongValue(`${name}.type`, type);
  if (passphrase !== undefined && !isBytes(passphrase)) throw wrongValue(`${name}.passphrase`, passphrase);
  return format === "pem" ? text(data, encoding) : fromDer(binary(data, name, encoding), type, wantsPrivate);
}

const written = {
  algorithm: ({type, curve}) => tlv(0x30, tlv(6, ids[type]), ...{rsa: [tlv(5)], ec: curve ? [tlv(6, curve.id)] : [], ed25519: []}[type]),
  spki: key => tlv(0x30, written.algorithm(key), tlv(3, Buffer.alloc(1), {rsa: () => written.pkcs1({n: key.n, e: key.e}), ec: () => writtenPoint(key, key.compressed), ed25519: () => key.x}[key.type]())),
  pkcs1: ({n, e, d, p, q, dp, dq, qi}) => tlv(0x30, ...(d === undefined ? [n, e] : [0n, n, e, d, p, q, dp, dq, qi]).map(writtenInteger)),
  sec1: (key, parameters = tlv(0xa0, tlv(6, key.curve.id))) => tlv(0x30, writtenInteger(1n), tlv(4, fixed(key.d, key.curve.size)), parameters, ...key.bare ? [] : [tlv(0xa1, tlv(3, Buffer.alloc(1), writtenPoint(key, key.compressed)))]),
  pkcs8: key => tlv(0x30, writtenInteger(0n), written.algorithm(key), tlv(4, {rsa: () => written.pkcs1(key), ec: () => written.sec1(key, Buffer.alloc(0)), ed25519: () => tlv(4, key.d)}[key.type]())),
  jwk(key) {
    const text = buffer => buffer.toString("base64url");
    if (Buffer.isBuffer(key)) return {kty: "oct", k: text(key)};
    const {type, curve, x, y, d} = key;
    if (type === "rsa") return {kty: "RSA", ...Object.fromEntries(["n", "e", ...d === undefined ? [] : ["d", "p", "q", "dp", "dq", "qi"]].map(name => [name, text(shortest(key[name]))]))};
    if (type === "ec") return {kty: "EC", x: text(fixed(x, curve.size)), y: text(fixed(y, curve.size)), crv: curve.name, ...d !== undefined && {d: text(fixed(d, curve.size))}};
    return {crv: "Ed25519", ...d && {d: text(d)}, x: text(x), kty: "OKP"};
  },
};
const isOptions = value => typeof value === "object" && value !== null && !Array.isArray(value);
const labels = {public: {spki: "PUBLIC KEY", pkcs1: "RSA PUBLIC KEY"}, private: {pkcs8: "PRIVATE KEY", pkcs1: "RSA PRIVATE KEY", sec1: "EC PRIVATE KEY"}};
function exported({type: kind, content}, options) {
  const {format, type, cipher, passphrase} = options ?? {};
  if (kind === "private" && passphrase !== undefined && format !== "pem" && format !== "der") throw incompatible(`${format} does not support encryption`);
  if (format === "jwk") return written.jwk(content);
  if (["raw-public", "raw-private", "raw-seed"].includes(format)) throw unsupported(`the key format ${format}`);
  if (!isOptions(options)) throw wrongType("options", "of type object", options);
  if (format !== "pem" && format !== "der") throw wrongValue("options.format", format);
  if (typeof type !== "string" || !Object.hasOwn(labels[kind], type)) throw wrongValue("options.type", type);
  if (type === "pkcs1" && content.type !== "rsa") throw incompatible("pkcs1 can only be used for RSA keys");
  if (type === "sec1" && content.type !== "ec") throw incompatible("sec1 can only be used for EC keys");
  if (kind === "private" && (cipher ?? passphrase) !== undefined) {
    if (typeof cipher !== "string") throw wrongValue("options.cipher", cipher);
    throw unsupported("encrypted private keys");
  }
  const der = written[type](content);
  return format === "der" ? der : pem(labels[kind][type], der);
}

const making = Symbol("making"); // Only this file makes keys and certificates from their content.
class KeyObject {
  constructor(type, content, mark) {
    if (!["secret", "public", "private"].includes(type)) throw wrongValue("type", type);
    if (mark !== making) throw wrongType("handle", "of type object", content);
    held.set(this, {type, content});
  }
  static from(key) {
    if (!(key instanceof CryptoKey)) throw wrongType("key", "an instance of CryptoKey", key);
    const {type, content} = owned(key);
    return keyObject(type, content);
  }
  get type() { return owned(this).type; }
  equals(other) {
    if (!(other instanceof KeyObject)) throw wrongType("otherKeyObject", "an instance of KeyObject", other);
    const [one, two] = [owned(this), owned(other)];
    if (one.type !== two.type) return false;
    if (one.type === "secret") return one.content.equals(two.content);
    return written.spki({...one.content, compressed: false}).equals(written.spki({...two.content, compressed: false}));
  }
  toCryptoKey(algorithm, extractable, usages) {
    const {type, content} = owned(this);
    if (type === "secret") throw unsupported("toCryptoKey of a secret key");
    return cryptoKey(type, content, chosen(algorithm, "importKey"), Boolean(extractable), usageList(usages));
  }
}
Object.defineProperty(KeyObject.prototype, Symbol.toStringTag, {value: "KeyObject", configurable: true});
class SecretKeyObject extends KeyObject {
  constructor(content, mark) { super("secret", content, mark); }
  get symmetricKeySize() { return owned(this).content.length; }
  export(options) {
    const {content} = owned(this);
    if (options !== undefined && !isOptions(options)) throw wrongType("options", "of type object", options);
    if (![undefined, "buffer", "jwk"].includes(options?.format)) throw wrongValue("options.format", options.format, "must be one of: undefined, 'buffer', 'jwk'");
    return options?.format === "jwk" ? written.jwk(content) : Buffer.from(content);
  }
}
class AsymmetricKeyObject extends KeyObject {
  get asymmetricKeyType() { return owned(this).content.type; }
  get asymmetricKeyDetails() {
    const {type, n, e, curve} = owned(this).content;
    return {rsa: () => ({modulusLength: bitLength(n), publicExponent: e}), ec: () => ({namedCurve: curve.alias}), ed25519: () => ({})}[type]();
  }
  export(options) { return exported(owned(this), options); }
}
class PublicKeyObject extends AsymmetricKeyObject {
  constructor(content, mark) { super("public", content, mark); }
}
class PrivateKeyObject extends AsymmetricKeyObject {
  constructor(content, mark) { super("private", content, mark); }
}
const keyObject = (type, content) => new {secret: SecretKeyObject, public: PublicKeyObject, private: PrivateKeyObject}[type](content, making);

const createPublicKey = key => keyObject("public", publicPart(readKey(key, "key", {creates: true})));
const createPrivateKey = key => keyObject("private", readKey(key, "key", {wantsPrivate: true, creates: true}));
const createSecretKey = (key, encoding) => {
  if (!isBytes(key)) throw wrongType("key", buffers, key);
  return keyObject("secret", binary(key, "key", encoding));
};

// The options that a caller passes beside a key.
function signatureOptions(key) {
  const whole = name => {
    if (key[name] !== undefined && key[name] !== key[name] >> 0) throw wrongValue(`options.${name}`, key[name]);
    return key[name];
  };
  const [padding, saltLength] = [whole("padding"), whole("saltLength")];
  const {dsaEncoding = "der"} = key;
  if (dsaEncoding !== "der" && dsaEncoding !== "ieee-p1363") throw wrongValue("options.dsaEncoding", dsaEncoding);
  return {padding, saltLength, dsaEncoding};
}
const keyRequired = () => failure(Error, "ERR_CRYPTO_SIGN_KEY_REQUIRED", "No key provided to sign");
const noStream = () => failure(Error, "ERR_CRYPTO_UNSUPPORTED_OPERATION", "Unsupported crypto operation");

// Returns what a function without a stream needs: the key, and either the digest
// or for Ed25519 the message.
function oneShot(algorithm, data, key, name, wantsPrivate) {
  const options = signatureOptions(key);
  const {context} = key;
  if (context !== undefined && !ArrayBuffer.isView(context)) throw wrongType("options.context", "an instance of Buffer, TypedArray, or DataView", context);
  return () => {
    const content = readKey(key, name, {wantsPrivate});
    const digestOf = algorithm === undefined || algorithm === null ? "sha256" : digestName(algorithm, invalidDigest(algorithm));
    return () => {
      if (content.type !== "ed25519") {
        if (context?.byteLength > 0) throw failure(Error, "ERR_CRYPTO_OPERATION_FAILED", "Context parameter is unsupported");
        return {content, options, digestOf, input: digest(digestOf, data)};
      }
      if (context?.byteLength > 0) throw unsupported("a context of an Ed25519 signature");
      if (typeof algorithm === "string") throw openssl("1C80007A", "Provider", "invalid digest");
      return {content, options, input: data};
    };
  };
}
function checkOneShot(algorithm, callback) {
  if (algorithm !== undefined && algorithm !== null && typeof algorithm !== "string") throw wrongType("algorithm", "of type string", algorithm);
  if (callback !== undefined && typeof callback !== "function") throw wrongType("callback", "of type function", callback);
}
function answer(compute, callback) {
  if (callback === undefined) return compute();
  let result;
  try {
    result = [null, compute()];
  } catch (error) {
    result = [error];
  }
  setTimeout(callback, 0, ...result);
}
function sign(algorithm, data, key, callback) {
  checkOneShot(algorithm, callback);
  data = binary(data, "data");
  if (!key) throw keyRequired();
  const prepared = oneShot(algorithm, data, key, "key", true)();
  return answer(() => {
    const {content, options, digestOf, input} = prepared();
    return content.type === "ed25519" ? signEdwards(content, input) : signDigest(content, digestOf, input, options);
  }, callback);
}
function verify(algorithm, data, key, signature, callback) {
  checkOneShot(algorithm, callback);
  data = binary(data, "data");
  const read = oneShot(algorithm, data, key, "key", false);
  signature = binary(signature, "signature");
  const prepared = read();
  return answer(() => {
    const {content, options, digestOf, input} = prepared();
    if (content.type === "ed25519") return verifyEdwards(content, input, signature);
    const {padding = paddings.pkcs1, saltLength = 0} = options;
    if (content.type === "rsa") {
      if (padding === 5) throw unsupported("RSA_X931_PADDING");
      if (padding === 3) throw openssl("1C8000A8", "Provider", "invalid padding mode");
      if (padding !== paddings.pkcs1 && padding !== paddings.pss) throw openssl("1C8000A5", "Provider", "illegal or unsupported padding mode");
      if (padding === paddings.pss && saltLength < saltLengths.autoDigest) throw openssl("1C800070", "Provider", "invalid salt length");
    }
    return verifyDigest(content, digestOf, input, signature, options);
  }, callback);
}

// Sign and Verify are streams that take text and bytes, and hash them at once.
const state = Symbol("state");
const streamed = Type => {
  Object.setPrototypeOf(Type.prototype, Writable.prototype);
  Object.setPrototypeOf(Type, Writable);
  Type.prototype.update = function (data, encoding) {
    if (typeof data !== "string" && !ArrayBuffer.isView(data)) throw wrongType("data", "of type string or an instance of Buffer, TypedArray, or DataView", data);
    if (typeof data === "string" && /^hex$/i.test(encoding) && data.length % 2 > 0) {
      throw failure(TypeError, "ERR_INVALID_ARG_VALUE", `The argument 'encoding' is invalid for data of length ${data.length}. Received '${encoding}'`);
    }
    if (!this[state].hash) throw failure(Error, "ERR_CRYPTO_INVALID_STATE", "Not initialised");
    // Like Node.js, this reads a text in an unknown encoding as UTF-8.
    this[state].hash.update(binary(data, "data", Buffer.isEncoding(encoding) ? encoding : "utf8"));
    return this;
  };
  Type.prototype._write = function (chunk, encoding, callback) {
    this.update(chunk, encoding);
    callback();
  };
  // The runtime loses such data without an error.
  Type.prototype.write = function (...values) {
    if (this[state].ended) throw failure(Error, "ERR_STREAM_WRITE_AFTER_END", "write after end");
    return Writable.prototype.write.apply(this, values);
  };
  Type.prototype.end = function (...values) {
    const result = Writable.prototype.end.apply(this, values);
    this[state].ended = true;
    return result;
  };
  return Type;
};
function start(stream, algorithm, options) {
  if (typeof algorithm !== "string") throw wrongType("algorithm", "of type string", algorithm);
  const name = digestName(algorithm, invalidDigest());
  Writable.call(stream, options);
  Object.defineProperty(stream, state, {value: {name, hash: createHash(name), ended: false}});
}
// The digest of what was written. A stream has only one.
function finish(stream, content) {
  if (content.type === "ed25519") throw noStream();
  const own = stream[state];
  if (!own.hash) throw failure(Error, "ERR_CRYPTO_INVALID_STATE", "Not initialised");
  const hash = own.hash.digest();
  own.hash = undefined;
  return hash;
}
const Sign = streamed(function Sign(algorithm, options) {
  if (!(this instanceof Sign)) return new Sign(algorithm, options);
  start(this, algorithm, options);
});
Sign.prototype.sign = function (key, encoding) {
  if (!key) throw keyRequired();
  const content = readKey(key, "privateKey", {wantsPrivate: true});
  const options = signatureOptions(key);
  const signature = signDigest(content, this[state].name, finish(this, content), options);
  return encoding && encoding !== "buffer" ? signature.toString(encoding) : signature;
};
const Verify = streamed(function Verify(algorithm, options) {
  if (!(this instanceof Verify)) return new Verify(algorithm, options);
  start(this, algorithm, options);
});
Verify.prototype.verify = function (key, signature, encoding) {
  const content = readKey(key, "key");
  const options = signatureOptions(key);
  if (content.type === "rsa" && options.padding === 5) throw unsupported("RSA_X931_PADDING");
  signature = binary(signature, "signature", encoding);
  // Only this function of Node.js throws an error here.
  if (content.type === "ec" && options.dsaEncoding === "ieee-p1363" && signature.length !== content.curve.size * 2) throw failure(Error, "ERR_CRYPTO_OPERATION_FAILED", "Malformed signature");
  return verifyDigest(content, this[state].name, finish(this, content), signature, options);
};

function hash(algorithm, input, options) {
  if (typeof algorithm !== "string") throw wrongType("algorithm", "of type string", algorithm);
  if (typeof input !== "string" && !ArrayBuffer.isView(input)) throw wrongType("input", "of type string or an instance of Buffer, TypedArray, or DataView", input);
  if (options !== undefined && typeof options !== "string" && !isOptions(options)) throw wrongType("options", "of type object", options);
  const {outputEncoding, outputLength} = typeof options === "string" ? {outputEncoding: options} : options ?? {};
  const encoding = outputEncoding ?? "hex";
  if (typeof encoding !== "string") throw wrongType("outputEncoding", "of type string", encoding);
  const plain = encoding.toLowerCase() === "buffer";
  if (!plain && !Buffer.isEncoding(encoding)) throw wrongValue("outputEncoding", encoding);
  if (outputLength !== undefined && typeof outputLength !== "number") throw wrongType("outputLength", "of type number", outputLength);
  const name = digestName(algorithm, new Error(`Digest method ${algorithm} is not supported`));
  if (![undefined, digests[name].size].includes(outputLength)) throw new Error(`Output length ${outputLength} is invalid for ${algorithm}, which does not support XOF`);
  const result = digest(name, binary(input, "input"));
  return plain ? result : result.toString(encoding);
}

// Certificates. The constructor reads the structure, and a property its value.
const signatureIds = {
  "1.2.840.113549.1.1.4": ["rsa", "md5"], "1.2.840.113549.1.1.5": ["rsa", "sha1"], "1.2.840.113549.1.1.11": ["rsa", "sha256"],
  "1.2.840.113549.1.1.12": ["rsa", "sha384"], "1.2.840.113549.1.1.13": ["rsa", "sha512"], "1.2.840.10045.4.1": ["ec", "sha1"],
  "1.2.840.10045.4.3.2": ["ec", "sha256"], "1.2.840.10045.4.3.3": ["ec", "sha384"], "1.2.840.10045.4.3.4": ["ec", "sha512"], "1.3.101.112": ["ed25519"],
};
const hashIds = {"1.2.840.113549.2.5": "md5", "1.3.14.3.2.26": "sha1", "2.16.840.1.101.3.4.2.1": "sha256", "2.16.840.1.101.3.4.2.2": "sha384", "2.16.840.1.101.3.4.2.3": "sha512"};
// The names of OpenSSL for the parts of a name. Another part keeps its number.
const nameIds = {
  ...Object.fromEntries(("CN SN serialNumber C L ST street O OU title description searchGuide businessCategory postalAddress postalCode postOfficeBox " +
    "physicalDeliveryOfficeName telephoneNumber telexNumber teletexTerminalIdentifier facsimileTelephoneNumber x121Address internationaliSDNNumber " +
    "registeredAddress destinationIndicator preferredDeliveryMethod presentationAddress supportedApplicationContext member owner roleOccupant seeAlso " +
    "userPassword userCertificate cACertificate authorityRevocationList certificateRevocationList crossCertificatePair name GN initials " +
    "generationQualifier x500UniqueIdentifier dnQualifier").split(" ").map((name, at) => [`2.5.4.${at + 3}`, name])),
  "2.5.4.65": "pseudonym", "2.5.4.97": "organizationIdentifier",
  "1.2.840.113549.1.9.1": "emailAddress", "1.2.840.113549.1.9.2": "unstructuredName", "1.2.840.113549.1.9.8": "unstructuredAddress",
  "0.9.2342.19200300.100.1.1": "UID", "0.9.2342.19200300.100.1.3": "mail", "0.9.2342.19200300.100.1.25": "DC",
  "1.3.6.1.4.1.311.60.2.1.1": "jurisdictionL", "1.3.6.1.4.1.311.60.2.1.2": "jurisdictionST", "1.3.6.1.4.1.311.60.2.1.3": "jurisdictionC",
};

const latin1 = value => value.toString("latin1");
const units = size => value => {
  if (value.length % size > 0) throw new Broken();
  const list = Array.from({length: value.length / size}, (_, at) => Number(number(value.subarray(at * size, (at + 1) * size))));
  if (list.some(unit => unit > 0x10ffff || unit >> 11 === 0x1b)) throw new Broken(); // No character, or half of one.
  return String.fromCodePoint(...list);
};
// The kinds of text in a name, by their tag.
const characters = {
  12(value) {
    const text = value.toString("utf8");
    if (!Buffer.from(text).equals(value)) throw new Broken();
    return text;
  },
  18: latin1, 19: latin1, 20: latin1, 22: latin1,
  28: units(4), 30: units(2),
};
const controls = /[\0-\x1f\x7f]/g;
const escaped = text => text.replace(/[,+"\\<>;]|^[# ]| $/g, "\\$&");
// A name is a list of sets, of which most have one part. An empty set is nothing.
const readName = part => sequence(part).map(set => elements(inside(set, 0x31)).map(part => {
  const [id, value, ...rest] = sequence(part);
  const number = objectId(inside(id, 6));
  if (!value || !Object.hasOwn(characters, value.tag) || rest.length > 0) throw new Broken();
  return {name: nameIds[number], number, text: characters[value.tag](value.value), raw: value.raw};
})).filter(set => set.length > 0);
const nameLines = name => name.map(set => set.map(({name, number, text}) =>
  `${name ?? number}=${escaped(text).replace(controls, char => `\\${char.charCodeAt(0).toString(16).toUpperCase().padStart(2, "0")}`)}`).join(" + ")).join("\n") || undefined;
const nameLine = name => name.map(set => set.map(({name, number, text, raw}) =>
  name ? `${name}=${escaped(text)}` : `${number}=#${raw.toString("hex").toUpperCase()}`).reverse().join("+")).reverse().join(",");

// The text of an alternative name must not look like several names.
const quoted = (text, control) => /[",'\\]/.test(text) || control.test(text) ?
  `"${text.replace(/["\\]/g, "\\$&").replace(/,/g, "\\u002c").replace(new RegExp(control, "g"), char => `\\u${char.charCodeAt(0).toString(16).padStart(4, "0")}`)}"` : text;
const alternativeName = ({tag, value}) => {
  const text = () => quoted(value.toString("latin1"), /[^ -~]/);
  switch (tag) {
    case 0x81: return `email:${text()}`;
    case 0x82: return `DNS:${text()}`;
    case 0x86: return `URI:${text()}`;
    case 0x87: {
      if (value.length === 4) return `IP Address:${value.join(".")}`;
      if (value.length !== 16) return `IP Address:<invalid length=${value.length}>`;
      return `IP Address:${Array.from({length: 8}, (_, at) => value.readUInt16BE(at * 2).toString(16).toUpperCase()).join(":")}`;
    }
    case 0x88: return `Registered ID:${objectId(value)}`;
    case 0xa4: return `DirName:${quoted(nameLine(readName(element(value))), /[\0-\x1f\x7f]/)}`;
    case 0xa0: {
      const [id, content, ...rest] = elements(value);
      objectId(inside(id, 6));
      if (content?.tag !== 0xa0 || rest.length > 0) throw new Broken();
      only(content);
      break;
    }
    case 0xa5: {
      const parts = elements(value), text = part => { if (!Object.hasOwn(characters, only(part).tag)) throw new Broken(); };
      optional(parts, [[0xa0, text], [0xa1, text]]);
      if (parts.at(-1)?.tag !== 0xa1) throw new Broken();
      break;
    }
    case 0xa3: break;
    default: throw new Broken();
  }
  throw unsupported("this kind of an alternative name");
};

function time(part) {
  const {tag, value} = part ?? {};
  if (tag !== 0x17 && tag !== 0x18) throw new Broken();
  const text = value.toString("latin1");
  const [, year, month, day, hour, minute, second] = (tag === 0x17 ? /^(\d\d)(\d\d)(\d\d)(\d\d)(\d\d)(\d\d)Z$/ : /^(\d{4})(\d\d)(\d\d)(\d\d)(\d\d)(\d\d)Z$/).exec(text) ?? [];
  const date = new Date(`${tag === 0x18 ? year : Number(year) < 50 ? `20${year}` : `19${year}`}-${month}-${day}T${hour}:${minute}:${second}Z`);
  if (Number.isNaN(date.getTime()) || date.getUTCDate() !== Number(day)) throw new Broken();
  return date;
}
const months = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];
const timeText = date => `${months[date.getUTCMonth()]} ${String(date.getUTCDate()).padStart(2)} ${date.toISOString().slice(11, 19)} ${date.getUTCFullYear()} GMT`;

const nothing = element(tlv(5));
// The parameters of an algorithm are nothing, null, a number of an object or a sequence.
const checkAlgorithm = part => {
  const [id, parameters = nothing, ...rest] = sequence(part);
  objectId(inside(id, 6));
  if (parameters.tag === 6) objectId(parameters.value);
  if (![5, 6, 0x30].includes(parameters.tag) || parameters.tag === 5 && parameters.value.length > 0 || rest.length > 0) throw new Broken();
};
// The digest, padding and salt length that a certificate names for its signature.
function pssMethod(parameters) {
  const parts = sequence(parameters);
  const next = tag => parts[0]?.tag === tag ? only(parts.shift()) : undefined;
  const hashOf = part => {
    checkAlgorithm(part);
    const id = objectId(sequence(part)[0].value);
    if (!Object.hasOwn(hashIds, id)) throw unsupported(`the digest ${id} of a signature`);
    return hashIds[id];
  };
  const [hash, mask, salt, end] = [0xa0, 0xa1, 0xa2, 0xa3].map(next);
  const [maskId, maskHash, ...rest] = mask ? sequence(mask) : [];
  if (parts.length + rest.length > 0 || mask && !inside(maskId, 6).equals(ids.mask) || end && integer(end) !== 1n) throw new Broken();
  const saltLength = salt ? integer(salt) : 20n;
  if (saltLength < 0n) throw new Broken();
  return {type: "rsa", name: hash ? hashOf(hash) : "sha1", options: {padding: paddings.pss, saltLength: Number(saltLength), maskName: mask ? hashOf(maskHash) : "sha1"}};
}
function signatureMethod(part) {
  const [{value}, parameters] = sequence(part);
  if (value.equals(ids.pss)) return pssMethod(parameters);
  const id = objectId(value);
  if (!Object.hasOwn(signatureIds, id)) throw unsupported(`the signature algorithm ${id}`);
  const [type, name] = signatureIds[id];
  return {type, name, options: {}};
}
const readExtension = part => {
  const parts = sequence(part);
  const [id, value, ...rest] = parts[1]?.tag === 1 && parts[1].value.length === 1 ? [parts[0], ...parts.slice(2)] : parts;
  if (rest.length > 0) throw new Broken();
  return {id: objectId(inside(id, 6)), value: inside(value, 4)};
};
function certificate(der) {
  const whole = element(der);
  const [signed, method, signature, ...others] = sequence(whole);
  const fields = sequence(signed);
  if (fields[0]?.tag === 0xa0) integer(only(fields.shift()));
  const [serial, inner, issuer, validity, subject, key, ...rest] = fields;
  const [from, to, ...more] = sequence(validity);
  const [keyMethod, keyBits, ...otherBits] = sequence(key);
  for (const tag of [0x81, 0x82]) if (rest[0]?.tag === tag) bitString(rest.shift(), tag);
  const extensions = rest[0]?.tag === 0xa3 ? sequence(only(rest.shift())).map(readExtension) : [];
  if (others.length + more.length + otherBits.length + rest.length > 0) throw new Broken();
  for (const part of [inner, method, keyMethod]) checkAlgorithm(part);
  bitString(keyBits);
  return {
    raw: whole.raw, end: whole.end, signed: signed.raw, signature: bitString(signature), method, inner,
    serial: integer(serial), issuer: readName(issuer), subject: readName(subject), from: time(from), to: time(to), key: key.raw,
    extensions,
  };
}
const certificateKey = ({key}) => reading(() => spki(key), () => openssl("03000072", "digital envelope", "decode error", "EVP_"));
const pemErrors = {"no start line": "0480006C", "bad end line": "04800066", "bad base64 decode": "04800064"};
function readCertificate(data) {
  // Like Node.js, this tells what is wrong with the PEM text, if both fail.
  let reason;
  try {
    const block = [...blocks(data.toString("latin1"))].find(({label}) => certificateLabels.includes(label));
    if (!block) throw new Broken("no start line");
    const der = decoded(block);
    const read = certificate(der);
    if (read.end !== der.length) throw new Broken();
    return read;
  } catch (error) {
    reason = error.message;
  }
  return reading(() => certificate(data), () => Object.hasOwn(pemErrors, reason) ?
    openssl(pemErrors[reason], "PEM", reason, "PEM_") : openssl("0680009B", "asn1 encoding", "too long", "ASN1_"));
}
// Reads an extension of a certificate. Without it the result is undefined, and
// for one that cannot be read it is the last argument.
const extensionOf = (certificate, id, read, broken) => {
  const found = held.get(certificate).extensions.find(one => one.id === id);
  if (!found) return undefined;
  try {
    return read(element(found.value));
  } catch (error) {
    if (error instanceof Broken) return broken;
    throw error;
  }
};

// The forms of extensions, as far as OpenSSL reads them.
const each = read => ({value}) => { for (const part of elements(value)) read(part); };
const soundName = part => {
  try {
    alternativeName(part);
  } catch (error) {
    if (!(error instanceof Unsupported)) throw error; // Only the text of such a name is not supported.
  }
};
const soundNames = each(soundName);
const implied = ({value}) => integer({tag: 2, value}); // Its tag tells its place.
const subtrees = each(tree => {
  const [base = {}, ...range] = sequence(tree);
  soundName(base);
  optional(range, [[0x80, implied], [0x81, implied]]);
});
const reasons = ({value}) => { if (!(value[0] < 8)) throw new Broken(); };
const revocationList = point => {
  const parts = sequence(point);
  const place = part => optional([only(part)], [[0xa0, soundNames], [0xa1, ({value}) => readName({tag: 0x30, value: tlv(0x31, value)})]]);
  optional(parts, [[0xa0, place], [0x81, reasons], [0xa2, soundNames]]);
  if (!parts.some(({tag, value}) => tag === 0xa0 || tag === 0xa2 && value.length > 0)) throw new Broken(); // Neither a place nor an issuer.
};
// Like OpenSSL, this takes no certificate for an authority that has an extension
// twice, or one of these in another form: the numbers of the keys, names,
// constraints, places of revocation lists, and uses.
const extensionForms = {
  "2.5.29.14": part => inside(part, 4), "2.5.29.17": part => sequence(part).map(soundName),
  "2.5.29.30": part => optional(sequence(part), [[0xa0, subtrees], [0xa1, subtrees]]),
  "2.5.29.31": part => sequence(part).map(revocationList),
  "2.5.29.35": part => optional(sequence(part), [[0x80, () => {}], [0xa1, soundNames], [0x82, implied]]),
  "2.5.29.37": uses => sequence(uses).map(use => objectId(inside(use, 6))),
};
const sound = ({extensions}) => new Set(extensions.map(({id}) => id)).size === extensions.length && extensions.every(({id, value}) => {
  try {
    extensionForms[id]?.(element(value));
    return true;
  } catch (error) {
    if (error instanceof Broken) return false;
    throw error;
  }
});

class X509Certificate {
  constructor(buffer) {
    if (typeof buffer !== "string" && !ArrayBuffer.isView(buffer)) throw wrongType("buffer", "of type string or an instance of Buffer, TypedArray, or DataView", buffer);
    held.set(this, readCertificate(binary(buffer, "buffer")));
  }
  get raw() { return Buffer.from(held.get(this).raw); }
  get fingerprint() { return fingerprint(this, "sha1"); }
  get fingerprint256() { return fingerprint(this, "sha256"); }
  get fingerprint512() { return fingerprint(this, "sha512"); }
  get serialNumber() {
    const {serial} = held.get(this);
    const size = serial < 0n ? -serial : serial;
    return `${serial < 0n ? "-" : ""}${size === 0n ? "0" : shortest(size).toString("hex").toUpperCase()}`;
  }
  get subject() { return nameLines(held.get(this).subject); }
  get issuer() { return nameLines(held.get(this).issuer); }
  get validFrom() { return timeText(held.get(this).from); }
  get validTo() { return timeText(held.get(this).to); }
  get validFromDate() { return new Date(held.get(this).from); }
  get validToDate() { return new Date(held.get(this).to); }
  get publicKey() { return keyObject("public", certificateKey(held.get(this))); }
  get subjectAltName() { return extensionOf(this, "2.5.29.17", names => sequence(names).map(alternativeName).join(", ")); }
  // Basic constraints name an authority. A key usage, if any, must fit to it.
  get ca() {
    if (!sound(held.get(this))) return false;
    const signs = extensionOf(this, "2.5.29.15", usage => {
      const [unused, first, ...more] = inside(usage, 3);
      return (first & 4) !== 0 && (unused < 3 || unused < 8 && more.length > 0);
    }, false);
    return signs !== false && extensionOf(this, "2.5.29.19", constraints => {
      const [flag, ...rest] = sequence(constraints);
      if (rest.length > 1 || rest.some(length => integer(length) < 0n)) throw new Broken();
      return flag?.tag === 1 && flag.value.length === 1 && flag.value[0] !== 0;
    }, false) === true;
  }
  toString() { return pem("CERTIFICATE", held.get(this).raw); }
  toJSON() { return this.toString(); }
  verify(key) {
    if (!(key instanceof KeyObject)) throw wrongType("pkey", "an instance of KeyObject", key);
    const {type: kind, content} = owned(key);
    if (kind !== "public") throw wrongValue("pkey", key);
    const {signed, signature, method, inner} = held.get(this);
    let used;
    try {
      used = signatureMethod(method);
    } catch (error) {
      if (error instanceof Broken) return false;
      throw error;
    }
    const {type, name, options} = used;
    if (!method.raw.equals(inner.raw) || type !== content.type) return false;
    return type === "ed25519" ? verifyEdwards(content, signed, signature) : verifyDigest(content, name, digest(name, signed), signature, options);
  }
}
const fingerprint = (certificate, name) => digest(name, held.get(certificate).raw).toString("hex").toUpperCase().match(/../g).join(":");
for (const name of ["infoAccess", "issuerCertificate", "keyUsage", "signatureAlgorithm", "signatureAlgorithmOid"]) {
  Object.defineProperty(X509Certificate.prototype, name, {configurable: true, get() { throw unsupported(`X509Certificate.${name}`); }});
}
for (const name of ["checkEmail", "checkHost", "checkIP", "checkIssued", "checkPrivateKey", "toLegacyObject"]) {
  X509Certificate.prototype[name] = () => { throw unsupported(`X509Certificate.${name}`); };
}

// WebCrypto for the same keys. HMAC and digests stay with the runtime.
const problem = (name, message) => new DOMException(message, name);
const webHashes = {"SHA-1": ["sha1", "1"], "SHA-256": ["sha256", "256"], "SHA-384": ["sha384", "384"], "SHA-512": ["sha512", "512"]};
const webNames = ["RSASSA-PKCS1-v1_5", "RSA-PSS", "ECDSA", "Ed25519"];
const webName = algorithm => webNames.find(name => name.toUpperCase() === String(algorithm?.name ?? algorithm).toUpperCase());
const keyFormats = ["raw", "raw-public", "raw-secret", "raw-seed", "pkcs8", "spki", "jwk"];
const checkFormat = format => {
  if (!keyFormats.includes(format)) throw wrongValue("format", format);
};
const allUsages = ["encrypt", "decrypt", "sign", "verify", "deriveKey", "deriveBits", "wrapKey", "unwrapKey"];
const usageList = usages => {
  if (typeof usages !== "object" || typeof usages?.[Symbol.iterator] !== "function") throw wrongType("keyUsages", "a sequence", usages);
  const list = [...usages];
  for (const usage of list) if (!allUsages.includes(usage)) throw wrongValue("keyUsages", usage);
  return allUsages.filter(usage => list.includes(usage));
};
// Takes the parts of an algorithm that the operation needs.
function chosen(algorithm, operation) {
  const name = webName(algorithm);
  if (!name) throw problem("NotSupportedError", "Unrecognized algorithm name");
  const importing = operation === "importKey";
  const result = {name};
  if (importing ? name.startsWith("RSA") : name === "ECDSA") {
    if (algorithm.hash === undefined) throw failure(TypeError, "ERR_MISSING_OPTION", `The algorithm ${name} needs a hash`);
    const hash = String(algorithm.hash?.name ?? algorithm.hash).toUpperCase();
    if (!Object.hasOwn(webHashes, hash)) throw problem("NotSupportedError", `The AWS Emulator's Lambda runtime does not support the digest ${hash}`);
    result.hash = {name: hash};
  }
  if (importing && name === "ECDSA") {
    const curve = curves.find(({name}) => name === algorithm.namedCurve);
    if (!curve) throw problem("NotSupportedError", "Unrecognized namedCurve");
    result.namedCurve = curve.name;
  }
  if (!importing && name === "RSA-PSS") {
    const length = Number(algorithm.saltLength);
    if (algorithm.saltLength === undefined) throw failure(TypeError, "ERR_MISSING_OPTION", "RSA-PSS needs a saltLength");
    if (!(length > -1 && length < 2 ** 32)) throw failure(TypeError, Number.isFinite(length) ? "ERR_OUT_OF_RANGE" : "ERR_INVALID_ARG_TYPE", "The saltLength of RSA-PSS is out of range");
    result.saltLength = Math.trunc(length);
  }
  return result;
}

class CryptoKey {
  constructor(type, content, properties, mark) {
    if (mark !== making) throw failure(TypeError, "ERR_ILLEGAL_CONSTRUCTOR", "Illegal constructor");
    held.set(this, {type, content, ...properties});
  }
  get type() { return owned(this).type; }
  get extractable() { return owned(this).extractable; }
  get algorithm() { return owned(this).algorithm; }
  get usages() { return owned(this).usages; }
}
Object.defineProperty(CryptoKey.prototype, Symbol.toStringTag, {value: "CryptoKey", configurable: true});

function cryptoKey(type, content, algorithm, extractable, usages) {
  const {name, namedCurve, hash} = algorithm;
  const allowed = type === "private" ? "sign" : "verify";
  if (usages.some(usage => usage !== allowed)) throw problem("SyntaxError", `Unsupported key usage for ${name} key`);
  if (content.type !== {ECDSA: "ec", Ed25519: "ed25519"}[name] && !(content.type === "rsa" && name.startsWith("RSA"))) throw problem("DataError", "Invalid key type");
  if (namedCurve && content.curve.name !== namedCurve) throw problem("DataError", "Named curve mismatch");
  if (type === "private" && usages.length === 0) throw problem("SyntaxError", "Usages cannot be empty when importing a private key.");
  const details = content.type === "rsa" ? {modulusLength: bitLength(content.n), publicExponent: new Uint8Array(shortest(content.e)), hash} : namedCurve ? {namedCurve} : {};
  return new CryptoKey(type, content, {algorithm: {name, ...details}, extractable, usages}, making);
}
function checkJwk(jwk, {name, namedCurve, hash}, extractable, usages) {
  const [kty, crv, algs] = {
    ECDSA: ["EC", namedCurve, {"P-256": ["ES256"], "P-384": ["ES384"], "P-521": ["ES512"]}[namedCurve]],
    Ed25519: ["OKP", "Ed25519", ["Ed25519", "EdDSA"]],
  }[name] ?? ["RSA", undefined, [`${name === "RSA-PSS" ? "PS" : "RS"}${webHashes[hash.name][1]}`]];
  const checks = {
    'Invalid JWK "kty" Parameter': jwk.kty === kty,
    'JWK "crv" does not match the requested algorithm': crv === undefined || jwk.crv === crv,
    'JWK "alg" does not match the requested algorithm': jwk.alg === undefined || algs.includes(jwk.alg),
    'Invalid JWK "use" Parameter': usages.length === 0 || jwk.use === undefined || jwk.use === "sig",
    'JWK "ext" Parameter and extractable mismatch': jwk.ext !== false || !extractable,
    "Duplicate key operation": !jwk.key_ops || new Set(jwk.key_ops).size === [...jwk.key_ops].length,
    "Key operations and usage mismatch": !jwk.key_ops || usages.every(usage => jwk.key_ops.includes(usage)),
  };
  if (jwk.key_ops !== undefined && !Array.isArray(jwk.key_ops)) throw wrongType("keyData.key_ops", "a sequence", jwk.key_ops);
  for (const [message, passed] of Object.entries(checks)) if (!passed) throw problem("DataError", message);
}
function imported(format, data, algorithm, extractable, usages) {
  checkFormat(format);
  const list = usageList(usages);
  const chosenAlgorithm = chosen(algorithm, "importKey");
  const {name, namedCurve} = chosenAlgorithm;
  const raw = (format === "raw" || format === "raw-public") && !name.startsWith("RSA");
  if (format === "jwk") data ??= {};
  if (!raw && !["jwk", "spki", "pkcs8"].includes(format)) throw problem("NotSupportedError", `Unable to import ${name} using ${format} format`);
  if (format === "jwk" ? typeof data !== "object" && typeof data !== "function" : typeof data === "string" || !isBytes(data)) throw wrongType("keyData", format === "jwk" ? "a JSON web key" : buffers, data);
  const type = format === "pkcs8" || format === "jwk" && data.d !== undefined ? "private" : "public";
  // A wrong use comes before a wrong key.
  if (list.some(usage => usage !== (type === "private" ? "sign" : "verify"))) throw problem("SyntaxError", `Unsupported key usage for ${name} key`);
  if (format === "jwk") checkJwk(data, chosenAlgorithm, extractable, list);
  const read = () => {
    if (format === "jwk") return fromJwk(data, type === "private");
    const bytes = binary(data, "keyData");
    if (format === "spki") return spki(bytes);
    if (format === "pkcs8") return privateKey(bytes, "pkcs8");
    if (name === "ECDSA") return point(curves.find(({name}) => name === namedCurve), bytes);
    if (bytes.length !== 32) throw new Broken();
    return {type: "ed25519", x: bytes};
  };
  let content;
  try {
    content = read();
  } catch (error) {
    throw error instanceof Unsupported ? problem("NotSupportedError", error.message) : problem("DataError", "Invalid keyData");
  }
  if (format === "jwk" && content.type === "ed25519" && !content.x.equals(base64(data.x))) throw problem("DataError", "Invalid keyData");
  return cryptoKey(type, content, chosenAlgorithm, Boolean(extractable), list);
}
function webExport(format, key) {
  checkFormat(format);
  const {type, content, extractable, algorithm: {name, hash}, usages} = owned(key);
  const plain = {...content, compressed: false};
  if (!extractable) throw problem("InvalidAccessError", "key is not extractable");
  if (format === "jwk") {
    const alg = name === "Ed25519" ? name : name !== "ECDSA" && `${name === "RSA-PSS" ? "PS" : "RS"}${webHashes[hash.name][1]}`;
    return {key_ops: [...usages], ext: true, ...alg && {alg}, ...written.jwk(content)};
  }
  const result = {
    spki: () => type === "public" && written.spki(plain), pkcs8: () => type === "private" && written.pkcs8(plain),
    raw: () => type === "public" && {ec: () => writtenPoint(content), ed25519: () => content.x, rsa: () => undefined}[content.type](),
  }[format === "raw-public" ? "raw" : format]?.();
  if (!result) throw problem("NotSupportedError", `Unable to export ${name} ${type} key using ${format} format`);
  return new Uint8Array(result).buffer;
}
function webSignature(operation, algorithm, key, data, signature) {
  const {name, hash, saltLength} = chosen(algorithm, operation);
  const {content, type, algorithm: own, usages} = owned(key);
  if (name !== own.name) throw problem("InvalidAccessError", "Key algorithm mismatch");
  if (!usages.includes(operation)) throw problem("InvalidAccessError", `Unable to use this key to ${operation}`);
  for (const [label, value] of [["data", data], ...operation === "verify" ? [["signature", signature]] : []]) if (typeof value === "string" || !isBytes(value)) throw wrongType(label, buffers, value);
  const message = binary(data, "data");
  const digestOf = webHashes[(hash ?? own.hash)?.name]?.[0];
  const options = {dsaEncoding: "ieee-p1363", ...name === "RSA-PSS" && {padding: paddings.pss, saltLength}};
  if (name === "RSA-PSS" && saltLength > Math.ceil((own.modulusLength - 1) / 8) - digests[digestOf].size - 2) throw problem("OperationError", "The operation failed for an operation-specific reason");
  if (type === "public") {
    const bytes = binary(signature, "signature");
    return digestOf ? verifyDigest(content, digestOf, digest(digestOf, message), bytes, options) : verifyEdwards(content, message, bytes);
  }
  try {
    return new Uint8Array(digestOf ? signDigest(content, digestOf, digest(digestOf, message), options) : signEdwards(content, message)).buffer;
  } catch {
    throw problem("OperationError", "The operation failed for an operation-specific reason");
  }
}

const refused = {
  "key generation": ["generateKey", "generateKeySync", "generateKeyPair", "generateKeyPairSync"],
  "key agreement": ["ECDH", "createECDH", "DiffieHellman", "DiffieHellmanGroup", "createDiffieHellman", "createDiffieHellmanGroup", "getDiffieHellman", "diffieHellman", "encapsulate", "decapsulate"],
  "public key encryption": ["publicEncrypt", "publicDecrypt", "privateEncrypt", "privateDecrypt"],
  scrypt: ["scrypt", "scryptSync"],
};

const additions = {
  KeyObject, createPublicKey, createPrivateKey, createSecretKey, X509Certificate, hash, Sign, Verify, sign, verify,
  createSign: (algorithm, options) => new Sign(algorithm, options), createVerify: (algorithm, options) => new Verify(algorithm, options),
};
for (const [feature, names] of Object.entries(refused)) {
  for (const name of names) additions[name] = function () { throw unsupported(`${feature} (crypto.${name})`); };
}

// What functions of the runtime take instead of a KeyObject.
function keyBytes(key) {
  if (!(key instanceof KeyObject)) return key;
  const {type, content} = owned(key);
  if (type !== "secret") throw failure(TypeError, "ERR_CRYPTO_INVALID_KEY_OBJECT_TYPE", `Invalid key object type ${type}, expected secret.`);
  return content;
}
// Each function takes the one of the runtime, which keeps the other algorithms.
const isOurs = key => key instanceof CryptoKey;
const subtle = {
  importKey: (own, ...values) => (webName(values[2]) ? imported : own)(...values),
  exportKey: (own, ...values) => (isOurs(values[1]) ? webExport : own)(...values),
  sign: (own, algorithm, key, data) => isOurs(key) ? webSignature("sign", algorithm, key, data) : own(algorithm, key, data),
  verify: (own, algorithm, key, signature, data) => isOurs(key) ? webSignature("verify", algorithm, key, data, signature) : own(algorithm, key, signature, data),
  generateKey(own, algorithm, ...values) {
    if (webName(algorithm)) throw problem("NotSupportedError", unsupported(`key generation (crypto.subtle.generateKey with ${webName(algorithm)})`).message);
    return own(algorithm, ...values);
  },
};
module.exports = {additions, subtle, keyBytes, CryptoKey, isKeyObject: value => value instanceof KeyObject, isCryptoKey: isOurs};
