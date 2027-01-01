//! Keys and what they sign.
use super::der::{self, Reader};

use super::{Text, pem};
use crate::front::{Fault, Result, wrong};
use crate::message;
use crate::privateca::messages::{ANY_CURVE, AllowedKeyType, PublicKey};
use crate::sealed::Line;
use openssl::{
    bn::BigNumContext,
    ec::{EcGroup, EcKey, EcPoint},
    error::ErrorStack,
    hash::{MessageDigest, hash},
    nid::Nid,
    pkey::{PKey, Private},
    rsa::{Padding, Rsa},
    sign::{RsaPssSaltlen, Signer, Verifier},
};

const MAX_TEXT: usize = 8 << 10;
const RSA_BITS: std::ops::RangeInclusive<u32> = 2048..=8192;

const RSA: &[i64] = &[1, 2, 840, 113549, 1, 1, 1];
const EC: &[i64] = &[1, 2, 840, 10045, 2, 1];
const P256: &[i64] = &[1, 2, 840, 10045, 3, 1, 7];
const P384: &[i64] = &[1, 3, 132, 0, 34];
const ED25519: &[i64] = &[1, 3, 101, 112];

/// What the library could not do. The caller sees no detail.
pub fn broken(error: ErrorStack) -> Fault {
    Fault::Internal(error.to_string())
}

#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub enum Kind {
    /// Of an algorithm that Go does not know.
    #[default]
    Unknown,
    /// Of one that the API has no name for.
    Other,
    Rsa(u32),
    P256,
    P384,
    Ed25519,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Public {
    /// The algorithm and the key, as they were given.
    pub info: Vec<u8>,
    /// The same in the one right form.
    own: Vec<u8>,
    bits: Vec<u8>,
    pub kind: Kind,
}

impl Public {
    pub fn read(info: &[u8]) -> Text<Self> {
        let mut spki = Reader(info)
            .inner(der::SEQUENCE)
            .ok_or("x509: malformed spki")?;
        let algorithm = spki.inner(der::SEQUENCE);
        let mut algorithm = algorithm.ok_or("x509: malformed public key algorithm identifier")?;
        let (id, parameters) = identifier(&mut algorithm)?;
        let (bits, unused) = spki.bits().ok_or("x509: malformed subjectPublicKey")?;
        let bits = aligned(bits, unused);
        let (kind, bits) = key(&id, parameters, bits)?;
        let named = [der::oid(&id), parameters.to_vec()];
        let own = der::sequence(&[der::sequence(&named), der::bit_string(&bits, 0)]);
        Ok(Self {
            info: info.to_vec(),
            own,
            bits,
            kind,
        })
    }
    pub fn of(key: &IssuerKey) -> Result<Self> {
        let info = key.key.public_key_to_der().map_err(broken)?;
        Ok(Self::read(&info)?)
    }
    /// The algorithm and the key as a certificate has them.
    pub fn written(&self) -> &[u8] {
        &self.own
    }
    /// The key identifier of RFC 5280, method 1. SHA-1 protects nothing here.
    pub fn id(&self) -> Result<Vec<u8>> {
        let id = hash(MessageDigest::sha1(), &self.bits).map_err(broken)?;
        Ok(id.to_vec())
    }
}

/// An algorithm and its parameters, which are empty when there are none.
pub fn identifier<'a>(from: &mut Reader<'a>) -> Text<(der::Oid, &'a [u8])> {
    let id = from.oid().ok_or("x509: malformed OID")?;
    if from.is_empty() {
        return Ok((id, &[]));
    }
    let parameters = from.any().ok_or("x509: malformed parameters")?;
    Ok((id, parameters.full))
}

/// The bytes of a bit string with the unused bits at its start.
pub fn aligned(bits: &[u8], unused: u8) -> Vec<u8> {
    if unused == 0 {
        return bits.to_vec();
    }
    let mut before = 0;
    let shift = |byte: &u8| {
        let made = before << (8 - unused) | byte >> unused;
        before = *byte;
        made
    };
    bits.iter().map(shift).collect()
}

