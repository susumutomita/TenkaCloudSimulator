// Compares the keys, signatures and certificates of node_crypto.cjs with those
// of this Node.js: the same call must give the same result, or an error of the
// same class with the same code. The keys are made for each run. Everything
// else that is random comes from a fixed seed.
import assert from "node:assert/strict";
import {execFileSync} from "node:child_process";
import {copyFileSync, mkdtempSync, rmSync, writeFileSync} from "node:fs";
import {createRequire} from "node:module";
import {tmpdir} from "node:os";
import {join} from "node:path";
import test, {after} from "node:test";
import {fileURLToPath} from "node:url";

const require = createRequire(import.meta.url);
const source = name => fileURLToPath(new URL(`../../internal/aws/provision/${name}`, import.meta.url));
const native = require("node:crypto");

const surface = () => [native, native.webcrypto, native.subtle, Object.getPrototypeOf(native.subtle), native.constants, require("node:util").types, globalThis]
  .map(owner => Object.entries(Object.getOwnPropertyDescriptors(owner)).filter(([name]) => name !== "awslambda"));
const before = surface();
const file = require(source("node_crypto.cjs"));
require(source("node_compat.cjs"));
const loaded = surface();
test("changes nothing in the crypto of Node.js", () => {
  // The compatibility file replaces parts of globalThis that are no crypto.
  const own = ([name]) => !["setTimeout", "fetch"].includes(name);
  for (const [at, owner] of before.entries()) assert.deepEqual(loaded[at].filter(own), owner.filter(own));
});

const {subtle} = native;
const ours = {
  ...file.additions, constants: native.constants,
  createHmac: (algorithm, key) => native.createHmac(algorithm, file.keyBytes(key)),
  subtle: Object.fromEntries(Object.entries(file.subtle).map(([name, call]) => [name, async (...values) => call(subtle[name].bind(subtle), ...values)])),
};
const isKey = value => value instanceof native.KeyObject || value instanceof ours.KeyObject;
const plain = value => {
  if (isKey(value)) return value.type === "secret" ? value.export().toString("hex") : [value.type, value.asymmetricKeyType, value.asymmetricKeyDetails, value.export({format: "jwk"})];
  if (value instanceof ArrayBuffer) return Buffer.from(value).toString("hex");
  return value;
};
const failed = error => ({error: error.name, code: error.code});
// Makes one call with both and returns the result, or {error, code}.
const same = (call, message) => {
  const [expected, actual] = [native, ours].map(crypto => {
    try {
      return plain(call(crypto));
    } catch (error) {
      return failed(error);
    }
  });
  assert.deepEqual(actual, expected, message);
  return expected;
};
const accepted = (call, message) => assert.equal(same(call, message)?.error, undefined, message);
const refused = (call, message) => assert.notEqual(same(call, message)?.error, undefined, message);
// For what Node.js accepts but this file refuses on purpose.
const stricter = (call, message) => {
  assert.doesNotThrow(() => call(native), message);
  assert.throws(() => call(ours), message);
};

let state = 1013;
const random = limit => {
  state = state + 0x6d2b79f5 | 0;
  let mixed = Math.imul(state ^ state >>> 15, 1 | state);
  mixed = mixed + Math.imul(mixed ^ mixed >>> 7, 61 | mixed) ^ mixed;
  return ((mixed ^ mixed >>> 14) >>> 0) % limit;
};
const randomBytes = size => Buffer.from(Array.from({length: size}, () => random(256)));

const pair = (type, options) => {
  const {publicKey, privateKey} = native.generateKeyPairSync(type, options);
  return {
    publicKey, privateKey, public: publicKey.export({type: "spki", format: "pem"}), private: privateKey.export({type: "pkcs8", format: "pem"}),
    jwk: publicKey.export({format: "jwk"}), secret: privateKey.export({format: "jwk"}),
  };
};
const rsa = pair("rsa", {modulusLength: 2048});
const odd = [1024, 1025, 1031].map(modulusLength => pair("rsa", {modulusLength})); // Sizes that are no full bytes.
const curves = {"P-256": pair("ec", {namedCurve: "P-256"}), "P-384": pair("ec", {namedCurve: "P-384"}), "P-521": pair("ec", {namedCurve: "P-521"})};
const edwards = pair("ed25519");
const all = [rsa, ...odd, ...Object.values(curves), edwards];
const message = Buffer.from("header.payload");

// DER.
const tlv = (tag, ...parts) => {
  const value = Buffer.concat(parts);
  const {length} = value;
  return Buffer.concat([Buffer.from(length < 0x80 ? [tag, length] : length < 0x100 ? [tag, 0x81, length] : [tag, 0x82, length >> 8, length & 0xff]), value]);
};
const hex = text => Buffer.from(text, "hex");
const number = buffer => BigInt(`0x${buffer.toString("hex") || "0"}`);
const fixed = (value, size) => hex(value.toString(16).padStart(size * 2, "0"));
const bytesOf = value => fixed(value, Math.ceil(value.toString(16).length / 2));
const integer = value => {
  if (value < 0n) return tlv(2, fixed((1n << 528n) + value, 66));
  const content = bytesOf(value);
  return tlv(2, content[0] < 0x80 ? Buffer.alloc(0) : Buffer.alloc(1), content);
};
const zero = Buffer.alloc(1);
const nothing = tlv(5);
const ids = {
  rsa: tlv(6, hex("2a864886f70d010101")), ec: tlv(6, hex("2a8648ce3d0201")), edwards: tlv(6, hex("2b6570")),
  "P-256": tlv(6, hex("2a8648ce3d030107")), "P-384": tlv(6, hex("2b81040022")),
};
const pem = (label, der) => `-----BEGIN ${label}-----\n${der.toString("base64").replace(/.{1,64}/g, "$&\n")}-----END ${label}-----\n`;
const numbers = Object.fromEntries(Object.entries(odd[0].secret).filter(([name]) => name !== "kty").map(([name, value]) => [name, number(Buffer.from(value, "base64url"))]));
const primes = ["n", "e", "d", "p", "q", "dp", "dq", "qi"];

test("reads and writes keys like Node.js", () => {
  for (const key of all) {
    for (const [kind, create, types] of [["publicKey", "createPublicKey", ["spki", "pkcs1"]], ["privateKey", "createPrivateKey", ["pkcs8", "pkcs1", "sec1"]]]) {
      const written = {type: types[0], format: "pem"};
      accepted(crypto => crypto[create]({key: key[kind].export({format: "jwk"}), format: "jwk"}));
      accepted(crypto => crypto.createPublicKey({key: key[kind].export({format: "jwk"}), format: "jwk"}));
      for (const type of ["spki", "pkcs8", "pkcs1", "sec1"]) {
        for (const format of ["pem", "der"]) {
          same(crypto => crypto[create](key[kind].export(written)).export({type, format}), `${key.jwk.crv} ${type}`);
          let data;
          try {
            data = key[kind].export({type, format});
          } catch {
            continue;
          }
          for (const read of [create, "createPublicKey"]) for (const as of ["spki", "pkcs8", "pkcs1", "sec1"]) same(crypto => crypto[read]({key: data, format, type: as}), `${type} as ${as}`);
          if (format === "pem") for (const input of [data, Buffer.from(data), {key: data}, new Uint8Array(Buffer.from(data)).buffer]) accepted(crypto => crypto[create](input));
        }
      }
    }
    accepted(crypto => crypto.createPublicKey(crypto.createPrivateKey(key.private)));
    refused(crypto => crypto.createPublicKey(crypto.createPublicKey(key.public)));
    refused(crypto => crypto.createPrivateKey(crypto.createPrivateKey(key.private)));
    refused(crypto => crypto.createPrivateKey(key.public));
  }
});

test("compares and describes keys like Node.js", () => {
  const create = crypto => [crypto.createPublicKey(rsa.public), crypto.createPrivateKey(rsa.private), crypto.createPublicKey(odd[0].public), crypto.createPublicKey(edwards.public), crypto.createSecretKey("ab", "hex"),
    crypto.createSecretKey(Buffer.from([0xab])), crypto.createSecretKey(new ArrayBuffer(2))];
  for (let one = 0; one < 7; one++) {
    same(crypto => [create(crypto)[one]].map(key => [key.type, key.symmetricKeySize, key.asymmetricKeyType, String(key), key instanceof crypto.KeyObject, key.constructor.name])[0]);
    for (let two = 0; two < 7; two++) {
      const equal = crypto => create(crypto)[one].equals(create(crypto)[two]);
      const wanted = one === two || one + two === 9 && Math.abs(one - two) === 1; // Two secret keys have the same byte.
      assert.equal(equal(ours), wanted, `${one} ${two}`);
      // After it compares different kinds of keys, Node.js can throw an error in the next call.
      const kinds = [0, 1, 0, 2, 3, 3, 3];
      if (kinds[one] === kinds[two]) assert.equal(equal(native), wanted, `${one} ${two}`);
    }
    for (const crypto of [native, ours]) assert.throws(() => create(crypto)[one].equals("key"));
    for (const options of [undefined, {}, {format: "jwk"}, {format: "buffer"}, {format: "pem"}, {format: "text", type: "spki"}, {format: "pem", type: "text"}, {format: "jwk", passphrase: "x"}]) same(crypto => create(crypto)[one].export(options), JSON.stringify(options));
  }
  refused(crypto => new crypto.KeyObject("secret", {}));
  refused(crypto => new crypto.KeyObject("other", {}));
});

test("takes a secret key for an HMAC, and no other key", () => {
  accepted(crypto => crypto.createHmac("sha256", crypto.createSecretKey(message)).update("x").digest("hex"));
  // The text of a public key must not become the secret of a forged token.
  refused(crypto => crypto.createHmac("sha256", crypto.createPublicKey(rsa.public)));
});

