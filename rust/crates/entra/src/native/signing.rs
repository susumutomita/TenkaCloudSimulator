//! Process-local synthetic SAML signing keys. No key is imported or written to
//! a disk.
use openssl::{
    asn1::{Asn1Time, Asn1Type},
    bn::{BigNum, MsbOption},
    error::ErrorStack,
    hash::MessageDigest,
    nid::Nid,
    pkey::{PKey, Private},
    rsa::Rsa,
    sign::Signer,
    x509::{
        X509Builder, X509NameBuilder,
        extension::{BasicConstraints, KeyUsage},
    },
};

/// A retired binding, a revoked assignment or a key that cannot sign.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Unavailable {
    /// The directory took the authority back.
    Authority,
    Failed,
}
impl From<ErrorStack> for Unavailable {
    fn from(_: ErrorStack) -> Self {
        Self::Failed
    }
}

#[derive(Clone)]
pub struct SigningKey(PKey<Private>);

impl SigningKey {
    pub fn public_der(&self) -> Vec<u8> {
        self.0.public_key_to_der().unwrap_or_default()
    }

    pub fn sign_sha256(&self, message: &[u8]) -> Result<Vec<u8>, Unavailable> {
        let mut signer = Signer::new(MessageDigest::sha256(), &self.0)?;
        Ok(signer.sign_oneshot_to_vec(message)?)
    }
}

/// A PrintableString where its few characters are enough.
fn string_type(text: &str) -> Asn1Type {
    let printable = |b: u8| b.is_ascii_alphanumeric() || b" '()+,-./:=?".contains(&b);
    if text.bytes().all(printable) {
        Asn1Type::PRINTABLESTRING
    } else {
        Asn1Type::UTF8STRING
    }
}

/// A new RSA key with its self-signed certificate in DER. The times are in
/// seconds since 1970.
pub fn create(name: &str, start: i64, end: i64) -> Result<(SigningKey, Vec<u8>), ErrorStack> {
    let key = PKey::from_rsa(Rsa::generate(2048)?)?;
    let mut serial = BigNum::new()?;
    serial.rand(127, MsbOption::MAYBE_ZERO, false)?;
    serial.add_word(1)?;
    let mut subject = X509NameBuilder::new()?;
    // The explicit type also permits a name of more than 64 characters.
    subject.append_entry_by_nid_with_type(Nid::COMMONNAME, name, string_type(name))?;
    let subject = subject.build();
    let mut certificate = X509Builder::new()?;
    certificate.set_version(2)?;
    let serial = serial.to_asn1_integer()?;
    certificate.set_serial_number(&serial)?;
    certificate.set_subject_name(&subject)?;
    certificate.set_issuer_name(&subject)?;
    let (start, end) = (Asn1Time::from_unix(start)?, Asn1Time::from_unix(end)?);
    certificate.set_not_before(&start)?;
    certificate.set_not_after(&end)?;
    certificate.set_pubkey(&key)?;
    let usage = KeyUsage::new().critical().digital_signature().build()?;
    certificate.append_extension(usage)?;
    let constraints = BasicConstraints::new().critical().build()?;
    certificate.append_extension(constraints)?;
    certificate.sign(&key, MessageDigest::sha256())?;
    Ok((SigningKey(key), certificate.build().to_der()?))
}
