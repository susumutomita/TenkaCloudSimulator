//! What the versions of keys do with data. The secret of an AES key or of a MAC
//! is its bytes, and a private key is in PKCS #8.
use super::store::{find_version, key, name, no_version, version_name};
use super::*;
use crate::front::{Fault, precondition, wrong};
use crate::message::{Fields, Kind};
use openssl::{
    ec::{EcGroup, EcKey},
    error::ErrorStack,
    hash::{MessageDigest, hash},
    md::{Md, MdRef},
    nid::Nid,
    pkey::{Id, PKey, Private},
    pkey_ctx::PkeyCtx,
    rsa::{Padding, Rsa},
    sign::{RsaPssSaltlen, Signer},
    symm::{Cipher, decrypt_aead, encrypt_aead},
};

/// The most bytes of a plaintext, of additional data or of data to sign.
const MAX_DATA: usize = 64 << 10;
/// Of AES-GCM.
const NONCE: usize = 12;
const TAG: usize = 16;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(super) enum Hash {
    None,
    Sha1,
    Sha224,
    Sha256,
    Sha384,
    Sha512,
}

impl Hash {
    fn digest(self) -> Option<(MessageDigest, &'static MdRef, &'static str)> {
        Some(match self {
            Self::None => return None,
            Self::Sha1 => (MessageDigest::sha1(), Md::sha1(), "SHA-1"),
            Self::Sha224 => (MessageDigest::sha224(), Md::sha224(), "SHA-224"),
            Self::Sha256 => (MessageDigest::sha256(), Md::sha256(), "SHA-256"),
            Self::Sha384 => (MessageDigest::sha384(), Md::sha384(), "SHA-384"),
            Self::Sha512 => (MessageDigest::sha512(), Md::sha512(), "SHA-512"),
        })
    }
}

/// An algorithm that the simulator has. The hash is that of the digest, of OAEP
/// or of the MAC. The bits are those of an RSA modulus, a curve or a secret.
pub(super) struct Algorithm {
    pub purpose: &'static str,
    bits: usize,
    hash: Hash,
}

impl Algorithm {
    pub fn is_rsa(&self) -> bool {
        self.bits >= 2048 // more than any secret has
    }
}

const ENCRYPTING: &str = "ENCRYPT_DECRYPT";
const RAW: &str = "RAW_ENCRYPT_DECRYPT";
const SIGNING: &str = "ASYMMETRIC_SIGN";
const OPENING: &str = "ASYMMETRIC_DECRYPT";
const MAC: &str = "MAC";

/// https://docs.cloud.google.com/kms/docs/algorithms and, for the numbers, the
/// enum of the published protocol buffers. The secret of a MAC is as long as
/// its digest.
macro_rules! algorithms {
    ($(($id:literal, $number:literal, $purpose:ident, $bits:literal, $hash:ident)),* $(,)?) => {
        pub(super) const NUMBERS: [(&str, u32); [$($number),*].len()] = [$(($id, $number)),*];
        pub(super) fn algorithm(id: &str) -> Option<&'static Algorithm> {
            Some(match id {
                $($id => &Algorithm { purpose: $purpose, bits: $bits, hash: Hash::$hash },)*
                _ => return None,
            })
        }
    };
}
algorithms![
    ("GOOGLE_SYMMETRIC_ENCRYPTION", 1, ENCRYPTING, 256, None),
    ("AES_128_GCM", 41, RAW, 128, None),
    ("AES_256_GCM", 19, RAW, 256, None),
    ("RSA_SIGN_PSS_2048_SHA256", 2, SIGNING, 2048, Sha256),
    ("RSA_SIGN_PSS_3072_SHA256", 3, SIGNING, 3072, Sha256),
    ("RSA_SIGN_PSS_4096_SHA256", 4, SIGNING, 4096, Sha256),
    ("RSA_SIGN_PSS_4096_SHA512", 15, SIGNING, 4096, Sha512),
    ("RSA_SIGN_PKCS1_2048_SHA256", 5, SIGNING, 2048, Sha256),
    ("RSA_SIGN_PKCS1_3072_SHA256", 6, SIGNING, 3072, Sha256),
    ("RSA_SIGN_PKCS1_4096_SHA256", 7, SIGNING, 4096, Sha256),
    ("RSA_SIGN_PKCS1_4096_SHA512", 16, SIGNING, 4096, Sha512),
    ("RSA_SIGN_RAW_PKCS1_2048", 28, SIGNING, 2048, None),
    ("RSA_SIGN_RAW_PKCS1_3072", 29, SIGNING, 3072, None),
    ("RSA_SIGN_RAW_PKCS1_4096", 30, SIGNING, 4096, None),
    ("RSA_DECRYPT_OAEP_2048_SHA256", 8, OPENING, 2048, Sha256),
    ("RSA_DECRYPT_OAEP_3072_SHA256", 9, OPENING, 3072, Sha256),
    ("RSA_DECRYPT_OAEP_4096_SHA256", 10, OPENING, 4096, Sha256),
    ("RSA_DECRYPT_OAEP_4096_SHA512", 17, OPENING, 4096, Sha512),
    ("RSA_DECRYPT_OAEP_2048_SHA1", 37, OPENING, 2048, Sha1),
    ("RSA_DECRYPT_OAEP_3072_SHA1", 38, OPENING, 3072, Sha1),
    ("RSA_DECRYPT_OAEP_4096_SHA1", 39, OPENING, 4096, Sha1),
    ("EC_SIGN_P256_SHA256", 12, SIGNING, 256, Sha256),
    ("EC_SIGN_P384_SHA384", 13, SIGNING, 384, Sha384),
    ("EC_SIGN_ED25519", 40, SIGNING, 256, None),
    ("HMAC_SHA256", 32, MAC, 256, Sha256),
    ("HMAC_SHA1", 33, MAC, 160, Sha1),
    ("HMAC_SHA384", 34, MAC, 384, Sha384),
    ("HMAC_SHA512", 35, MAC, 512, Sha512),
    ("HMAC_SHA224", 36, MAC, 224, Sha224),
];