test("reads PEM texts like Node.js", () => {
  const change = {
    "with CRLF": text => text.replaceAll("\n", "\r\n"), "with CR": text => text.replaceAll("\n", "\r"), "without the last line break": text => text.trimEnd(), "after other text": text => `note\n${text}note`,
    "after text on the same line": text => `note ${text}`, "before text on the same line": text => `${text.trimEnd()} note`, "after an empty line": text => text.replace("-----\n", "-----\n\n"),
    "with an empty line inside": text => text.replace(/\n(.{64})\n(?=[\s\S]*\n.{64}\n)/, "\n$1\n\n"), "with long lines": text => text.replace(/([^-])\n(?!-)/g, "$1"), "with spaces at the end": text => text.replaceAll("\n", " \t\n"),
    "with a space in front": text => ` ${text}`, "after a mark of the byte order": text => `\ufeff${text}`, "without an end": text => text.slice(0, text.indexOf("-----END")), "with another end": text => text.replace(/END /, "END X"),
    "with a wrong digit": text => text.replace(/\n(.{9})./, "\n$1*"), "with too much padding": text => text.replace("\n-----END", "=\n-----END"), "with a digit too many": text => text.replace("\n-----END", "A\n-----END"),
    "after another block": text => pem("OTHER", message) + text, "after a block without an end": text => `-----BEGIN OTHER-----\n${text}`, "twice": text => text + text, "with other data": text => text.replace(/\n[\s\S]*\n-----END/, "\nAAAA\n-----END"),
    "with nothing": text => text.replace(/\n[\s\S]*\n-----END/, "\n-----END"), "with bytes at the end": text => pem(/BEGIN (.*?)-/.exec(text)[1], Buffer.concat([Buffer.from(text.replace(/-----.*-----|\n/g, ""), "base64"), zero])),
  };
  for (const [name, edit] of Object.entries(change)) {
    for (const text of [rsa.public, rsa.publicKey.export({type: "pkcs1", format: "pem"}), curves["P-256"].private, curves["P-256"].privateKey.export({type: "sec1", format: "pem"})]) {
      for (const create of ["createPublicKey", "createPrivateKey"]) {
        // The code tells the reader's reason only for some of these texts.
        const [expected, actual] = [native, ours].map(crypto => {
          try {
            return plain(crypto[create](edit(text)));
          } catch {
            return "refused";
          }
        });
        assert.deepEqual(actual, expected, `${create} ${name}`);
      }
    }
  }
});

test("refuses inputs that are no key like Node.js", () => {
  const inputs = [undefined, null, 1, true, "", "x", [], {}, Buffer.alloc(0), () => 1, {key: 1}, {key: null}, {key: "x", format: "other"}, {key: "x", format: "der"}, {key: "x", format: "der", type: "other"}, {key: "x", type: "other"},
    {key: "", format: "der", type: "spki"}, {key: "", format: "der", type: "pkcs8"}, {key: rsa.private, type: "spki"}, {key: rsa.public, passphrase: 1}, {key: "x", format: "jwk"}, {key: null, format: "jwk"}, {key: [], format: "jwk"}];
  for (const input of inputs) for (const create of ["createPublicKey", "createPrivateKey", "createSecretKey"]) same(crypto => crypto[create](input), `${create} ${JSON.stringify(input)}`);
});

test("reads JSON Web Keys like Node.js", () => {
  const changes = {absent: () => undefined, number: () => 1, empty: () => "", short: () => "AQ", long: text => `AAAA${text}`, standard: text => text.replaceAll("-", "+").replaceAll("_", "/"), cut: text => text.slice(0, -4), other: text => "_".repeat(text.length)};
  for (const {jwk, secret} of [odd[0], curves["P-256"], curves["P-521"], edwards]) {
    for (const [create, key] of [["createPublicKey", jwk], ["createPublicKey", secret], ["createPrivateKey", secret], ["createPrivateKey", jwk]]) {
      for (const name of Object.keys(key)) {
        for (const [change, edit] of Object.entries(changes)) {
          // Node.js reads a private number of a curve that is out of range.
          const outside = key.kty === "EC" && name === "d" && ["empty", "other"].includes(change);
          (outside ? stricter : same)(crypto => crypto[create]({key: {...key, [name]: edit(key[name])}, format: "jwk"}), `${create} ${key.kty} ${name} ${change}`);
        }
      }
    }
  }
  const {jwk} = curves["P-256"];
  for (const crv of ["P-384", "p-256", "prime256v1", "other"]) same(crypto => crypto.createPublicKey({key: {...jwk, crv}, format: "jwk"}), crv);
  refused(crypto => crypto.createPublicKey({key: {...jwk, x: jwk.y, y: jwk.x}, format: "jwk"}));
  const p = 2n ** 256n - 2n ** 224n + 2n ** 192n + 2n ** 96n - 1n; // The x of this point is 5, so x + p has 32 bytes too.
  const y = 0x459243b9aa581806fe913bce99817ade11ca503c64d9a3c533415c083248fbccn;
  for (const [x, wanted] of [[5n, accepted], [5n + p, refused]]) wanted(crypto => crypto.createPublicKey({key: {kty: "EC", crv: "P-256", x: fixed(x, 32).toString("base64url"), y: fixed(y, 32).toString("base64url")}, format: "jwk"}));
});

const spki = (id, parameters, bits) => tlv(0x30, tlv(0x30, id, ...parameters), tlv(3, zero, bits));
const pkcs8 = (id, parameters, content, ...rest) => tlv(0x30, integer(0n), tlv(0x30, id, ...parameters), tlv(4, content), ...rest);

test("reads the structures of RSA keys like Node.js", () => {
  const values = primes.map(name => integer(numbers[name]));
  const [inner, whole] = [tlv(0x30, values[0], values[1]), tlv(0x30, integer(0n), ...values)];
  const open = (der, type, create = "createPublicKey") => crypto => crypto[create]({key: der, format: "der", type});
  for (const [name, der, wanted] of [["complete", spki(ids.rsa, [nothing], inner), accepted], ["without parameters", spki(ids.rsa, [], inner), same], ["with a longer null", spki(ids.rsa, [tlv(5, zero)], inner), refused],
    ["with two parameters", spki(ids.rsa, [nothing, nothing], inner), refused], ["with bytes at the end", Buffer.concat([spki(ids.rsa, [nothing], inner), zero]), accepted], ["with bytes after the numbers", spki(ids.rsa, [nothing], Buffer.concat([inner, zero])), same],
    ["with a third number", spki(ids.rsa, [nothing], tlv(0x30, values[0], values[1], values[1])), refused], ["with another element", tlv(0x30, tlv(0x30, ids.rsa, nothing), tlv(3, zero, inner), nothing), refused],
    ["cut", spki(ids.rsa, [nothing], inner).subarray(0, -1), refused]]) wanted(open(der, "spki"), name);
  stricter(open(tlv(0x30, tlv(0x30, ids.rsa, nothing), tlv(3, Buffer.from([1]), inner)), "spki"), "with unused bits");
  const attribute = tlv(0x30, ids.rsa, tlv(0x31, nothing));
  for (const [name, der, type, wanted] of [["complete", pkcs8(ids.rsa, [nothing], whole), "pkcs8", accepted], ["with attributes", pkcs8(ids.rsa, [nothing], whole, tlv(0xa0, attribute)), "pkcs8", accepted], ["PKCS #1", whole, "pkcs1", accepted],
    ["PKCS #1 with a number too many", tlv(0x30, integer(0n), ...values, integer(1n)), "pkcs1", refused], ["PKCS #1 with a number too few", tlv(0x30, integer(0n), ...values.slice(1)), "pkcs1", refused],
    ["with nothing", pkcs8(ids.rsa, [nothing], Buffer.alloc(0)), "pkcs8", refused], ["cut", pkcs8(ids.rsa, [nothing], whole).subarray(0, -1), "pkcs8", refused]]) wanted(open(der, type, "createPrivateKey"), name);
  for (const [name, der] of [["with other attributes", pkcs8(ids.rsa, [nothing], whole, tlv(0xa0, nothing))], ["with attributes twice", pkcs8(ids.rsa, [nothing], whole, tlv(0xa0), tlv(0xa0))],
    ["of version 2", tlv(0x30, integer(2n), tlv(0x30, ids.rsa, nothing), tlv(4, whole))], ["of version 0 with a public key", pkcs8(ids.rsa, [nothing], whole, tlv(0x81, zero, zero))]]) {
    for (const crypto of [native, ours]) assert.throws(() => open(der, "pkcs8", "createPrivateKey")(crypto), {name: "Error"}, name);
  }
  for (const name of primes.slice(2)) refused(open(tlv(0x30, integer(0n), ...primes.map(part => integer(part === name ? 1n << 1024n : numbers[part]))), "pkcs1", "createPrivateKey"), `${name} longer than the modulus`);
});