fn key(id: &[i64], parameters: &[u8], bits: Vec<u8>) -> Text<(Kind, Vec<u8>)> {
    match id {
        RSA => {
            if parameters != [der::NULL, 0] {
                return Err("x509: RSA key missing NULL parameters".into());
            }
            let parts = Reader(&bits).inner(der::SEQUENCE);
            let mut parts = parts.ok_or("x509: invalid RSA public key")?;
            let modulus = parts.integer(der::INTEGER);
            let modulus = modulus.ok_or("x509: invalid RSA modulus")?;
            let exponent = parts.number(der::INTEGER);
            let exponent = exponent.ok_or("x509: invalid RSA public exponent")?;
            if modulus == [0] || modulus[0] & 0x80 != 0 {
                return Err("x509: RSA modulus is not a positive number".into());
            }
            if exponent <= 0 {
                return Err("x509: RSA public exponent is not a positive number".into());
            }
            let n = der::magnitude(modulus);
            let length = n.len() as u32 * 8 - n[0].leading_zeros();
            let bits = der::sequence(&[der::unsigned(n), der::count(exponent)]);
            Ok((Kind::Rsa(length), bits))
        }
        EC => {
            let curve = Reader(parameters).oid();
            let curve = curve.ok_or("x509: invalid ECDSA parameters")?;
            let (kind, nid, size) = match &curve[..] {
                P256 => (Kind::P256, Nid::X9_62_PRIME256V1, 256),
                P384 => (Kind::P384, Nid::SECP384R1, 384),
                [1, 3, 132, 0, 33] => (Kind::Other, Nid::SECP224R1, 224),
                [1, 3, 132, 0, 35] => (Kind::Other, Nid::SECP521R1, 521),
                _ => return Err("x509: unsupported elliptic curve".into()),
            };
            if bits.first() != Some(&4) {
                return Err("ecdsa: invalid uncompressed public key".into());
            }
            if bits.len() != 1 + 2 * usize::div_ceil(size, 8) {
                return Err(format!("invalid P{size} point encoding"));
            }
            let is_point = || {
                let group = EcGroup::from_curve_name(nid)?;
                let mut context = BigNumContext::new()?;
                let point = EcPoint::from_bytes(&group, &bits, &mut context)?;
                EcKey::from_public_key(&group, &point)?.check_key()
            };
            is_point().map_err(|_| format!("P{size} point not on curve"))?;
            Ok((kind, bits))
        }
        ED25519 if !parameters.is_empty() => {
            Err("x509: Ed25519 key encoded with illegal parameters".into())
        }
        ED25519 if bits.len() != 32 => Err("x509: wrong Ed25519 public key size".into()),
        ED25519 => Ok((Kind::Ed25519, bits)),
        // X25519, DSA and ML-DSA
        [1, 3, 101, 110] | [1, 2, 840, 10040, 4, 1] | [2, 16, 840, 1, 101, 3, 4, 3, 17..=19] => {
            Ok((Kind::Other, bits))
        }
        _ => Ok((Kind::Unknown, bits)),
    }
}

/// Reads the public key of a config. It can also be in a signing request.
pub fn public_key(given: Option<&PublicKey>) -> Result<Public> {
    let text = given
        .filter(|k| k.format == "PEM")
        .map(|k| message::bytes(&k.key).unwrap_or_default());
    let Some(text) = text.filter(|text| text.len() <= MAX_TEXT) else {
        return Err(wrong(format!(
            "config.publicKey must have the format PEM and a key of at most {MAX_TEXT} bytes."
        )));
    };
    let kinds = ["PUBLIC KEY", "RSA PUBLIC KEY", REQUEST, OLD_REQUEST];
    let block = one_block(&String::from_utf8_lossy(&text), &kinds)?;
    let key = match &*block.kind {
        "PUBLIC KEY" => shared(&block.bytes),
        "RSA PUBLIC KEY" => rsa(&block.bytes),
        _ => super::parse_request(&block.bytes).map(|request| request.public),
    };
    let key = key.map_err(|why| wrong(format!("The public key cannot be read: {why}.")))?;
    check_key(&key, &[])?;
    Ok(key)
}

