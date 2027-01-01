//! Client certificates: which ones AWS IoT takes, and those that the
//! simulator issues itself.
use openssl::{
    asn1::{Asn1Time, Asn1Type},
    bn::{BigNum, BigNumContext},
    ec::{EcGroup, EcPoint},
    error::ErrorStack,
    hash::MessageDigest,
    nid::Nid,
    pkey::PKey,
    rsa::Rsa,
    x509::{
        X509, X509NameBuilder,
        extension::{ExtendedKeyUsage, KeyUsage},
    },
};
use time::OffsetDateTime;

mod der;
mod extension;
pub(super) mod pem;
#[cfg(test)]
mod tests;
use der::{Der, NULL, OCTETS, SEQUENCE, SET};

const BLOCK: &str = "CERTIFICATE";
const RSA: &[u8] = &[0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 1, 1, 1];
const PSS: &[u8] = &[0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 1, 1, 10];
const MGF1: &[u8] = &[0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 1, 1, 8];
const EC: &[u8] = &[0x2a, 0x86, 0x48, 0xce, 0x3d, 2, 1];
const DSA: &[u8] = &[0x2a, 0x86, 0x48, 0xce, 0x38, 4, 1];
const ED25519: &[u8] = &[0x2b, 0x65, 0x70];
const X25519: &[u8] = &[0x2b, 0x65, 0x6e];
/// The start of the SHA-2 identifiers, and of the ML-DSA ones.
const SHA2: &[u8] = &[0x60, 0x86, 0x48, 1, 0x65, 3, 4, 2];
const ML_DSA: &[u8] = &[0x60, 0x86, 0x48, 1, 0x65, 3, 4, 3];
/// The curves with a name, and whether AWS IoT takes their keys.
const CURVES: [(&[u8], Nid, bool); 4] = [
    (&[0x2b, 0x81, 4, 0, 33], Nid::SECP224R1, false),
    (
        &[0x2a, 0x86, 0x48, 0xce, 0x3d, 3, 1, 7],
        Nid::X9_62_PRIME256V1,
        true,
    ),
    (&[0x2b, 0x81, 4, 0, 34], Nid::SECP384R1, true),
    (&[0x2b, 0x81, 4, 0, 35], Nid::SECP521R1, true),
];

pub(super) struct Accepted {
    pub der: Vec<u8>,
    pub not_before: OffsetDateTime,
    pub not_after: OffsetDateTime,
}

#[derive(Clone, Copy, PartialEq, Debug)]
enum Key {
    /// The bits of the modulus.
    Rsa(usize),
    /// Whether AWS IoT takes the curve.
    Curve(bool),
    Other,
}

struct Certificate {
    key: Key,
    /// Whether AWS IoT takes the algorithm of the signature.
    signature: bool,
    not_before: OffsetDateTime,
    not_after: OffsetDateTime,
}

/// Exactly one PEM block with a certificate whose key and signature AWS IoT
/// documents as supported, or the reason of the refusal.
pub(super) fn accept(text: &str) -> Result<Accepted, &'static str> {
    const ONE: &str = "The certificate must be one PEM CERTIFICATE block.";
    if text
        .chars()
        .any(|c| c.is_ascii_control() && !matches!(c, '\n' | '\r' | '\t'))
    {
        return Err("The certificate PEM contains a control character.");
    }
    let text = text.trim();
    if !text.starts_with("-----BEGIN CERTIFICATE-----") {
        return Err(ONE);
    }
    let block = pem::decode(text)
        .filter(|block| block.label == BLOCK && !block.headers && block.rest.trim().is_empty())
        .ok_or(ONE)?;
    let found =
        certificate(&block.bytes).ok_or("The certificate is not a valid X.509 certificate.")?;
    match found.key {
        Key::Rsa(bits) if bits < 2048 => {
            return Err("RSA certificate keys must have at least 2048 bits.");
        }
        Key::Curve(false) => {
            return Err("ECC certificate keys must use NIST P-256, P-384 or P-521.");
        }
        Key::Other => {
            return Err(
                "Certificate keys must be RSA (2048 bits or more) or ECC NIST P-256, P-384 or P-521.",
            );
        }
        Key::Rsa(_) | Key::Curve(true) => {}
    }
    if !found.signature {
        return Err("The certificate signature algorithm is not supported by AWS IoT.");
    }
    Ok(Accepted {
        der: block.bytes,
        not_before: found.not_before,
        not_after: found.not_after,
    })
}