test("reads the structures of other keys like Node.js", () => {
  const {secret, private: text} = curves["P-256"];
  const [x, y, d] = ["x", "y", "d"].map(name => Buffer.from(secret[name], "base64url"));
  const last = y.at(-1) & 1;
  const [whole, compressed] = [Buffer.concat([Buffer.from([4]), x, y]), Buffer.concat([Buffer.from([2 + last]), x])];
  const points = {whole, compressed, otherHalf: Buffer.concat([Buffer.from([3 - last]), x]), infinity: null, empty: Buffer.alloc(0), short: whole.subarray(0, -1), long: Buffer.concat([whole, zero]), off: Buffer.concat([whole.subarray(0, -1), Buffer.from([y.at(-1) ^ 1])]),
    unknown: Buffer.concat([Buffer.from([5]), x, y]), noPoint: Buffer.concat([Buffer.from([2]), fixed(1n, 32)]), tooLarge: Buffer.concat([Buffer.from([2]), Buffer.alloc(32, 0xff)]), zero: Buffer.concat([Buffer.from([4]), Buffer.alloc(64)])};
  const open = (der, type, create = "createPublicKey") => crypto => crypto[create]({key: der, format: "der", type});
  const sec1 = (parameters, ...point) => tlv(0x30, integer(1n), tlv(4, d), ...parameters.map(id => tlv(0xa0, id)), ...point.map(bits => tlv(0xa1, tlv(3, zero, bits))));
  for (const [name, bits] of Object.entries(points)) {
    if (!bits) continue; // The process of Node.js ends when it describes the point at infinity.
    same(open(spki(ids.ec, [ids["P-256"]], bits), "spki"), name);
    for (const crypto of [native, ours]) {
      const read = open(sec1([ids["P-256"]], bits), "sec1", "createPrivateKey");
      if (["whole", "compressed", "otherHalf"].includes(name)) assert.doesNotThrow(() => read(crypto), name);
      else assert.throws(() => read(crypto), name);
    }
  }
  assert.throws(() => open(spki(ids.ec, [ids["P-256"]], zero), "spki")(ours));
  refused(open(spki(ids.ec, [ids["P-384"]], whole), "spki"), "point of another curve");
  for (const [name, der, wanted] of [["without a point", sec1([ids["P-256"]]), accepted], ["without a curve", sec1([]), refused], ["with a point", sec1([ids["P-256"]], whole), accepted], ["with two curves", tlv(0x30, integer(1n), tlv(4, d), tlv(0xa0, ids["P-256"], ids["P-256"])), refused],
    ["with an empty point", tlv(0x30, integer(1n), tlv(4, d), tlv(0xa0, ids["P-256"]), tlv(0xa1)), refused], ["with another element", tlv(0x30, integer(1n), tlv(4, d), tlv(0xa0, ids["P-256"]), nothing), refused]]) {
    wanted(open(der, "sec1", "createPrivateKey"), name);
    if (wanted === accepted) for (const type of ["sec1", "pkcs8"]) same(crypto => open(der, "sec1", "createPrivateKey")(crypto).export({type, format: "der"}), name);
  }
  stricter(open(tlv(0x30, integer(0n), tlv(4, d), tlv(0xa0, ids["P-256"])), "sec1", "createPrivateKey"), "of version 0");
  stricter(open(pkcs8(ids.ec, [ids["P-256"]], sec1([ids["P-384"]])), "pkcs8", "createPrivateKey"), "with two different curves");
  const order = 0xffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632551n;
  for (const secret of [0n, order]) stricter(open(tlv(0x30, integer(1n), tlv(4, fixed(secret, 32)), tlv(0xa0, ids["P-256"]), tlv(0xa1, tlv(3, zero, whole))), "sec1", "createPrivateKey"), `secret number ${secret}`);
  same(crypto => crypto.createPrivateKey(text));
  const seed = randomBytes(32);
  for (const [name, der, wanted] of [["complete", pkcs8(ids.edwards, [], tlv(4, seed)), accepted], ["with a short seed", pkcs8(ids.edwards, [], tlv(4, seed.subarray(1))), refused], ["with a long seed", pkcs8(ids.edwards, [], tlv(4, seed, zero)), refused],
    ["without the inner element", pkcs8(ids.edwards, [], seed), refused]]) wanted(open(der, "pkcs8", "createPrivateKey"), name);
  for (const [name, der, wanted] of [["complete", spki(ids.edwards, [], seed), accepted], ["with 31 bytes", spki(ids.edwards, [], seed.subarray(1)), refused], ["with 33 bytes", spki(ids.edwards, [], Buffer.concat([seed, zero])), refused]]) wanted(open(der, "spki"), name);
  for (const crypto of [native, ours]) assert.throws(() => open(spki(ids.edwards, [nothing], seed), "spki")(crypto), "with parameters");
});

test("reads damaged keys only when Node.js does", () => {
  for (const {publicKey, privateKey} of [odd[0], curves["P-256"], edwards]) {
    for (const [key, create, type] of [[publicKey, "createPublicKey", "spki"], [privateKey, "createPrivateKey", "pkcs8"]]) {
      const der = key.export({type, format: "der"});
      for (let at = 0; at < der.length; at += at < 40 ? 1 : 1 + random(6)) { // The first bytes hold the structure.
        for (const value of [0, 0x30, 0x80, 0xff, der[at] ^ 1, random(256)]) {
          const changed = Buffer.from(der);
          changed[at] = value;
          let result;
          try {
            result = plain(ours[create]({key: changed, format: "der", type}));
          } catch {
            continue;
          }
          assert.deepEqual(result, plain(native[create]({key: changed, format: "der", type})), `byte ${at} = ${value}`);
        }
      }
    }
  }
});

const hashes = ["md5", "sha1", "sha256", "sha384", "sha512"];
// Each signature that one side makes, and changes of it, must have one result.
const crossCheck = (algorithm, key, options, name) => {
  const data = randomBytes(random(60));
  for (const signer of [native, ours]) {
    const signature = signer.sign(algorithm, data, {key: key.private, ...options});
    const verify = (bytes, more) => same(crypto => crypto.verify(algorithm, data, {key: key.public, ...options, ...more}, bytes), name);
    assert.equal(verify(signature), true, name);
    assert.equal(same(crypto => crypto.verify(algorithm, Buffer.concat([data, zero]), {key: key.public, ...options}, signature)), false, name);
    if (algorithm) assert.equal(same(crypto => crypto.createVerify(algorithm).update(data).verify({key: key.public, ...options}, signature)), true, name);
    const changed = Buffer.from(signature);
    changed[random(changed.length)] ^= 1 << random(8);
    for (const bytes of [changed, signature.subarray(0, -1), Buffer.concat([signature, zero]), Buffer.concat([zero, signature]), Buffer.alloc(0), Buffer.alloc(signature.length), Buffer.alloc(signature.length, 0xff)]) assert.equal(verify(bytes), false, name);
  }
};

test("signs and verifies with RSA like Node.js", () => {
  for (const key of [rsa, ...odd]) {
    for (const hash of key === rsa ? ["sha256"] : hashes) {
      crossCheck(hash, key, {}, hash);
      for (const saltLength of [undefined, -1, -2, -3, -4, 0, 20]) {
        const options = {key: key.private, padding: native.constants.RSA_PKCS1_PSS_PADDING, saltLength};
        if (same(crypto => crypto.sign(hash, message, options).length, `${hash} ${saltLength}`).error) continue;
        crossCheck(hash, key, {padding: options.padding, saltLength}, `${hash} ${saltLength}`);
        for (const signer of [native, ours]) {
          const signature = signer.sign(hash, message, options);
          for (const other of [undefined, -1, -2, -3, -4, 0, 19, 20, 21]) same(crypto => crypto.verify(hash, message, {...options, key: key.public, saltLength: other}, signature), `${hash} ${saltLength} as ${other}`);
          assert.equal(same(crypto => crypto.verify(hash, message, key.public, signature)), false);
        }
      }
    }
    // The same number as the signature, but not below the modulus.
    const signature = native.sign("sha256", message, key.private);
    const larger = number(signature) + number(Buffer.from(key.jwk.n, "base64url"));
    assert.equal(same(crypto => crypto.verify("sha256", message, key.public, bytesOf(larger))), false);
  }
  for (const [saltLength, wanted] of [[62, accepted], [63, refused], [-5, refused]]) wanted(crypto => crypto.sign("sha512", message, {key: odd[0].private, padding: 6, saltLength}).length, saltLength);
  assert.equal(same(crypto => crypto.verify("sha256", message, rsa.public, native.sign("sha256", message, odd[0].private))), false);
  const short = pair("rsa", {modulusLength: 512});
  crossCheck("sha256", short, {}, "short key");
  refused(crypto => crypto.sign("sha512", message, short.private));
  assert.equal(same(crypto => crypto.verify("sha512", message, short.public, Buffer.alloc(64, 1))), false);
});

test("signs with RSA keys whose parts do not fit together only when the result is right", () => {
  const key = changes => tlv(0x30, integer(0n), ...primes.map(name => integer({...numbers, ...changes}[name])));
  for (const changes of [{dp: numbers.dp ^ 2n}, {dq: numbers.dq ^ 2n}, {qi: numbers.qi ^ 2n}, {p: 0n}, {q: 0n}]) {
    const signature = ours.sign("sha256", message, {key: key(changes), format: "der", type: "pkcs1"});
    assert.ok(native.verify("sha256", message, odd[0].public, signature), Object.keys(changes)[0]);
  }
  // Node.js calculates with neither of these public numbers.
  const wide = pair("rsa", {modulusLength: 3080});
  for (const [n, e] of [[numbers.n + 1n, numbers.e], [numbers.n, numbers.n + 2n], [number(Buffer.from(wide.jwk.n, "base64url")), (1n << 64n) + 1n]]) {
    const text = value => bytesOf(value).toString("base64url");
    assert.equal(same(crypto => crypto.verify("sha256", message, {key: {kty: "RSA", n: text(n), e: text(e)}, format: "jwk"}, Buffer.concat([zero, Buffer.alloc(bytesOf(n).length - 1, 7)]))), false);
  }
});

const infos = {md5: "3020300c06082a864886f70d020505000410", sha1: "3021300906052b0e03021a05000414", sha256: "3031300d060960864801650304020105000420", sha384: "3041300d060960864801650304020205000430", sha512: "3051300d060960864801650304020305000440"};
const digest = (hash, ...parts) => native.createHash(hash).update(Buffer.concat(parts)).digest();

test("refuses each wrong byte of a PKCS #1 padding like Node.js", () => {
  const [key] = odd;
  // A signature of any block, made with the private key and no padding.
  const verify = (hash, block) => {
    const signature = native.privateEncrypt({key: key.private, padding: native.constants.RSA_NO_PADDING}, block);
    return same(crypto => crypto.verify(hash, message, key.public, signature), `${hash} ${block.toString("hex")}`);
  };
  const size = 128;
  for (const hash of hashes) {
    const info = Buffer.concat([hex(infos[hash]), digest(hash, message)]);
    const fill = size - info.length - 3;
    const right = Buffer.concat([Buffer.from([0, 1]), Buffer.alloc(fill, 0xff), zero, info]);
    assert.equal(verify(hash, right), true);
    for (let at = 1; at < size; at += hash === "sha256" ? 1 : 1 + random(9)) {
      const block = Buffer.from(right);
      block[at] ^= 1 << random(8);
      assert.equal(verify(hash, block), false, `byte ${at}`);
    }
    // A short padding, with free bytes after the digest or before the padding.
    for (const short of [0, 7, 8, fill - 1]) {
      assert.equal(verify(hash, Buffer.concat([Buffer.from([0, 1]), Buffer.alloc(short, 0xff), zero, info, Buffer.alloc(fill - short, 7)])), false);
      assert.equal(verify(hash, Buffer.concat([Buffer.alloc(fill - short), Buffer.from([0, 1]), Buffer.alloc(short, 0xff), zero, info])), false);
    }
    assert.equal(verify(hash, Buffer.concat([Buffer.from([0, 1]), Buffer.alloc(size - 3 - digest(hash, message).length, 0xff), zero, digest(hash, message)])), false, "without the name of the digest");
  }
  const bare = Buffer.concat([hex("302f300b0609608648016503040201" + "0420"), digest("sha256", message)]);
  assert.equal(verify("sha256", Buffer.concat([Buffer.from([0, 1]), Buffer.alloc(size - 3 - bare.length, 0xff), zero, bare])), false, "without the null");
});