fn shared(bytes: &[u8]) -> Text<Public> {
    let mut rest = Reader(bytes);
    let info = rest.full(der::SEQUENCE).ok_or("x509: malformed spki")?;
    if Reader(info)
        .inner(der::SEQUENCE)
        .is_some_and(|k| k.next_is(der::INTEGER))
    {
        return Err("x509: failed to parse public key (use ParsePKCS1PublicKey instead for this key format)".into());
    }
    if !rest.is_empty() {
        return Err("x509: trailing data after ASN.1 of public-key".into());
    }
    let key = Public::read(info)?;
    if key.kind == Kind::Unknown {
        return Err("x509: unknown public key algorithm".into());
    }
    Ok(key)
}

fn rsa(bytes: &[u8]) -> Text<Public> {
    let mut rest = Reader(bytes);
    let key = rest
        .full(der::SEQUENCE)
        .ok_or("x509: invalid RSA public key")?;
    if Reader(key)
        .inner(der::SEQUENCE)
        .is_some_and(|k| k.next_is(der::SEQUENCE))
    {
        return Err(
            "x509: failed to parse public key (use ParsePKIXPublicKey instead for this key format)"
                .into(),
        );
    }
    if !rest.is_empty() {
        return Err("asn1: syntax error: trailing data".into());
    }
    let named = der::sequence(&[der::oid(RSA), vec![der::NULL, 0]]);
    Public::read(&der::sequence(&[named, der::bit_string(key, 0)]))
}

pub const REQUEST: &str = "CERTIFICATE REQUEST";
pub const OLD_REQUEST: &str = "NEW CERTIFICATE REQUEST";

/// Reads a text that is one block of one of these kinds.
pub fn one_block(text: &str, kinds: &[&str]) -> Result<pem::Block> {
    let found = pem::decode(text).filter(|(_, rest)| rest.trim().is_empty());
    let found = found.filter(|(block, _)| kinds.contains(&&*block.kind));
    found.map(|(block, _)| block).ok_or_else(|| {
        let kinds = kinds.join(" or ");
        wrong(format!(
            "The value must be one PEM block of the type {kinds}."
        ))
    })
}

/// Refuses a key that is none of the allowed ones. Without them any key goes
/// that the API documents.
pub fn check_key(key: &Public, allowed: &[AllowedKeyType]) -> Result<()> {
    let (bits, curve) = match key.kind {
        Kind::Rsa(bits) if RSA_BITS.contains(&bits) => (i64::from(bits), ""),
        Kind::P256 => (0, "ECDSA_P256"),
        Kind::P384 => (0, "ECDSA_P384"),
        Kind::Ed25519 => (0, "EDDSA_25519"),
        _ => {
            return Err(wrong(format!(
                "A key must be RSA with {} to {} bits, ECDSA on P-256 or P-384, or Ed25519.",
                RSA_BITS.start(),
                RSA_BITS.end()
            )));
        }
    };
    let goes = |a: &AllowedKeyType| {
        let size = a.rsa.as_ref().is_some_and(|rsa| {
            bits > 0 && bits >= rsa.least.0 && (rsa.most.0 == 0 || bits <= rsa.most.0)
        });
        let named = a
            .curve
            .as_ref()
            .is_some_and(|c| !curve.is_empty() && ["", ANY_CURVE, curve].contains(&&*c.algorithm));
        size || named
    };
    if !allowed.is_empty() && !allowed.iter().any(goes) {
        return Err(wrong(
            "The issuance policy of the pool does not allow this type of key.",
        ));
    }
    Ok(())
}

/// How something is signed.
#[derive(Clone, Copy, Debug, Default, PartialEq)]
pub struct Signature {
    /// The algorithm of the key. It is empty when Go does not know it.
    key: &'static str,
    digest: Digest,
    is_pss: bool,
}
#[derive(Clone, Copy, Debug, Default, PartialEq)]
enum Digest {
    #[default]
    None,
    Md5,
    Sha1,
    Sha256,
    Sha384,
    Sha512,
}
use Digest::{Md5, Sha1, Sha256, Sha384, Sha512};

impl Digest {
    /// The digest, its last number below the arc of NIST, and its bytes.
    fn known(self) -> Option<(MessageDigest, u8, u8)> {
        Some(match self {
            Self::None | Md5 => return None,
            Sha1 => (MessageDigest::sha1(), 0, 20),
            Sha256 => (MessageDigest::sha256(), 1, 32),
            Sha384 => (MessageDigest::sha384(), 2, 48),
            Sha512 => (MessageDigest::sha512(), 3, 64),
        })
    }
}