/// What the library could not do. The caller sees no detail.
fn broken(error: ErrorStack) -> Fault {
    Fault::Internal(error.to_string())
}

/// Makes the material of a new version.
pub(super) fn generate(id: &str, host: &dyn Host) -> Result<Vec<u8>> {
    let a = algorithm(id).ok_or("the algorithm of a stored key")?;
    if matches!(a.purpose, ENCRYPTING | RAW | MAC) {
        let mut secret = vec![0; a.bits / 8];
        host.random(&mut secret)?;
        return Ok(secret);
    }
    private_key(a)
        .and_then(|key| key.private_key_to_pkcs8())
        .map_err(broken)
}

fn private_key(a: &Algorithm) -> std::result::Result<PKey<Private>, ErrorStack> {
    if a.is_rsa() {
        return PKey::from_rsa(Rsa::generate(a.bits as u32)?);
    }
    let curve = match a.hash {
        Hash::None => return PKey::generate_ed25519(),
        Hash::Sha384 => Nid::SECP384R1,
        _ => Nid::X9_62_PRIME256V1,
    };
    PKey::from_ec_key(EcKey::generate(EcGroup::from_curve_name(curve)?.as_ref())?)
}

/// An enabled version with its material.
struct Used {
    algorithm: &'static Algorithm,
    /// Of the algorithm.
    id: String,
    name: String,
    number: i64,
    is_primary: bool,
    secret: Vec<u8>,
}

impl Used {
    fn private(&self) -> Result<PKey<Private>> {
        PKey::private_key_from_pkcs8(&self.secret).map_err(broken)
    }
}

/// The version with this number, or the primary one of the key, for a method
/// that keys of these purposes have. absent is the refusal of a number that the
/// key does not have.
fn usable(
    c: &Call<'_>,
    number: Option<&str>,
    purposes: &[&str],
    absent: impl FnOnce(&str) -> Fault,
) -> Result<Used> {
    let ids = &c.call.ids;
    c.transact(|m| {
        let tx = m.transaction();
        let of = key(tx, ids)?;
        if !purposes.contains(&of.purpose()) {
            return Err(precondition(format!(
                "The key has the purpose {}. This method requires {}.",
                of.purpose(),
                purposes.join(" or ")
            )));
        }
        let primary = of.primary.to_string();
        if number.is_none() && of.primary == 0 {
            return Err(precondition(format!(
                "{} has no primary version.",
                name(&ids[..3])
            )));
        }
        let number = number.unwrap_or(&primary);
        let (key, version) = find_version(tx, ids, number)?;
        let version = version.ok_or_else(|| absent(number))?;
        let name = version_name(ids, number);
        if version.state != "ENABLED" {
            return Err(precondition(format!(
                "{name} is not enabled, current state is: {}.",
                version.state
            )));
        }
        Ok(Used {
            algorithm: algorithm(&version.algorithm).ok_or("the algorithm of a stored version")?,
            id: version.algorithm,
            name,
            number: version.number,
            is_primary: version.number == key.primary,
            secret: m.get(Table::Kms, version.seq)?,
        })
    })
}