test("refuses each wrong part of a PSS padding like Node.js", () => {
  const hash = "sha256";
  const mask = (seed, length, name) => Buffer.concat(Array.from({length: Math.ceil(length / 20)}, (_, at) => digest(name, seed, Buffer.from([0, 0, 0, at])))).subarray(0, length);
  for (const key of odd) {
    const bits = key.publicKey.asymmetricKeyDetails.modulusLength - 1;
    const [size, length] = [Math.ceil((bits + 1) / 8), Math.ceil(bits / 8)];
    const verify = ({salt = randomBytes(5), separator = 1, fill = 0, trailer = 0xbc, front = Buffer.alloc(8), top = 0, lead = 0, maskHash = hash, flip = 0}) => {
      const check = digest(hash, front, digest(hash, message), salt);
      const data = Buffer.concat([Buffer.alloc(length - 34 - salt.length), Buffer.from([separator]), salt]);
      if (fill) data[1] = fill;
      const mixed = mask(check, data.length, maskHash);
      const masked = Buffer.from(data.map((byte, at) => byte ^ mixed[at]));
      masked[0] = masked[0] & 0xff >> 8 * length - bits | top;
      check[3] ^= flip;
      const block = Buffer.concat([Buffer.alloc(size - length, lead), masked, check, Buffer.from([trailer])]);
      let signature;
      try {
        signature = native.privateEncrypt({key: key.private, padding: native.constants.RSA_NO_PADDING}, block);
      } catch {
        return false; // The block is not below the modulus.
      }
      const results = [-1, -2, -3, 0, 5, 32].map(saltLength => same(crypto => crypto.verify(hash, message, {key: key.public, padding: 6, saltLength}, signature), `${bits} ${saltLength}`));
      return results.includes(true);
    };
    for (const salt of [5, 0, 32, length - 34].map(randomBytes)) assert.equal(verify({salt}), true);
    assert.equal(verify({salt: Buffer.from([1, 0, 1])}), true, "a salt that looks like the end of the padding");
    for (const wrong of [{separator: 0}, {separator: 2}, {fill: 1}, {fill: 0xff}, {trailer: 0xcc}, {front: Buffer.alloc(8, 1)}, {maskHash: "sha1"}, {flip: 1}, ...size > length ? [{lead: 1}] : []]) assert.equal(verify(wrong), false, JSON.stringify(wrong));
    if (bits % 8) assert.equal(verify({top: 0x100 >> 8 * length - bits & 0xff}), false, "a bit above the length of the block");
  }
});

test("signs and verifies with curves like Node.js", () => {
  for (const [name, key] of Object.entries(curves)) {
    for (const [at, hash] of [...hashes, null, undefined].entries()) {
      const dsaEncoding = ["der", "ieee-p1363", undefined][at % 3];
      crossCheck(hash, key, {dsaEncoding}, `${name} ${hash} ${dsaEncoding}`);
    }
    for (const other of all) if (other !== key) assert.equal(same(crypto => crypto.verify("sha256", message, other.public, native.sign("sha256", message, key.private)), name) === true, false);
  }
});

const orders = {"P-256": 0xffffffff00000000ffffffffffffffffbce6faada7179e84f3b9cac2fc632551n, "P-521": 2n ** 521n - 0x5ae79787c40d069948033feb708f65a2fc44a36477663b851449048e16ec79bf7n};
test("reads ECDSA signatures like Node.js", () => {
  for (const [name, order] of Object.entries(orders)) {
    const key = curves[name];
    const size = Math.ceil(order.toString(16).length / 2);
    const raw = native.sign("sha256", message, {key: key.private, dsaEncoding: "ieee-p1363"});
    const [r, s] = [number(raw.subarray(0, size)), number(raw.subarray(size))];
    const der = bytes => same(crypto => crypto.verify("sha256", message, key.public, bytes), `${name} ${bytes.toString("hex")}`);
    const fixedSize = (one, two) => same(crypto => crypto.verify("sha256", message, {key: key.public, dsaEncoding: "ieee-p1363"}, Buffer.concat([fixed(one, size), fixed(two, size)])), `${name} ${one} ${two}`);
    assert.equal(der(tlv(0x30, integer(r), integer(s))), true);
    assert.equal(der(tlv(0x30, integer(r), integer(order - s))), true); // Both numbers are valid.
    const edges = [0n, 1n, order - 1n, order, order + 1n, r, s];
    for (const one of edges) {
      for (const two of edges) {
        assert.equal(der(tlv(0x30, integer(one), integer(two))), one === r && two === s);
        assert.equal(fixedSize(one, two), one === r && two === s);
      }
    }
    for (const [one, two] of [[r + order, s], [r, s + order], [-r, s], [r, -s], [r - order, s], [r, s - order]]) assert.equal(der(tlv(0x30, integer(one), integer(two))), false);
    const [first, second] = [integer(r), integer(s)];
    const whole = tlv(0x30, first, second);
    for (const bytes of [Buffer.concat([whole, zero]), tlv(0x30, first, second, zero), tlv(0x30, first, second, nothing), tlv(0x30, first), tlv(0x30), tlv(0x31, first, second), tlv(0x30, tlv(3, first.subarray(2)), second), tlv(0x30, tlv(2, zero, zero, first.subarray(2)), second),
      tlv(0x30, first, tlv(2, zero, zero, second.subarray(2))), tlv(0x30, tlv(2), second), Buffer.concat([hex("3080"), first, second, zero, zero]), Buffer.concat([Buffer.from([0x30, 0x82, 0, first.length + second.length]), first, second]),
      tlv(0x30, whole), raw, Buffer.concat([Buffer.from([0x3f, 0x10, first.length + second.length]), first, second])]) assert.equal(der(bytes), false);
    for (let at = 0; at < whole.length; at++) assert.equal(der(whole.subarray(0, at)), false);
    for (const bytes of [raw.subarray(1), Buffer.concat([raw, zero]), Buffer.concat([zero, raw]), Buffer.alloc(0)]) {
      const key256 = {key: key.public, dsaEncoding: "ieee-p1363"};
      assert.equal(same(crypto => crypto.verify("sha256", message, key256, bytes)), false);
      refused(crypto => crypto.createVerify("sha256").update(message).verify(key256, bytes));
    }
  }
});

// Slow and simple calculations with points, to make signatures with chosen numbers.
const mod = (value, modulus) => (value % modulus + modulus) % modulus;
const power = (base, exponent, modulus) => {
  let result = 1n;
  for (base = mod(base, modulus); exponent > 0n; exponent >>= 1n) {
    if (exponent & 1n) result = result * base % modulus;
    base = base * base % modulus;
  }
  return result;
};
const inverse = (value, prime) => power(value, prime - 2n, prime);
const times = (add, zeroPoint) => (count, point) => {
  let sum = zeroPoint;
  for (; count > 0n; count >>= 1n) {
    if (count & 1n) sum = add(sum, point);
    point = add(point, point);
  }
  return sum;
};

test("adds the points of a curve in each special case", () => {
  const [p, order] = [2n ** 256n - 2n ** 224n + 2n ** 192n + 2n ** 96n - 1n, orders["P-256"]];
  const base = [0x6b17d1f2e12c4247f8bce6e563a440f277037d812deb33a0f4a13945d898c296n, 0x4fe342e2fe1a7f9b8ee7eb4a7c0f9e162bce33576b315ececbb6406837bf51f5n];
  const add = (one, two) => {
    if (!one || !two) return one ?? two;
    if (one[0] === two[0] && one[1] !== two[1]) return undefined;
    const slope = one[0] === two[0] ? (3n * one[0] ** 2n - 3n) * inverse(2n * one[1], p) : (two[1] - one[1]) * inverse(two[0] - one[0], p);
    const x = mod(slope ** 2n - one[0] - two[0], p);
    return [x, mod(slope * (one[0] - x) - one[1], p)];
  };
  const multiply = times(add);
  const verify = ([x, y], r, s) => same(crypto => crypto.verify("sha256", message, {
    key: crypto.createPublicKey({key: {kty: "EC", crv: "P-256", x: fixed(x, 32).toString("base64url"), y: fixed(y, 32).toString("base64url")}, format: "jwk"}), dsaEncoding: "ieee-p1363",
  }, Buffer.concat([fixed(r, 32), fixed(s, 32)])));
  const e = number(digest("sha256", message));
  // A point whose x is not below the order: r is x minus the order.
  let x = order + 1n, y;
  for (;; x++) {
    const square = mod(x ** 3n - 3n * x + 0x5ac635d8aa3a93e7b3ebbd55769886bc651d06b0cc53b0f63bce3c3e27d2604bn, p);
    y = power(square, (p + 1n) / 4n, p);
    if (y * y % p === square) break;
  }
  const [r, s] = [x - order, number(randomBytes(20))];
  const key = add(multiply(mod(s * inverse(r, order), order), [x, y]), multiply(mod(-e * inverse(r, order), order), base));
  assert.equal(verify(key, r, s), true);
  assert.equal(verify(key, r + 1n, s), false);
  // The two parts of the sum are the same point, or cancel each other.
  const any = number(randomBytes(20));
  assert.equal(verify(multiply(mod(-e * inverse(any, order), order), base), any, s), false);
  const secret = 7n, equal = e * inverse(secret, order) % order, point = multiply(2n * e % order, base);
  assert.equal(verify(multiply(secret, base), equal, 1n), mod(point[0], order) === equal);
  for (const secret of [1n, 2n, order - 1n]) {
    for (const once of [1n, 2n, number(randomBytes(20))]) {
      const r = multiply(once, base)[0] % order;
      assert.equal(verify(multiply(secret, base), r, mod(inverse(once, order) * (e + r * secret), order)), true);
    }
  }
});