pub(super) fn text(der: &[u8]) -> String {
    pem::encode(BLOCK, der)
}

/// What the rules need of a certificate. None when it is not valid X.509.
fn certificate(data: &[u8]) -> Option<Certificate> {
    let mut input = Der(data);
    let mut outer = input.read(SEQUENCE)?;
    if !input.is_empty() {
        return None;
    }
    let mut signed = outer.read(SEQUENCE)?;
    let version = match signed.optional(0xa0)? {
        None => 1,
        Some(mut explicit) => {
            let version = explicit.small().filter(|_| explicit.is_empty())?;
            1 + Some(version).filter(|version| (0..=2).contains(version))?
        }
    };
    if signed.integer()?[0] >= 0x80 {
        return None;
    }
    let algorithm = signed.read(SEQUENCE)?;
    if algorithm.0 != outer.read(SEQUENCE)?.0 {
        return None;
    }
    let signature = supported(algorithm)?;
    name(signed.read(SEQUENCE)?)?;
    let mut validity = signed.read(SEQUENCE)?;
    let (not_before, not_after) = (validity.time()?, validity.time()?);
    name(signed.read(SEQUENCE)?)?;
    let mut public = signed.read(SEQUENCE)?;
    let (kind, parameters) = identifier(public.read(SEQUENCE)?)?;
    let key = key(kind, parameters, public.bytes()?)?;
    if version > 1 {
        signed.optional(0x81)?;
        signed.optional(0x82)?;
    }
    if version == 3
        && let Some(mut explicit) = signed.optional(0xa3)?
    {
        extension::check(explicit.read(SEQUENCE)?)?;
    }
    outer.bytes()?;
    Some(Certificate {
        key,
        signature,
        not_before,
        not_after,
    })
}

/// An algorithm with its parameters, which are empty when it has none.
fn identifier(mut sequence: Der<'_>) -> Option<(&[u8], &[u8])> {
    let kind = sequence.oid()?;
    if sequence.is_empty() {
        return Some((kind, &[]));
    }
    Some((kind, sequence.any()?.whole))
}

/// Whether AWS IoT takes this signature algorithm. None when it is malformed.
fn supported(sequence: Der<'_>) -> Option<bool> {
    let (kind, parameters) = identifier(sequence)?;
    let rsa = kind.strip_prefix(&RSA[..8]);
    let ecdsa = kind.strip_prefix(&[0x2a, 0x86, 0x48, 0xce, 0x3d, 4, 3]);
    Some(
        matches!(rsa, Some([11..=13]))
            || matches!(ecdsa, Some([2..=4]))
            || (kind == PSS && pss(parameters).is_some()),
    )
}

/// The hash must also be that of the mask, and the salt as long as it.
fn pss(parameters: &[u8]) -> Option<()> {
    fn plain(parameters: &[u8]) -> bool {
        parameters.is_empty() || parameters == NULL
    }
    let mut all = Der(parameters).read(SEQUENCE)?;
    let (hash, none) = identifier(all.read(0xa0)?.read(SEQUENCE)?)?;
    let (mask, inner) = identifier(all.read(0xa1)?.read(SEQUENCE)?)?;
    let (masked, nothing) = identifier(Der(inner).read(SEQUENCE)?)?;
    let salt = all.read(0xa2)?.small()?;
    let trailer = match all.optional(0xa3)? {
        Some(mut trailer) => trailer.small()?,
        None => 1,
    };
    let length = match hash.strip_prefix(SHA2)? {
        [1] => 32,
        [2] => 48,
        [3] => 64,
        _ => return None,
    };
    (plain(none) && plain(nothing) && mask == MGF1 && masked == hash && salt == length)
        .then_some(())
        .filter(|()| trailer == 1)
}