/// The version that the path names, or the primary one of a key.
fn used(c: &Call<'_>, purposes: &[&str]) -> Result<Used> {
    let number = c.call.ids.get(3).map(String::as_str);
    usable(c, number, purposes, |number| {
        no_version(&c.call.ids, number)
    })
}

/// Data of a request: its name in the reply and in a refusal, its bytes and the
/// checksum that came with it.
type Part<'a> = (&'a str, &'a str, &'a [u8], Option<&'a Value>);

/// Refuses data that is too long or does not have its checksum. It begins the
/// reply, which says of which data the caller sent a checksum.
fn verify(most: usize, parts: &[Part<'_>]) -> Result<Map<String, Value>> {
    let mut reply = Map::new();
    reply.insert("protectionLevel".into(), keys::SOFTWARE.into());
    for (member, field, data, sum) in parts {
        if data.len() > most {
            return Err(wrong(format!(
                "The field {field} is larger than {most} bytes."
            )));
        }
        if !is_sum(*sum, data) {
            return Err(wrong(format!(
                "The checksum in field {field}_crc32c did not match the data in field {field}."
            )));
        }
        reply.insert(format!("verified{member}Crc32c"), sum.is_some().into());
    }
    Ok(reply)
}

/// Adds bytes to the reply, with their checksum beside them.
fn put(reply: &mut Map<String, Value>, member: &str, data: &[u8]) {
    reply.insert(member.into(), padded(data).into());
    let sum = message::crc32c(data).to_string();
    reply.insert(format!("{member}Crc32c"), sum.into());
}

/// The additional data of a request as a part of it.
fn beside<'a>(given: &'a Map<String, Value>, data: &'a [u8]) -> Part<'a> {
    (
        "AdditionalAuthenticatedData",
        "additional_authenticated_data",
        data,
        given.get("additionalAuthenticatedDataCrc32c"),
    )
}

fn seal(
    used: &Used,
    host: &dyn Host,
    data: &[u8],
    additional: &[u8],
) -> Result<([u8; NONCE], Vec<u8>)> {
    let (mut nonce, mut tag) = ([0; NONCE], [0; TAG]);
    host.random(&mut nonce)?;
    let cipher = gcm(&used.secret);
    let mut sealed = encrypt_aead(
        cipher,
        &used.secret,
        Some(&nonce),
        additional,
        data,
        &mut tag,
    )
    .map_err(broken)?;
    sealed.extend(tag);
    Ok((nonce, sealed))
}

fn open(used: &Used, nonce: &[u8], sealed: &[u8], additional: &[u8]) -> Result<Vec<u8>> {
    let bad = || wrong("Decryption failed: the ciphertext is invalid.");
    let (data, tag) = sealed.split_last_chunk::<TAG>().ok_or_else(bad)?;
    let cipher = gcm(&used.secret);
    decrypt_aead(cipher, &used.secret, Some(nonce), additional, data, tag).map_err(|_| bad())
}

fn gcm(secret: &[u8]) -> Cipher {
    if secret.len() == 16 {
        Cipher::aes_128_gcm()
    } else {
        Cipher::aes_256_gcm()
    }
}

/// Begins a ciphertext of Encrypt. The format is that of this simulator: Cloud
/// KMS documents none, and neither reads the other's. A tag of the key and the
/// number of the version follow, then the nonce and the data.
const MARK: &[u8] = b"TCSIMGKMS1";
const HEAD: usize = MARK.len() + 8 + 4;

fn head(key: &str) -> Result<Vec<u8>> {
    let tag = hash(MessageDigest::sha256(), key.as_bytes()).map_err(broken)?;
    Ok([MARK, &tag[..8]].concat())
}

/// The additional data that ties a ciphertext to its version too.
fn bound(name: &str, additional: &[u8]) -> Vec<u8> {
    [name.as_bytes(), &[0], additional].concat()
}

const ENCRYPT: Fields = &[
    ("plaintext", Kind::Bytes),
    ("plaintextCrc32c", Kind::Int64),
    ("additionalAuthenticatedData", Kind::Bytes),
    ("additionalAuthenticatedDataCrc32c", Kind::Int64),
];

/// A request with data to encrypt, and the begun reply.
struct Plain {
    data: Vec<u8>,
    additional: Vec<u8>,
    reply: Map<String, Value>,
}

fn to_encrypt(c: &Call<'_>, request: &str, why: &str) -> Result<Plain> {
    let given = c.decode(request, why, ENCRYPT)?;
    let data = bytes(&given, "plaintext");
    let additional = bytes(&given, "additionalAuthenticatedData");
    let sum = given.get("plaintextCrc32c");
    let parts = [
        ("Plaintext", "plaintext", &data[..], sum),
        beside(&given, &additional),
    ];
    let reply = verify(MAX_DATA, &parts)?;
    Ok(Plain {
        data,
        additional,
        reply,
    })
}

pub(super) fn encrypt(c: &Call<'_>) -> Result<Value> {
    let Plain {
        data,
        additional,
        mut reply,
    } = to_encrypt(c, "EncryptRequest", NO_MEMBER)?;
    let used = used(c, &[ENCRYPTING])?;
    let (nonce, sealed) = seal(&used, c.host, &data, &bound(&used.name, &additional))?;
    let number = (used.number as u32).to_be_bytes();
    let text = [
        &head(&name(&c.call.ids[..3]))?[..],
        &number,
        &nonce,
        &sealed,
    ]
    .concat();
    reply.insert("name".into(), used.name.into());
    put(&mut reply, "ciphertext", &text);
    Ok(reply.into())
}

pub(super) fn decrypt(c: &Call<'_>) -> Result<Value> {
    const DECRYPT: Fields = &[
        ("ciphertext", Kind::Bytes),
        ("ciphertextCrc32c", Kind::Int64),
        ("additionalAuthenticatedData", Kind::Bytes),
        ("additionalAuthenticatedDataCrc32c", Kind::Int64),
    ];
    let given = c.decode("DecryptRequest", NO_MEMBER, DECRYPT)?;
    let text = bytes(&given, "ciphertext");
    let additional = bytes(&given, "additionalAuthenticatedData");
    verify(
        HEAD + NONCE + MAX_DATA + TAG,
        &[
            (
                "Ciphertext",
                "ciphertext",
                &text,
                given.get("ciphertextCrc32c"),
            ),
            beside(&given, &additional),
        ],
    )?;
    let mut number = 0; // which no key has
    if text.len() >= HEAD + NONCE + TAG
        && let Some(rest) = text.strip_prefix(&head(&name(&c.call.ids))?[..])
        && let Some(first) = rest.first_chunk()
    {
        number = u32::from_be_bytes(*first);
    }
    let used = usable(c, Some(&number.to_string()), &[ENCRYPTING], |_| {
        wrong("Decryption failed: verify that 'name' refers to the correct CryptoKey.")
    })?;
    let (nonce, sealed) = text[HEAD..].split_at(NONCE);
    let data = open(&used, nonce, sealed, &bound(&used.name, &additional))?;
    let mut reply = Map::new();
    put(&mut reply, "plaintext", &data);
    reply.insert("usedPrimary".into(), used.is_primary.into());
    reply.insert("protectionLevel".into(), keys::SOFTWARE.into());
    Ok(reply.into())
}

pub(super) fn raw_encrypt(c: &Call<'_>) -> Result<Value> {
    let why = "The simulator makes the initialization vector: AES-GCM is not safe with one that a caller repeats.";
    let Plain {
        data,
        additional,
        mut reply,
    } = to_encrypt(c, "RawEncryptRequest", why)?;
    let used = used(c, &[RAW])?;
    let (nonce, sealed) = seal(&used, c.host, &data, &additional)?;
    reply.insert("name".into(), used.name.into());
    put(&mut reply, "ciphertext", &sealed);
    reply.insert("tagLength".into(), TAG.into());
    put(&mut reply, "initializationVector", &nonce);
    reply.insert("verifiedInitializationVectorCrc32c".into(), false.into());
    Ok(reply.into())
}

pub(super) fn raw_decrypt(c: &Call<'_>) -> Result<Value> {
    const DECRYPT: Fields = &[
        ("ciphertext", Kind::Bytes),
        ("ciphertextCrc32c", Kind::Int64),
        ("additionalAuthenticatedData", Kind::Bytes),
        ("additionalAuthenticatedDataCrc32c", Kind::Int64),
        ("initializationVector", Kind::Bytes),
        ("initializationVectorCrc32c", Kind::Int64),
        ("tagLength", Kind::Int64),
    ];
    let given = c.decode("RawDecryptRequest", NO_MEMBER, DECRYPT)?;
    let text = bytes(&given, "ciphertext");
    let additional = bytes(&given, "additionalAuthenticatedData");
    let nonce = bytes(&given, "initializationVector");
    let mut reply = verify(
        MAX_DATA + TAG,
        &[
            (
                "Ciphertext",
                "ciphertext",
                &text,
                given.get("ciphertextCrc32c"),
            ),
            beside(&given, &additional),
            (
                "InitializationVector",
                "initialization_vector",
                &nonce,
                given.get("initializationVectorCrc32c"),
            ),
        ],
    )?;
    let tag = given.get("tagLength").and_then(Value::as_i64).unwrap_or(0);
    if nonce.len() != NONCE || tag != 0 && tag != TAG as i64 {
        return Err(wrong(format!(
            "An initialization vector has {NONCE} bytes and the tag {TAG}."
        )));
    }
    let data = open(&used(c, &[RAW])?, &nonce, &text, &additional)?;
    put(&mut reply, "plaintext", &data);
    Ok(reply.into())
}

pub(super) fn public_key(c: &Call<'_>) -> Result<Value> {
    let format = match c.query("publicKeyFormat") {
        "" | "0" | "PUBLIC_KEY_FORMAT_UNSPECIFIED" => "",
        "1" | "PEM" => "PEM",
        "2" | "DER" => "DER",
        _ => {
            return Err(wrong(
                "publicKeyFormat must be PEM or DER for the algorithms of the simulator.",
            ));
        }
    };
    let used = used(c, &[SIGNING, OPENING])?;
    let private = used.private()?;
    let data = match format {
        "DER" => private.public_key_to_der(),
        _ => private.public_key_to_pem(),
    }
    .map_err(broken)?;
    let mut reply = Map::new();
    reply.insert("name".into(), used.name.into());
    reply.insert("algorithm".into(), used.id.into());
    reply.insert("protectionLevel".into(), keys::SOFTWARE.into());
    let sum = message::crc32c(&data).to_string();
    if format.is_empty() {
        let pem = String::from_utf8(data).map_err(|e| e.to_string())?;
        reply.insert("pem".into(), pem.into());
        reply.insert("pemCrc32c".into(), sum.into());
    } else {
        let key = json!({"data": padded(&data), "crc32cChecksum": sum});
        reply.insert("publicKeyFormat".into(), format.into());
        reply.insert("publicKey".into(), key);
    }
    Ok(reply.into())
}

pub(super) fn sign(c: &Call<'_>) -> Result<Value> {
    const SIGN: Fields = &[
        ("data", Kind::Bytes),
        ("dataCrc32c", Kind::Int64),
        ("digestCrc32c", Kind::Int64),
        (
            "digest",
            Kind::Object(&[
                ("sha256", Kind::Bytes),
                ("sha384", Kind::Bytes),
                ("sha512", Kind::Bytes),
            ]),
        ),
    ];
    let given = c.decode("AsymmetricSignRequest", NO_MEMBER, SIGN)?;
    let data = bytes(&given, "data");
    let none = Map::new();
    let digests = given.get("digest").and_then(Value::as_object);
    let of = |member: &str| bytes(digests.unwrap_or(&none), member);
    let digests = [
        (Hash::Sha256, of("sha256")),
        (Hash::Sha384, of("sha384")),
        (Hash::Sha512, of("sha512")),
    ];
    // Only one of them can be the digest.
    let digest: Vec<u8> = digests.iter().flat_map(|(_, d)| d.clone()).collect();
    if digest.is_empty() != given.contains_key("data") {
        return Err(wrong("Exactly one of data and digest is required."));
    }
    let mut reply = verify(
        MAX_DATA,
        &[
            ("Data", "data", &data, given.get("dataCrc32c")),
            ("Digest", "digest", &digest, given.get("digestCrc32c")),
        ],
    )?;
    let used = used(c, &[SIGNING])?;
    let (id, most) = (&used.id, used.algorithm.bits / 8 - 11);
    let input = match used.algorithm.hash.digest() {
        None if !digest.is_empty() => {
            return Err(wrong(format!(
                "The algorithm {id} signs data, not a digest."
            )));
        }
        None if used.algorithm.is_rsa() && data.len() > most => {
            return Err(wrong(format!(
                "The algorithm {id} signs at most {most} bytes."
            )));
        }
        None => data,
        Some((kind, _, called)) if !digest.is_empty() => {
            let fits = digests
                .iter()
                .any(|(h, d)| *h == used.algorithm.hash && *d == digest);
            if !fits || digest.len() != kind.size() {
                return Err(wrong(format!(
                    "The algorithm {id} signs a digest of {called} with {} bytes.",
                    kind.size()
                )));
            }
            digest
        }
        Some((kind, ..)) => hash(kind, &data).map_err(broken)?.to_vec(),
    };
    let signature = signature(&used, &input).map_err(broken)?;
    reply.insert("name".into(), used.name.into());
    put(&mut reply, "signature", &signature);
    Ok(reply.into())
}

/// Signs a digest, or data with an algorithm without a hash.
fn signature(used: &Used, input: &[u8]) -> std::result::Result<Vec<u8>, ErrorStack> {
    let private = PKey::private_key_from_pkcs8(&used.secret)?;
    if private.id() == Id::ED25519 {
        return Signer::new_without_digest(&private)?.sign_oneshot_to_vec(input);
    }
    let mut context = PkeyCtx::new(&private)?;
    context.sign_init()?;
    if used.algorithm.is_rsa() {
        let is_pss = used.id.starts_with("RSA_SIGN_PSS");
        context.set_rsa_padding(if is_pss {
            Padding::PKCS1_PSS
        } else {
            Padding::PKCS1
        })?;
        if let Some((_, md, _)) = used.algorithm.hash.digest() {
            context.set_signature_md(md)?;
        }
        if is_pss {
            context.set_rsa_pss_saltlen(RsaPssSaltlen::DIGEST_LENGTH)?;
        }
    }
    let mut out = Vec::new();
    context.sign_to_vec(input, &mut out)?;
    Ok(out)
}

pub(super) fn asymmetric_decrypt(c: &Call<'_>) -> Result<Value> {
    let fields: Fields = &[
        ("ciphertext", Kind::Bytes),
        ("ciphertextCrc32c", Kind::Int64),
    ];
    let given = c.decode("AsymmetricDecryptRequest", NO_MEMBER, fields)?;
    let text = bytes(&given, "ciphertext");
    let sum = given.get("ciphertextCrc32c");
    let mut reply = verify(MAX_DATA, &[("Ciphertext", "ciphertext", &text, sum)])?;
    let used = used(c, &[OPENING])?;
    let data = opened(&used, &text)
        .ok()
        .flatten()
        .ok_or_else(|| wrong("Decryption failed: the ciphertext is invalid."))?;
    put(&mut reply, "plaintext", &data);
    Ok(reply.into())
}

fn opened(used: &Used, text: &[u8]) -> std::result::Result<Option<Vec<u8>>, ErrorStack> {
    let private = PKey::private_key_from_pkcs8(&used.secret)?;
    let Some((_, md, _)) = used.algorithm.hash.digest() else {
        return Ok(None);
    };
    // Zeros in front of the number may be missing.
    let Some(short) = private.size().checked_sub(text.len()) else {
        return Ok(None);
    };
    let text = [&vec![0; short], text].concat();
    let mut context = PkeyCtx::new(&private)?;
    context.decrypt_init()?;
    context.set_rsa_padding(Padding::PKCS1_OAEP)?;
    context.set_rsa_oaep_md(md)?;
    context.set_rsa_mgf1_md(md)?;
    let mut out = Vec::new();
    context.decrypt_to_vec(&text, &mut out)?;
    Ok(Some(out))
}

fn tag(used: &Used, data: &[u8]) -> Result<Vec<u8>> {
    let (kind, ..) = used.algorithm.hash.digest().ok_or("the hash of a MAC")?;
    PKey::hmac(&used.secret)
        .and_then(|key| Signer::new(kind, &key)?.sign_oneshot_to_vec(data))
        .map_err(broken)
}

pub(super) fn mac_sign(c: &Call<'_>) -> Result<Value> {
    let fields: Fields = &[("data", Kind::Bytes), ("dataCrc32c", Kind::Int64)];
    let given = c.decode("MacSignRequest", NO_MEMBER, fields)?;
    let data = bytes(&given, "data");
    let mut reply = verify(
        MAX_DATA,
        &[("Data", "data", &data, given.get("dataCrc32c"))],
    )?;
    let used = used(c, &[MAC])?;
    put(&mut reply, "mac", &tag(&used, &data)?);
    reply.insert("name".into(), used.name.into());
    Ok(reply.into())
}

pub(super) fn mac_verify(c: &Call<'_>) -> Result<Value> {
    let fields: Fields = &[
        ("data", Kind::Bytes),
        ("dataCrc32c", Kind::Int64),
        ("mac", Kind::Bytes),
        ("macCrc32c", Kind::Int64),
    ];
    let given = c.decode("MacVerifyRequest", NO_MEMBER, fields)?;
    let (data, mac) = (bytes(&given, "data"), bytes(&given, "mac"));
    let mut reply = verify(
        MAX_DATA,
        &[
            ("Data", "data", &data, given.get("dataCrc32c")),
            ("Mac", "mac", &mac, given.get("macCrc32c")),
        ],
    )?;
    let used = used(c, &[MAC])?;
    let tag = tag(&used, &data)?;
    let same = tag.len() == mac.len() && openssl::memcmp::eq(&tag, &mac);
    reply.insert("name".into(), used.name.into());
    reply.insert("success".into(), same.into());
    reply.insert("verifiedSuccessIntegrity".into(), same.into());
    Ok(reply.into())
}

#[cfg(test)]
mod tests {
    use super::*;
    use openssl::sign::Verifier;

    /// Another reading of each algorithm agrees with what the secret made. One
    /// key of 2048 bits serves all of RSA, because a larger one takes seconds.
    #[test]
    fn every_private_key_algorithm_agrees_with_its_public_key() {
        let rsa = private_key(algorithm("RSA_SIGN_PKCS1_2048_SHA256").unwrap()).unwrap();
        let data = b"card 4242";
        for (id, _) in NUMBERS {
            let algorithm = algorithm(id).unwrap();
            if ![SIGNING, OPENING].contains(&algorithm.purpose) {
                continue;
            }
            let key = if algorithm.is_rsa() {
                rsa.clone()
            } else {
                private_key(algorithm).unwrap()
            };
            let used = Used {
                algorithm,
                id: id.into(),
                name: String::new(),
                number: 1,
                is_primary: true,
                secret: key.private_key_to_pkcs8().unwrap(),
            };
            let public = PKey::public_key_from_der(&key.public_key_to_der().unwrap()).unwrap();
            let kind = algorithm.hash.digest();
            if algorithm.purpose == OPENING {
                let (_, md, _) = kind.unwrap();
                let mut context = PkeyCtx::new(&public).unwrap();
                context.encrypt_init().unwrap();
                context.set_rsa_padding(Padding::PKCS1_OAEP).unwrap();
                context.set_rsa_oaep_md(md).unwrap();
                context.set_rsa_mgf1_md(md).unwrap();
                let mut sealed = Vec::new();
                context.encrypt_to_vec(data, &mut sealed).unwrap();
                assert_eq!(opened(&used, &sealed).unwrap().unwrap(), data, "{id}");
                continue;
            }
            let Some((kind, ..)) = kind else {
                let signed = signature(&used, data).unwrap();
                let right = if algorithm.is_rsa() {
                    let mut out = vec![0; public.size()];
                    let rsa = public.rsa().unwrap();
                    let size = rsa.public_decrypt(&signed, &mut out, Padding::PKCS1);
                    &out[..size.unwrap()] == data
                } else {
                    let mut verifier = Verifier::new_without_digest(&public).unwrap();
                    verifier.verify_oneshot(&signed, data).unwrap()
                };
                assert!(right, "{id}");
                continue;
            };
            let signed = signature(&used, &hash(kind, data).unwrap()).unwrap();
            let mut verifier = Verifier::new(kind, &public).unwrap();
            if id.starts_with("RSA_SIGN_PSS") {
                verifier.set_rsa_padding(Padding::PKCS1_PSS).unwrap();
                let length = RsaPssSaltlen::DIGEST_LENGTH;
                verifier.set_rsa_pss_saltlen(length).unwrap();
            }
            assert!(verifier.verify_oneshot(&signed, data).unwrap(), "{id}");
        }
    }
}