test("signs and verifies with Ed25519 like Node.js", () => {
  const other = pair("ed25519");
  for (let count = 0; count < 10; count++) {
    const data = randomBytes(count * 13);
    const signature = native.sign(null, data, edwards.private);
    assert.deepEqual(ours.sign(null, data, edwards.private), signature);
    assert.equal(same(crypto => crypto.verify(null, data, other.public, signature)), false);
    crossCheck(null, edwards, {}, "Ed25519");
  }
  for (const algorithm of ["sha256", "sha512"]) {
    refused(crypto => crypto.sign(algorithm, message, edwards.private));
    refused(crypto => crypto.verify(algorithm, message, edwards.public, Buffer.alloc(64)));
    refused(crypto => crypto.createSign(algorithm).update(message).sign(edwards.private));
    refused(crypto => crypto.createVerify(algorithm).update(message).verify(edwards.public, Buffer.alloc(64)));
  }
});

test("refuses the special points and numbers of Ed25519 like Node.js", () => {
  const p = 2n ** 255n - 19n, order = 2n ** 252n + 27742317777372353535851937790883648493n;
  const d = mod(-121665n * inverse(121666n, p), p), root = power(2n, (p - 1n) / 4n, p);
  const add = ([x1, y1], [x2, y2]) => {
    const product = d * x1 * x2 * y1 * y2 % p;
    return [mod((x1 * y2 + y1 * x2) * inverse(1n + product, p), p), mod((y1 * y2 + x1 * x2) * inverse(1n - product, p), p)];
  };
  const multiply = times(add, [0n, 1n]);
  const read = y => {
    const square = mod((y * y - 1n) * inverse(d * y * y + 1n, p), p);
    const x = power(square, (p + 3n) / 8n, p);
    return [x, x * root % p].find(value => value * value % p === square);
  };
  const little = value => fixed(value, 32).reverse();
  const write = ([x, y]) => little(y | (x & 1n) << 255n);
  const by = 4n * inverse(5n, p) % p, bx = read(by);
  const base = [bx % 2n ? p - bx : bx, by];
  const verify = (key, data, first, s) => same(crypto => crypto.verify(null, data, {key: {kty: "OKP", crv: "Ed25519", x: key.toString("base64url")}, format: "jwk"}, Buffer.concat([first, little(s)])), `${key.toString("hex")} ${first.toString("hex")} ${s}`);
  // The eight points of small order.
  let eighth;
  for (let y = 2n; !eighth; y++) {
    const x = read(y);
    const point = x === undefined ? [0n, 1n] : multiply(order, [x, y]);
    if (multiply(4n, point)[0] !== 0n || multiply(4n, point)[1] !== 1n) eighth = point;
  }
  const small = Array.from({length: 8}, (_, at) => multiply(BigInt(at), eighth));
  const [secret, once] = [number(randomBytes(31)), number(randomBytes(31))];
  const [key, first] = [multiply(secret, base), multiply(once, base)];
  const challenge = (first, key, data) => {
    const buffer = native.createHash("sha512").update(Buffer.concat([first, key, data])).digest();
    return number(buffer.reverse()) % order;
  };
  const [k, r] = [write(key), write(first)];
  const s = (once + challenge(r, k, message) * secret) % order;
  assert.equal(verify(k, message, r, s), true);
  for (const wrong of [s + order, s + 2n * order, s + 8n * order, s | 1n << 255n, order, 0n, 2n ** 256n - 1n]) assert.equal(verify(k, message, r, wrong), false);
  for (const point of small) {
    // Such a key fits to every message of some kind, and such a first part to a known key.
    const bytes = write(point);
    for (let count = 0; count < 8; count++) assert.equal(verify(bytes, randomBytes(4), r, once), false, "small key");
    assert.equal(verify(k, message, bytes, challenge(bytes, k, message) * secret % order), false, "small first part");
    // A key with a small part next to a good one is valid for some messages.
    for (let count = 0; count < 4; count++) {
      const [mixed, data] = [write(add(key, point)), randomBytes(4)];
      verify(mixed, data, r, (once + challenge(r, mixed, data) * secret) % order);
    }
  }
  for (let y = p; y < 2n ** 255n; y += 3n) for (const sign of [0n, 1n << 255n]) assert.equal(verify(little(y | sign), message, r, once), false, "y not below the prime");
  for (let count = 0; count < 20; count++) assert.equal(verify(randomBytes(32), message, randomBytes(32), 0n), false, "random key");
});

test("reads algorithm names like Node.js", () => {
  for (const name of ["RSA-SHA256", "sha256", "SHA256", "SHA-256", "sha2-256", "RSA-SHA2-256", "sha256WithRSAEncryption", "RSA-SHA1", "rsa-sha1-2", "ssl3-sha1", "RSA-MD5", "ssl3-md5", "SHA384", "RSA-SHA512", "RSA-SHA-256", "ecdsa-with-SHA256", "sha256WithRSA", "constructor", "other", "", 1, {}]) {
    for (const key of [odd[0], curves["P-256"]]) {
      same(crypto => native.verify(name, message, key.public, crypto.sign(name, message, key.private)), `${name}`);
      same(crypto => native.verify(name, message, key.public, crypto.createSign(name).update(message).sign(key.private)), `${name}`);
      same(crypto => crypto.createVerify(name).update(message).verify(key.public, native.sign("sha256", message, key.private)), `${name}`);
    }
    same(crypto => crypto.hash(name, "x"), `${name}`);
  }
});

test("streams data into a signature like Node.js", () => {
  const signature = native.sign("sha256", message, rsa.private);
  const words = new Uint16Array(new Uint8Array(message).buffer);
  const verify = fill => same(crypto => {
    const stream = crypto.createVerify("RSA-SHA256");
    fill(stream);
    return stream.verify(rsa.public, signature);
  }, String(fill));
  for (const fill of [stream => stream.update("header.").update(Buffer.from("payload")), stream => stream.update(message.toString("hex"), "hex"), stream => stream.update(message.toString("base64"), "base64"), stream => stream.update(words),
    stream => stream.update(new DataView(words.buffer)), stream => stream.write(message), stream => { stream.write("header."); stream.write("payload"); stream.end(); }, stream => stream.end(message), stream => stream.end(message.toString("hex"), "hex")]) assert.equal(verify(fill), true);
  for (const fill of [() => {}, stream => stream.update("header"), stream => stream.update("646", "hex"), stream => stream.update(1), stream => stream.update(), stream => stream.update(new ArrayBuffer(4))]) assert.notEqual(verify(fill), true);
  for (const encoding of ["hex", "base64", "base64url", "latin1", "buffer", undefined]) {
    same(crypto => crypto.createSign("sha256").update(message).sign(rsa.private, encoding));
    assert.equal(same(crypto => crypto.createVerify("sha256").update(message).verify(rsa.public, encoding ? signature.toString(encoding === "buffer" ? "latin1" : encoding) : signature, encoding)), encoding !== "buffer");
  }
  const changed = Buffer.from("before");
  const signer = ours.createSign("sha256").update(changed);
  changed.fill(0);
  assert.deepEqual(signer.sign(rsa.private), native.sign("sha256", Buffer.from("before"), rsa.private));
  for (const misuse of [stream => { stream.sign(rsa.private); return stream.sign(rsa.private); }, stream => { stream.sign(rsa.private); return stream.update("x"); }]) refused(crypto => misuse(crypto.createSign("sha256").update("x")));
  // A wrong key does not end the stream.
  assert.equal(same(crypto => {
    const stream = crypto.createVerify("sha256").update(message);
    for (const key of ["x", edwards.public]) assert.throws(() => stream.verify(key, signature));
    return stream.verify(rsa.public, signature);
  }), true);
  same(crypto => [crypto.createSign("sha256") instanceof crypto.Sign, crypto.Verify("sha256") instanceof crypto.Verify, crypto.Sign("sha256") instanceof require("node:stream").Writable]);
  assert.throws(() => { const stream = ours.createSign("sha256"); stream.end(); stream.write("x"); }, {code: "ERR_STREAM_WRITE_AFTER_END"});
});

test("reads the arguments of a signature like Node.js", () => {
  const values = [undefined, null, 0, 1, 1.5, "", "x", true, {}, []];
  for (const [key, algorithm] of [[odd[0], "sha256"], [curves["P-256"], "sha256"], [edwards, null]]) {
    const signature = native.sign(algorithm, message, key.private);
    const sign = (...input) => same(crypto => native.verify(algorithm, message, key.public, crypto.sign(...input)), JSON.stringify(input));
    const verify = (...input) => same(crypto => crypto.verify(...input), JSON.stringify(input));
    for (const value of values) {
      sign(algorithm, value, key.private);
      sign(algorithm, message, value);
      if (value !== undefined) sign(algorithm, message, key.private, value);
      verify(algorithm, value, key.public, signature);
      verify(algorithm, message, value, signature);
      verify(algorithm, message, key.public, value);
      for (const name of ["padding", "saltLength", "dsaEncoding", "context", "format", "type", "passphrase"]) {
        sign(algorithm, message, {key: key.private, [name]: value});
        verify(algorithm, message, {key: key.public, [name]: value}, signature);
        if (!algorithm) continue;
        same(crypto => native.verify(algorithm, message, key.public, crypto.createSign(algorithm).update(message).sign({key: key.private, [name]: value})), `${name} ${value}`);
        same(crypto => crypto.createVerify(algorithm).update(message).verify({key: key.public, [name]: value}, signature), `${name} ${value}`);
      }
      if (algorithm) {
        same(crypto => crypto.createSign(algorithm).update(message).sign(value).length > 0, `${value}`);
        same(crypto => crypto.createVerify(algorithm).update(message).verify(value, signature), `${value}`);
        same(crypto => crypto.createVerify(algorithm).update(message).verify(key.public, value), `${value}`);
      }
    }
    for (const padding of [2, 3, 4, 7]) for (const call of [() => sign(algorithm, message, {key: key.private, padding}), () => verify(algorithm, message, {key: key.public, padding}, signature)]) call();
    for (const make of ["createPrivateKey", "createPublicKey"]) {
      const text = make === "createPrivateKey" ? key.private : key.public;
      same(crypto => native.verify(algorithm, message, key.public, crypto.sign(algorithm, message, crypto[make](text))));
      same(crypto => crypto.verify(algorithm, message, crypto[make](text), signature));
      same(crypto => crypto.verify(algorithm, message, {key: crypto[make](text)}, signature));
    }
    refused(crypto => crypto.sign(algorithm, message, crypto.createSecretKey(message)));
    refused(crypto => crypto.verify(algorithm, message, crypto.createSecretKey(message), signature));
  }
  assert.equal(same(crypto => crypto.verify("sha256", message, {key: odd[0].public, padding: 6, saltLength: -9}, Buffer.alloc(128))).code, "ERR_OSSL_INVALID_SALT_LENGTH");
});