/// The parameters of PSS with this digest, as Go writes and reads them.
fn pss(digest: Digest) -> Vec<u8> {
    let (_, number, size) = digest.known().unwrap_or((MessageDigest::null(), 0, 0));
    let named = |id: &[i64], parameters: &[u8]| der::sequence(&[der::oid(id), parameters.to_vec()]);
    let sha = named(
        &[2, 16, 840, 1, 101, 3, 4, 2, i64::from(number)],
        &[der::NULL, 0],
    );
    let mask = named(&[1, 2, 840, 113549, 1, 1, 8], &sha);
    der::sequence(&[
        der::element(der::within(0), &sha),
        der::element(der::within(1), &mask),
        der::element(der::within(2), &der::count(i64::from(size))),
    ])
}

impl Signature {
    pub fn read(id: &[i64], parameters: &[u8]) -> Self {
        let (key, digest) = match id {
            [1, 2, 840, 113549, 1, 1, 10] => {
                let found = [Sha256, Sha384, Sha512].into_iter();
                let mut found = found.filter(|digest| pss(*digest) == parameters);
                return found.next().map_or_else(Self::default, |digest| Self {
                    key: "RSA",
                    digest,
                    is_pss: true,
                });
            }
            [1, 2, 840, 113549, 1, 1, 4] => ("RSA", Md5),
            [1, 2, 840, 113549, 1, 1, 5] | [1, 3, 14, 3, 2, 29] => ("RSA", Sha1),
            [1, 2, 840, 113549, 1, 1, 11] => ("RSA", Sha256),
            [1, 2, 840, 113549, 1, 1, 12] => ("RSA", Sha384),
            [1, 2, 840, 113549, 1, 1, 13] => ("RSA", Sha512),
            [1, 2, 840, 10040, 4, 3] => ("DSA", Sha1),
            [2, 16, 840, 1, 101, 3, 4, 3, 2] => ("DSA", Sha256),
            [1, 2, 840, 10045, 4, 1] => ("ECDSA", Sha1),
            [1, 2, 840, 10045, 4, 3, 2] => ("ECDSA", Sha256),
            [1, 2, 840, 10045, 4, 3, 3] => ("ECDSA", Sha384),
            [1, 2, 840, 10045, 4, 3, 4] => ("ECDSA", Sha512),
            ED25519 if parameters.is_empty() => ("Ed25519", Digest::None),
            _ => return Self::default(),
        };
        Self {
            key,
            digest,
            is_pss: false,
        }
    }

    /// The identifier of an algorithm of an issuer.
    fn written(self) -> Vec<u8> {
        let null = vec![der::NULL, 0];
        let (id, parameters): (&[i64], _) = match (self.is_pss, self.key, self.digest) {
            (true, ..) => (&[1, 2, 840, 113549, 1, 1, 10], pss(self.digest)),
            (_, "RSA", _) => (&[1, 2, 840, 113549, 1, 1, 11], null),
            (_, _, Sha384) => (&[1, 2, 840, 10045, 4, 3, 3], vec![]),
            _ => (&[1, 2, 840, 10045, 4, 3, 2], vec![]),
        };
        der::sequence(&[der::oid(id), parameters])
    }

    /// Checks a signature. A signing request may have one over SHA-1.
    pub fn check(
        self,
        signed: &[u8],
        signature: &[u8],
        key: &Public,
        is_request: bool,
    ) -> Text<()> {
        let insecure = |digest: &str| {
            let name = match self.key {
                "RSA" => format!("{digest}-RSA"),
                key => format!("{key}-{digest}"),
            };
            Err(format!(
                "x509: cannot verify signature: insecure algorithm {name}"
            ))
        };
        match self.digest {
            _ if self.key.is_empty() => return Err(UNSUPPORTED.into()),
            Md5 => return insecure("MD5"),
            Sha1 if !is_request => return insecure("SHA1"),
            _ => {}
        }
        let (of, kind, failed) = match key.kind {
            Kind::Rsa(_) => ("RSA", "*rsa.PublicKey", "crypto/rsa: verification error"),
            Kind::P256 | Kind::P384 => (
                "ECDSA",
                "*ecdsa.PublicKey",
                "x509: ECDSA verification failure",
            ),
            Kind::Ed25519 => (
                "Ed25519",
                "ed25519.PublicKey",
                "x509: Ed25519 verification failure",
            ),
            Kind::Other | Kind::Unknown => return Err(UNSUPPORTED.into()),
        };
        if self.key != of {
            let asked = self.key;
            return Err(format!(
                "x509: signature algorithm specifies an {asked} public key, but have public key of type {kind}"
            ));
        }
        match self.verify(signed, signature, key) {
            Ok(true) => Ok(()),
            _ => Err(failed.into()),
        }
    }