fn key(kind: &[u8], parameters: &[u8], data: &[u8]) -> Option<Key> {
    let bare = |size: usize| (parameters.is_empty() && data.len() == size).then_some(Key::Other);
    match kind {
        RSA if parameters == NULL => {
            let mut public = Der(data).read(SEQUENCE)?;
            let modulus = public.positive()?;
            public.small().filter(|exponent| *exponent > 0)?;
            let first = modulus.first()?;
            Some(Key::Rsa(modulus.len() * 8 - first.leading_zeros() as usize))
        }
        RSA => None,
        EC => {
            let named = Der(parameters).oid()?;
            let (_, curve, taken) = CURVES.iter().find(|(name, ..)| *name == named)?;
            on_curve(*curve, data).then_some(Key::Curve(*taken))
        }
        ED25519 | X25519 => bare(32),
        DSA => {
            Der(data).positive()?;
            let mut parameters = Der(parameters).read(SEQUENCE)?;
            (0..3)
                .all(|_| parameters.positive().is_some())
                .then_some(Key::Other)
        }
        _ => match kind.strip_prefix(ML_DSA) {
            Some([17]) => bare(1312),
            Some([18]) => bare(1952),
            Some([19]) => bare(2592),
            _ => Some(Key::Other),
        },
    }
}

fn on_curve(curve: Nid, data: &[u8]) -> bool {
    data.first() == Some(&4)
        && EcGroup::from_curve_name(curve)
            .and_then(|group| EcPoint::from_bytes(&group, data, &mut *BigNumContext::new()?))
            .is_ok()
}

/// A name is a list of sets of attributes.
fn name(mut sets: Der<'_>) -> Option<()> {
    while !sets.is_empty() {
        let mut set = sets.read(SET)?;
        while !set.is_empty() {
            let mut attribute = set.read(SEQUENCE)?;
            attribute.oid()?;
            value(attribute)?;
        }
    }
    Some(())
}

/// The value of an attribute holds only what its type allows.
fn value(mut input: Der<'_>) -> Option<()> {
    let mut again = input;
    let element = input.any()?;
    let text = element.contents;
    let sound = match element.tag {
        12 => std::str::from_utf8(text).is_ok(),
        18 => text.iter().all(|b| b.is_ascii_digit() || *b == b' '),
        19 => text
            .iter()
            .all(|b| b.is_ascii_alphanumeric() || b" '()+,-./:=?*&".contains(b)),
        22 => text.is_ascii(),
        30 => {
            let text = text.strip_suffix(&[0, 0]).unwrap_or(text);
            let sound =
                |unit: u16| !matches!(unit, 0xfffe | 0xffff | 0xfdd0..=0xfdef | 0xd800..=0xdfff);
            text.len() % 2 == 0
                && text
                    .chunks(2)
                    .all(|pair| sound(u16::from_be_bytes([pair[0], pair[1]])))
        }
        der::INTEGER => again.small().is_some(),
        3 => again.flags().is_some(),
        6 => again.oid().is_some(),
        23 | 24 => again.time().is_some(),
        der::BOOLEAN => again.boolean().is_some(),
        _ => true,
    };
    sound.then_some(())
}

pub(super) struct Issued {
    pub der: Vec<u8>,
    pub public: String,
    pub private: String,
}

/// A new RSA key pair with a self-signed client certificate for it.
pub(super) fn issue(
    serial: [u8; 16],
    now: OffsetDateTime,
    until: &str,
) -> Result<Issued, ErrorStack> {
    let key = PKey::from_rsa(Rsa::generate(2048)?)?;
    let mut subject = X509NameBuilder::new()?;
    subject.append_entry_by_nid_with_type(
        Nid::COMMONNAME,
        "TenkaCloud Simulator IoT certificate",
        Asn1Type::PRINTABLESTRING,
    )?;
    let subject = subject.build();
    let mut builder = X509::builder()?;
    builder.set_version(2)?;
    builder.set_serial_number(&*BigNum::from_slice(&serial)?.to_asn1_integer()?)?;
    builder.set_subject_name(&subject)?;
    builder.set_issuer_name(&subject)?;
    builder.set_not_before(&*Asn1Time::from_unix(now.unix_timestamp())?)?;
    builder.set_not_after(&*Asn1Time::from_str_x509(until)?)?;
    builder.set_pubkey(&key)?;
    builder.append_extension(KeyUsage::new().critical().digital_signature().build()?)?;
    builder.append_extension(ExtendedKeyUsage::new().client_auth().build()?)?;
    builder.sign(&key, MessageDigest::sha256())?;
    Ok(Issued {
        der: builder.build().to_der()?,
        public: pem::encode("PUBLIC KEY", &key.public_key_to_der()?),
        private: pem::encode("RSA PRIVATE KEY", &key.rsa()?.private_key_to_der()?),
    })
}