test("calls back after a signature like Node.js", async () => {
  const signature = native.sign("sha256", message, rsa.private);
  for (const [name, input] of [["sign", ["sha256", message, rsa.private]], ["verify", ["sha256", message, rsa.public, signature]], ["verify", ["sha256", message, rsa.public, zero]], ["sign", ["sha256", message, {key: rsa.private, padding: 7}]]]) {
    const [expected, actual] = await Promise.all([native, ours].map(crypto => new Promise(resolve => {
      let returned = false;
      assert.equal(crypto[name](...input, (error, result) => resolve({returned, error: error && failed(error), result})), undefined);
      returned = true;
    })));
    // Only the error of a call without a callback has a code in Node.js.
    assert.deepEqual([actual.returned, actual.error?.error, plain(actual.result)], [true, expected.error?.error, name === "sign" && expected.result ? signature : expected.result]);
  }
});

test("hashes at once like Node.js", () => {
  for (const hash of hashes) for (const encoding of [undefined, "hex", "base64", "base64url", "buffer", "other", 1, {outputEncoding: "base64"}, {outputLength: 32}]) same(crypto => crypto.hash(hash, "é", encoding), `${hash} ${encoding}`);
  for (const input of [message, new Uint16Array([1, 300]), new DataView(new ArrayBuffer(3)), new ArrayBuffer(3), 1, undefined, null, {}]) same(crypto => crypto.hash("sha256", input));
});

// Certificates that this test signs.
const keyIds = {sha1: "2a8648ce3d0401", sha256: "2a8648ce3d040302", sha384: "2a8648ce3d040303", sha512: "2a8648ce3d040304"};
const rsaIds = {md5: 4, sha1: 5, sha256: 11, sha384: 12, sha512: 13};
const algorithmOf = (key, hash) => key.jwk.kty === "OKP" ? tlv(0x30, ids.edwards) : key.jwk.kty === "EC" ? tlv(0x30, tlv(6, hex(keyIds[hash]))) : tlv(0x30, tlv(6, hex("2a864886f70d0101"), Buffer.from([rsaIds[hash]])), nothing);
const nameOf = (...parts) => tlv(0x30, ...parts.map(([id, text, tag = 12]) => tlv(0x31, tlv(0x30, tlv(6, hex(id)), tlv(tag, Buffer.from(text))))));
const extension = (last, value, ...critical) => tlv(0x30, tlv(6, Buffer.from([0x55, 0x1d, last])), ...critical, tlv(4, value));
const time = text => tlv(text.length === 13 ? 23 : 24, Buffer.from(text));
const parts = {version: tlv(0xa0, integer(2n)), serial: integer(4242n), issuer: nameOf(["550403", "issuer"]), subject: nameOf(["550406", "JP", 19], ["55040a", "Example, Inc."], ["550403", "日本"]), from: "260101000000Z", to: "20500228010203Z", extensions: []};
const certify = (key, {hash = "sha256", algorithm = algorithmOf(key, hash), outer = algorithm, signature, subjectKey = key, validity, ...changes} = {}) => {
  const all = {...parts, ...changes};
  const signed = tlv(0x30, all.version, all.serial, algorithm, all.issuer, validity ?? tlv(0x30, time(all.from), time(all.to)), all.subject, subjectKey.publicKey.export({type: "spki", format: "der"}), ...all.extensions.length ? [tlv(0xa3, tlv(0x30, ...all.extensions))] : []);
  return tlv(0x30, signed, outer, tlv(3, zero, signature ?? native.sign(key.jwk.kty === "OKP" ? null : hash, signed, key.private)));
};
const properties = ["raw", "fingerprint", "fingerprint256", "fingerprint512", "serialNumber", "subject", "issuer", "validFrom", "validTo", "validFromDate", "validToDate", "publicKey", "ca", "subjectAltName"];
const compare = (der, name) => {
  accepted(crypto => new crypto.X509Certificate(der).toString(), name);
  for (const property of properties) same(crypto => new crypto.X509Certificate(der)[property], `${name} ${property}`);
};

test("reads certificates like Node.js", () => {
  for (const key of [odd[0], ...Object.values(curves), edwards]) {
    const der = certify(key);
    compare(der, key.jwk.crv);
    const text = pem("CERTIFICATE", der);
    for (const input of [text, Buffer.from(text), `note\n${text}`, text.replaceAll("CERTIFICATE", "X509 CERTIFICATE"), new Uint8Array(der)]) accepted(crypto => [new crypto.X509Certificate(input)].map(certificate => [certificate.toString(), certificate.toJSON(), JSON.stringify({certificate})])[0]);
    accepted(crypto => crypto.createPublicKey(text));
    refused(crypto => crypto.createPrivateKey(text));
  }
  const [key] = [curves["P-256"]];
  for (const serial of [0n, 1n, 127n, 128n, 255n, 256n, 2n ** 159n]) compare(certify(key, {serial: integer(serial)}), `serial ${serial}`);
  for (const serial of ["ff", "80", "ff7f"]) compare(certify(key, {serial: tlv(2, hex(serial))}), `serial ${serial}`);
  for (const [from, to] of [["500101000000Z", "491231235959Z"], ["20500101000000Z", "99991231235959Z"], ["240229120000Z", "260301010203Z"]]) compare(certify(key, {from, to}), from);
  for (const text of ["CN", " lead", "trail ", "#hash", "a+b", "a\"b\\c", "<a>;b", "a=b", "tab\tx", "del\x7f", "", "日本語 é", "x".repeat(300)]) compare(certify(key, {subject: nameOf(["550403", text]), extensions: [extension(17, tlv(0x30, tlv(0xa4, nameOf(["550403", text], ["2a0304", "own"]))))]}), text);
  for (const [tag, bytes] of [[19, "plain"], [20, Buffer.from([0xe9])], [22, "a@b"], [30, hex("65e500e9")]]) compare(certify(key, {subject: nameOf(["2a864886f70d010901", bytes, tag])}), `text of kind ${tag}`);
  compare(certify(key, {subject: tlv(0x30, tlv(0x31, tlv(0x30, tlv(6, hex("550403")), tlv(12, Buffer.from("a"))), tlv(0x30, tlv(6, hex("55040b")), tlv(12, Buffer.from("b"))))), issuer: nameOf()}), "two parts of one set, and an empty name");
  compare(certify(key, {subject: nameOf(...Array.from({length: 46}, (_, at) => [`5504${(at + 3).toString(16).padStart(2, "0")}`, "a"]).slice(0, 44), ["2a0304", "own"], ["0992268993f22c640119", "com", 22], ["550461", "o"], ["2b0601040182373c020103", "JP"])}), "all names");
  compare(certify(key, {version: tlv(0xa0, integer(0n))}), "version 1");
});

test("reads the extensions of certificates like Node.js", () => {
  const key = curves["P-256"];
  const names = [[0x82, "example.com"], [0x82, "*.example.com"], [0x82, "a, DNS:b"], [0x82, "a\"b"], [0x82, "a'b"], [0x82, "a\\b"], [0x82, "a\nb"], [0x82, "é"], [0x81, "a@example.com"], [0x86, "https://example.com/?a=b"], [0x87, Buffer.from([127, 0, 0, 1])],
    [0x87, hex("20010db8000000000000ff0000428329")], [0x87, Buffer.alloc(5)], [0x88, hex("2a0304")]].map(([tag, value]) => tlv(tag, Buffer.from(value)));
  for (const list of [...names.map(name => [name]), names, []]) compare(certify(key, {extensions: [extension(17, tlv(0x30, ...list))]}), "names");
  compare(certify(key, {extensions: [extension(17, tlv(0x30, names[0])), extension(17, tlv(0x30, names[1]))]}), "names twice");
  compare(certify(key, {extensions: [extension(17, Buffer.from("x"))]}), "names that cannot be read");
  const [yes, no] = [tlv(1, Buffer.from([0xff])), tlv(1, zero)];
  const usage = (...bits) => extension(15, tlv(3, Buffer.from(bits)), yes);
  const authority = (...content) => extension(19, tlv(0x30, ...content));
  for (const [name, wanted, ...extensions] of [["nothing", false], ["authority", true, authority(yes)], ["critical authority with a length", true, extension(19, tlv(0x30, yes, integer(0n)), yes)], ["no authority", false, authority()], ["an explicit no", false, authority(no)],
    ["authority with a fitting use", true, authority(yes), usage(1, 6)], ["authority with another use", false, authority(yes), usage(7, 0x80)], ["authority with a bit that is unused", false, authority(yes), usage(3, 4)], ["authority with a longer use", true, authority(yes), usage(7, 4, 0x80)],
    ["a use without authority", false, usage(1, 6)], ["authority twice", false, authority(yes), authority(yes)], ["authority with names twice", false, authority(yes), extension(17, tlv(0x30, names[0])), extension(17, tlv(0x30, names[1]))], ["authority with a use that cannot be read", false, authority(yes), extension(15, tlv(4, zero, Buffer.from([6])))],
    ["authority with a negative length", false, authority(yes, tlv(2, Buffer.from([0xff])))], ["authority with too much", false, authority(yes, integer(0n), integer(0n))], ["authority with bytes at the end", true, extension(19, Buffer.concat([tlv(0x30, yes), zero]))]]) {
    assert.equal(same(crypto => new crypto.X509Certificate(certify(key, {extensions})).ca, name), wanted, name);
  }
});