    fn verify(
        self,
        signed: &[u8],
        signature: &[u8],
        key: &Public,
    ) -> std::result::Result<bool, ErrorStack> {
        let key = PKey::public_key_from_der(key.written())?;
        let Some((digest, ..)) = self.digest.known() else {
            return Verifier::new_without_digest(&key)?.verify_oneshot(signature, signed);
        };
        let mut verifier = Verifier::new(digest, &key)?;
        if self.is_pss {
            verifier.set_rsa_padding(Padding::PKCS1_PSS)?;
            verifier.set_rsa_pss_saltlen(RsaPssSaltlen::DIGEST_LENGTH)?;
        }
        verifier.verify_oneshot(signature, signed)
    }
}
const UNSUPPORTED: &str = "x509: cannot verify signature: algorithm unimplemented";

/// The private key of an authority.
pub struct IssuerKey {
    key: PKey<Private>,
    signature: Signature,
}

/// The signature of an algorithm of keySpec, and the bits of its key.
fn known(algorithm: &str) -> Result<(Signature, u32)> {
    let mut parts = algorithm.split('_');
    let (kind, rest) = (parts.next(), parts.next());
    let (key, bits, is_pss) = match (kind, rest) {
        (Some("RSA"), Some(padding)) => ("RSA", parts.next().unwrap_or(""), padding == "PSS"),
        (Some("EC"), Some(curve)) => ("ECDSA", &curve[1..], false),
        _ => return Err("the algorithm of a stored authority".into()),
    };
    let digest = if bits == "384" { Sha384 } else { Sha256 };
    let bits = bits.parse().map_err(|_| "the size of a stored key")?;
    let signature = Signature {
        key,
        digest,
        is_pss,
    };
    Ok((signature, bits))
}

impl IssuerKey {
    pub fn generate(algorithm: &str, line: &Line) -> Result<Self> {
        let (signature, bits) = known(algorithm)?;
        let key = if signature.key == "RSA" {
            line.wait(|| Rsa::generate(bits).and_then(PKey::from_rsa).map_err(broken))?
        } else {
            let curve = if bits == 384 {
                Nid::SECP384R1
            } else {
                Nid::X9_62_PRIME256V1
            };
            let make =
                || PKey::from_ec_key(EcKey::generate(EcGroup::from_curve_name(curve)?.as_ref())?);
            make().map_err(broken)?
        };
        Ok(Self { key, signature })
    }
    pub fn read(algorithm: &str, material: &[u8]) -> Result<Self> {
        let key = PKey::private_key_from_pkcs8(material).map_err(broken)?;
        let signature = known(algorithm)?.0;
        Ok(Self { key, signature })
    }
    pub fn material(&self) -> Result<Vec<u8>> {
        self.key.private_key_to_pkcs8().map_err(broken)
    }
    pub fn algorithm(&self) -> Vec<u8> {
        self.signature.written()
    }
    /// What has this body, signed by the key.
    pub fn sign(&self, body: Vec<u8>) -> Result<Vec<u8>> {
        let sign = || {
            let digest = self.signature.digest.known();
            let digest = digest.map_or(MessageDigest::sha256(), |(digest, ..)| digest);
            let mut signer = Signer::new(digest, &self.key)?;
            if self.signature.is_pss {
                signer.set_rsa_padding(Padding::PKCS1_PSS)?;
                signer.set_rsa_pss_saltlen(RsaPssSaltlen::DIGEST_LENGTH)?;
            }
            signer.sign_oneshot_to_vec(&body)
        };
        let signature = sign().map_err(broken)?;
        Ok(der::sequence(&[
            body,
            self.algorithm(),
            der::bit_string(&signature, 0),
        ]))
    }
}