test("verifies certificates like Node.js", () => {
  const verify = (der, key) => same(crypto => new crypto.X509Certificate(der).verify(crypto.createPublicKey(key.public)));
  const other = pair("ec", {namedCurve: "P-256"});
  for (const [key, names] of [[rsa, ["sha1", "sha256", "sha384", "sha512"]], [curves["P-256"], Object.keys(keyIds)], [curves["P-384"], ["sha384"]], [edwards, [undefined]]]) {
    for (const hash of names) {
      const der = certify(key, {hash});
      assert.equal(verify(der, key), true, hash);
      for (const wrong of [other, odd[0], edwards]) if (wrong !== key) assert.equal(verify(der, wrong), false);
      const changed = Buffer.from(der);
      changed[der.indexOf("issuer")] ^= 1;
      assert.equal(verify(changed, key), false);
    }
  }
  const [key] = [curves["P-256"]];
  assert.equal(verify(certify(key, {outer: algorithmOf(key, "sha384")}), key), false, "two different algorithms");
  assert.equal(verify(certify(rsa, {algorithm: algorithmOf(key, "sha256")}), rsa), false, "algorithm of another key");
  for (const saltLength of [20, 32]) {
    const id = last => tlv(0x30, tlv(6, hex(`6086480165030402${last}`)), nothing);
    const algorithm = named => tlv(0x30, tlv(6, hex("2a864886f70d01010a")), tlv(0x30, tlv(0xa0, id("01")), tlv(0xa1, tlv(0x30, tlv(6, hex("2a864886f70d010108")), id("01"))), tlv(0xa2, integer(BigInt(named)))));
    const [draft] = [certify(rsa, {algorithm: algorithm(saltLength)})];
    const signed = draft.subarray(4, 4 + 4 + draft.readUInt16BE(6));
    const signature = native.sign("sha256", signed, {key: rsa.private, padding: 6, saltLength: 32});
    assert.equal(verify(certify(rsa, {algorithm: algorithm(saltLength), signature}), rsa), saltLength === 32, "PSS");
  }
  refused(crypto => new crypto.X509Certificate(certify(key)).verify(crypto.createPrivateKey(key.private)));
  refused(crypto => new crypto.X509Certificate(certify(key)).verify(key.public));
});

test("refuses damaged certificates like Node.js", () => {
  const der = certify(curves["P-256"], {extensions: [extension(19, tlv(0x30, tlv(1, Buffer.from([0xff]))), tlv(1, Buffer.from([0xff]))), extension(15, tlv(3, Buffer.from([1, 6])))]});
  for (const input of ["", "x", 1, undefined, {}, Buffer.alloc(0), der.subarray(0, -1), pem("CERTIFICATE", Buffer.concat([der, zero])), pem("CERTIFICATE", der.subarray(0, -1)), pem("OTHER", der), pem("CERTIFICATE", der).replace(/END.*/, ""), pem("CERTIFICATE", der).replace("\n-----END", "*\n-----END")]) {
    for (const crypto of [native, ours]) assert.throws(() => new crypto.X509Certificate(input), error => typeof input === "string" || ArrayBuffer.isView(input) ? /^ERR_OSSL_/.test(error.code) : error.code === "ERR_INVALID_ARG_TYPE", String(input));
  }
  for (let at = 0; at < der.length; at++) {
    for (const value of [0, 1, 0x30, 0x80, 0xff, der[at] ^ 1, random(256)]) {
      const changed = Buffer.from(der);
      changed[at] = value;
      let certificate;
      try {
        certificate = new ours.X509Certificate(changed);
      } catch (error) {
        assert.equal(error.name, "Error");
        continue;
      }
      assert.doesNotThrow(() => new native.X509Certificate(changed), `byte ${at} = ${value}`);
      // Node.js also says no when it cannot read an extension that this file does not use.
      if (certificate.ca && changed.includes(hex("551d0f"))) assert.equal(new native.X509Certificate(changed).ca, true, `byte ${at} = ${value}`);
    }
  }
  const [key] = [curves["P-256"]];
  for (const changes of [{validity: tlv(0x30, time(parts.from), time(parts.to), time(parts.to))}, {subject: tlv(0x30, tlv(0x31, tlv(0x30, tlv(6, hex("550403")), tlv(12, zero), nothing)))}, {algorithm: tlv(0x30, tlv(6, hex(keyIds.sha256)), nothing, nothing)}]) refused(crypto => new crypto.X509Certificate(certify(key, changes)));
});

// WebCrypto. The runtime keeps HMAC and digests.
const web = async (call, message) => {
  const [expected, actual] = await Promise.all([native, ours].map(async crypto => {
    try {
      const value = await call(crypto.subtle, crypto);
      return value?.algorithm ? [value.type, value.extractable, [...value.usages], {...value.algorithm}, String(value)] : plain(value);
    } catch (error) {
      return failed(error);
    }
  }));
  assert.deepEqual(actual, expected, message);
  return expected;
};
const algorithms = [[odd[0], {name: "RSASSA-PKCS1-v1_5", hash: "SHA-256"}, "RSASSA-PKCS1-v1_5"], [odd[0], {name: "RSA-PSS", hash: {name: "sha-384"}}, {name: "RSA-PSS", saltLength: 20}], [curves["P-256"], {name: "ECDSA", namedCurve: "P-256"}, {name: "ECDSA", hash: "SHA-256"}],
  [curves["P-521"], {name: "ecdsa", namedCurve: "P-521"}, {name: "ECDSA", hash: "SHA-512"}], [edwards, "Ed25519", "Ed25519"]];
const dataOf = ({publicKey, privateKey, jwk}, format, kind) => {
  if (format === "jwk") return (kind === "private" ? privateKey : publicKey).export({format});
  if (format === "raw") return jwk.kty === "EC" ? Buffer.concat([Buffer.from([4]), Buffer.from(jwk.x, "base64url"), Buffer.from(jwk.y, "base64url")]) : Buffer.from(jwk.x ?? "", "base64url");
  return (format === "spki" ? publicKey : privateKey).export({format: "der", type: format});
};
const formats = [["jwk", "public"], ["jwk", "private"], ["spki", "public"], ["pkcs8", "private"], ["raw", "public"]];

test("imports and exports CryptoKeys like Node.js", async () => {
  for (const [key, algorithm] of algorithms) {
    for (const [format, kind] of formats) {
      const data = dataOf(key, format, kind);
      for (const usages of [["verify"], ["sign"], [], ["sign", "verify"], ["encrypt"], ["other"], undefined]) for (const extractable of [true, false]) await web(subtle => subtle.importKey(format, data, algorithm, extractable, usages), `${format} ${kind} ${usages}`);
      const use = [kind === "private" ? "sign" : "verify"];
      for (const [to] of [...formats.slice(1), ["other"]]) for (const extractable of [true, false]) await web(async subtle => subtle.exportKey(to, await subtle.importKey(format, data, algorithm, extractable, use)), `${format} ${kind} to ${to}`);
      for (const [other] of algorithms) await web(subtle => subtle.importKey(format, dataOf(other, format, kind), algorithm, true, use), `${format} of another key`);
      if (format !== "jwk") for (const wrong of [Buffer.alloc(0), Buffer.concat([data, zero]), data.subarray(0, -1), "text", undefined]) if (!(format === "raw" && key.jwk.kty === "RSA")) await web(subtle => subtle.importKey(format, wrong, algorithm, true, use), `${format} damaged`);
    }
    for (const change of [{alg: "RS256"}, {alg: "PS384"}, {alg: "ES256"}, {alg: "ES512"}, {alg: "EdDSA"}, {alg: "Ed25519"}, {use: "sig"}, {use: "enc"}, {ext: false}, {key_ops: ["verify"]}, {key_ops: ["sign"]}, {key_ops: ["verify", "verify"]}, {key_ops: "verify"}, {kty: "other"}, {crv: "P-384"}, {x: "AA"}, {n: undefined}]) {
      for (const extractable of [true, false]) await web(subtle => subtle.importKey("jwk", {...key.jwk, ...change}, algorithm, extractable, ["verify"]), JSON.stringify(change));
    }
    await web(subtle => subtle.importKey("jwk", {...key.secret, x: other(key.secret.x)}, algorithm, true, ["sign"]), "public part of another key");
  }
  for (const algorithm of [{name: "RSA-PSS"}, {name: "RSA-PSS", hash: "other"}, {name: "ECDSA", namedCurve: "other"}, "other"]) await web(subtle => subtle.importKey("spki", dataOf(odd[0], "spki"), algorithm, true, ["verify"]), JSON.stringify(algorithm));
});
const other = text => text && `${text[0] === "A" ? "B" : "A"}${text.slice(1)}`;

test("signs and verifies with CryptoKeys like Node.js", async () => {
  for (const [key, algorithm, operation] of algorithms) {
    const open = (subtle, kind) => subtle.importKey(kind === "sign" ? "pkcs8" : "spki", dataOf(key, kind === "sign" ? "pkcs8" : "spki"), algorithm, true, [kind]);
    for (const signer of [native, ours]) {
      const signature = await signer.subtle.sign(operation, await open(signer.subtle, "sign"), message);
      const verify = (bytes, data = message, as = operation) => web(async subtle => subtle.verify(as, await open(subtle, "verify"), bytes, data));
      assert.equal(await verify(signature), true);
      assert.equal(await verify(signature, Buffer.from("other")), false);
      assert.equal(await verify(signature.slice(1)), false);
      assert.equal(await verify(new ArrayBuffer(signature.byteLength)), false);
      if (operation.saltLength) assert.equal(await verify(signature, message, {...operation, saltLength: 19}), false);
    }
    await web(async subtle => subtle.sign(operation, await open(subtle, "verify"), message), "sign with a public key");
    await web(async subtle => subtle.verify(operation, await open(subtle, "sign"), message, message), "verify with a private key");
    for (const wrong of ["Ed25519", {name: "ECDSA", hash: "SHA-256"}, {name: "RSA-PSS", saltLength: 1000}, {name: "RSA-PSS"}, "other"]) await web(async subtle => (await subtle.sign(wrong, await open(subtle, "sign"), message)).byteLength, JSON.stringify(wrong));
    for (const wrong of ["text", undefined, 1]) await web(async subtle => subtle.sign(operation, await open(subtle, "sign"), wrong), `${wrong}`);
  }
  await web(async subtle => subtle.sign("HMAC", await subtle.importKey("raw", message, {name: "HMAC", hash: "SHA-256"}, true, ["sign"]), message), "HMAC of the runtime");
  const [key, algorithm] = algorithms[2];
  const open = subtle => subtle.importKey("spki", dataOf(key, "spki"), algorithm, true, ["verify"]);
  await web(async (subtle, crypto) => crypto.verify("sha256", message, await open(subtle), native.sign("sha256", message, key.private)), "CryptoKey in crypto.verify");
  await web(async (subtle, crypto) => crypto.KeyObject.from(await open(subtle)), "KeyObject of a CryptoKey");
  await web(async (subtle, crypto) => crypto.KeyObject.from({}), "KeyObject of nothing");
  await web(async (subtle, crypto) => crypto.createPublicKey(key.public).toCryptoKey(algorithm, true, ["verify"]), "CryptoKey of a KeyObject");
  await web(async subtle => new (await open(subtle)).constructor(), "CryptoKey without an import");
});

test("names what it does not support", async () => {
  const unsupported = (call, what) => assert.throws(call, error => error instanceof Error && error.message.startsWith("The AWS Emulator's Lambda runtime does not support ") && error.message.includes(what), what);
  const locked = {cipher: "aes-256-cbc", passphrase: "x"};
  for (const type of ["pkcs8", "pkcs1"]) unsupported(() => ours.createPrivateKey({key: rsa.privateKey.export({type, format: "pem", ...locked}), passphrase: "x"}), "encrypted private keys");
  unsupported(() => ours.createPrivateKey({key: rsa.privateKey.export({type: "pkcs8", format: "der", ...locked}), format: "der", type: "pkcs8", passphrase: "x"}), "encrypted private keys");
  unsupported(() => ours.createPrivateKey(rsa.private).export({type: "pkcs8", format: "pem", ...locked}), "encrypted private keys");
  const strange = pair("ec", {namedCurve: "secp256k1"}), agreement = pair("x25519"), pss = native.generateKeyPairSync("rsa-pss", {modulusLength: 1024}).publicKey.export({type: "spki", format: "pem"});
  for (const [key, what] of [[strange.public, "elliptic curve 1.3.132.0.10"], [strange.private, "elliptic curve 1.3.132.0.10"], [{key: strange.jwk, format: "jwk"}, "elliptic curve secp256k1"], [agreement.public, "X25519"], [{key: agreement.jwk, format: "jwk"}, "X25519"], [pss, "RSA-PSS"],
    [{key: rsa.jwk.n, format: "raw-public"}, "raw-public"], [{key: {...rsa.secret, oth: []}, format: "jwk"}, "more than two primes"]]) unsupported(() => ours.createPublicKey(key), what);
  for (const [name, what] of [["generateKeyPairSync", "key generation"], ["generateKey", "key generation"], ["createECDH", "key agreement"], ["diffieHellman", "key agreement"], ["publicEncrypt", "public key encryption"], ["privateDecrypt", "public key encryption"], ["scryptSync", "scrypt"]]) unsupported(() => ours[name](), what);
  unsupported(() => ours.sign("sha3-256", message, rsa.private), "sha3-256");
  unsupported(() => ours.sign("sha256", message, {key: rsa.private, padding: 5}), "RSA_X931_PADDING");
  unsupported(() => ours.verify("sha256", message, {key: rsa.public, padding: 5}, zero), "RSA_X931_PADDING");
  unsupported(() => ours.sign(null, message, {key: edwards.private, context: message}), "context");
  const certificate = new ours.X509Certificate(certify(curves["P-256"]));
  for (const name of ["infoAccess", "keyUsage"]) unsupported(() => certificate[name], name);
  for (const name of ["checkHost", "checkIssued", "checkPrivateKey", "toLegacyObject"]) unsupported(() => certificate[name](), name);
  for (const algorithm of ["Ed25519", {name: "RSA-PSS"}]) await assert.rejects(ours.subtle.generateKey(algorithm, true, ["sign"]), {name: "NotSupportedError", message: /key generation/});
});

// The layer in a runtime whose crypto has only what the runtime of the emulator has.
const folder = mkdtempSync(join(tmpdir(), "node-crypto-"));
after(() => rmSync(folder, {recursive: true}));
copyFileSync(source("node_compat.cjs"), join(folder, "tenka-compat.cjs"));
copyFileSync(source("node_crypto.cjs"), join(folder, "tenka-crypto.cjs"));
writeFileSync(join(folder, "strip.cjs"), `
const crypto = require("node:crypto");
const Module = require("node:module");
const kept = ["webcrypto", "subtle", "createHash", "createHmac", "createCipheriv", "createDecipheriv", "hkdf", "hkdfSync", "randomBytes", "randomUUID", "timingSafeEqual"];
delete globalThis.CryptoKey;
if (process.env.STAND_IN) {
  const bare = {crypto: {constants: {}}, util: {...require("node:util"), types: {}}};
  for (const name of kept) bare.crypto[name] = crypto[name];
  const load = Module._load;
  Module._load = function (name, ...rest) { return bare[name.replace("node:", "")] ?? load.call(this, name, ...rest); };
  delete Module.syncBuiltinESMExports; // The emulator has none. In Node.js it reads all names.
} else {
  // An ES module takes its names from the module itself, whose constants are fixed.
  for (const name of Object.getOwnPropertyNames(crypto)) if (name !== "constants" && !kept.includes(name)) delete crypto[name];
}
`);
const run = (name, text, env = {}) => {
  writeFileSync(join(folder, name), text);
  return JSON.parse(execFileSync(process.execPath, ["--require", join(folder, "strip.cjs"), "--require", join(folder, "tenka-compat.cjs"), join(folder, name)], {encoding: "utf8", env: {...process.env, NODE_OPTIONS: "", ...env}}));
};
const token = {key: rsa.jwk, signature: native.sign("sha256", message, rsa.private).toString("base64url")};

test("loads the keys when a function uses them", () => {
  const result = run("late.cjs", `
const crypto = require("node:crypto");
const {types} = require("node:util");
const loaded = () => Object.keys(require.cache).some(name => name.endsWith("tenka-crypto.cjs"));
const steps = [loaded()];
crypto.createHmac("sha256", "secret").update("x").digest();
crypto.createHash("sha256").update("x").digest();
steps.push(loaded(), "createVerify" in crypto, Object.keys(crypto).includes("createVerify"), loaded());
const key = crypto.createPublicKey({key: ${JSON.stringify(token.key)}, format: "jwk"});
const verify = text => crypto.createVerify("RSA-SHA256").update(text).verify(key, ${JSON.stringify(token.signature)}, "base64url");
const secret = crypto.createSecretKey(Buffer.from("secret"));
const refused = call => { try { call(); } catch (error) { return error.code ?? error.message; } };
const values = {
  steps, now: loaded(), right: verify("header.payload"), wrong: verify("header.Payload"), names: Object.keys(require("./tenka-crypto.cjs").additions).filter(name => typeof crypto[name] !== "function"),
  hmac: crypto.createHmac("sha256", secret).update("x").digest("hex") === crypto.createHmac("sha256", "secret").update("x").digest("hex"), confused: refused(() => crypto.createHmac("sha256", key)),
  derived: Buffer.from(crypto.hkdfSync("sha256", secret, "a", "b", 8)).equals(Buffer.from(crypto.hkdfSync("sha256", "secret", "a", "b", 8))), types: [types.isKeyObject(key), types.isKeyObject({}), types.isCryptoKey(key)],
  constants: [crypto.constants.RSA_PKCS1_PSS_PADDING, crypto.constants.RSA_PSS_SALTLEN_DIGEST, crypto.constants.RSA_PSS_SALTLEN_AUTO], scrypt: refused(() => crypto.scryptSync("a", "b", 1)),
  same: crypto.createVerify === crypto.createVerify, own: (crypto.sign = 1, crypto.sign),
};
(async () => {
  const imported = await crypto.subtle.importKey("jwk", ${JSON.stringify(token.key)}, {name: "RSASSA-PKCS1-v1_5", hash: "SHA-256"}, true, ["verify"]);
  values.web = [imported instanceof CryptoKey, await crypto.subtle.verify("RSASSA-PKCS1-v1_5", imported, Buffer.from(${JSON.stringify(token.signature)}, "base64url"), Buffer.from("header.payload"))];
  const hmac = await crypto.subtle.importKey("raw", Buffer.from("secret"), {name: "HMAC", hash: "SHA-256"}, true, ["sign"]);
  values.web.push(Buffer.from(await crypto.subtle.sign("HMAC", hmac, Buffer.from("x"))).toString("hex") === crypto.createHmac("sha256", "secret").update("x").digest("hex"));
  console.log(JSON.stringify(values));
})();
`, {STAND_IN: "1"});
  assert.deepEqual(result, {
    steps: [false, false, true, true, false], now: true, right: true, wrong: false, names: [], hmac: true, confused: "ERR_CRYPTO_INVALID_KEY_OBJECT_TYPE", derived: true, types: [true, false, false],
    constants: [6, -1, -2], scrypt: "The AWS Emulator's Lambda runtime does not support scrypt (crypto.scryptSync)", same: true, own: 1, web: [true, true, true],
  });
});

test("gives an ES module the keys by name", () => {
  const result = run("named.mjs", `
import {createPublicKey, createVerify, KeyObject} from "node:crypto";
const key = createPublicKey({key: ${JSON.stringify(token.key)}, format: "jwk"});
console.log(JSON.stringify([key instanceof KeyObject, createVerify("RSA-SHA256").update("header.payload").verify(key, ${JSON.stringify(token.signature)}, "base64url")]));
`);
  assert.deepEqual(result, [true, true]);
});
