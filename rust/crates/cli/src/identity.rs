//! A fresh certificate authority for one run, and the certificates of its HTTPS
//! listeners on 127.0.0.1. The private keys stay in memory.
use anyhow::Result;
use openssl::{
    asn1::Asn1Time,
    bn::BigNum,
    ec::{EcGroup, EcKey},
    hash::MessageDigest,
    nid::Nid,
    pkey::{PKey, Private},
    ssl::{SslAcceptor, SslAcceptorBuilder},
    x509::{
        X509, X509Builder, X509Name,
        extension::{
            AuthorityKeyIdentifier, BasicConstraints, ExtendedKeyUsage, KeyUsage,
            SubjectAlternativeName, SubjectKeyIdentifier,
        },
    },
};
use std::time::Duration;
use tenka_simulator::Host;

pub(crate) struct Leaf {
    pub(crate) certificate: X509,
    key: PKey<Private>,
}

impl Leaf {
    /// The caller chose the protocol versions of `tls`.
    pub(crate) fn acceptor(&self, mut tls: SslAcceptorBuilder) -> Result<SslAcceptor> {
        tls.set_certificate(&self.certificate)?;
        tls.set_private_key(&self.key)?;
        tls.check_private_key()?;
        Ok(tls.build())
    }
}

/// The authority in PEM and one certificate for each of `count` listeners. The
/// certificates are valid from a minute ago until the end of `lifetime`.
pub(crate) fn issue(
    host: &impl Host,
    count: usize,
    lifetime: Duration,
) -> Result<(String, Vec<Leaf>)> {
    let now = host.unix_millis().div_euclid(1000);
    let start = Asn1Time::from_unix(now - 60)?;
    let end = Asn1Time::from_unix(now + i64::try_from(lifetime.as_secs())?)?;
    let curve = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1)?;
    let certificate = |name: &str, issuer: Option<&X509>| -> Result<(X509Builder, PKey<Private>)> {
        let key = PKey::from_ec_key(EcKey::generate(&curve)?)?;
        let mut subject = X509Name::builder()?;
        subject.append_entry_by_nid(Nid::COMMONNAME, name)?;
        let subject = subject.build();
        let mut bytes = [0; 16];
        host.random(&mut bytes).map_err(anyhow::Error::msg)?;
        let mut serial = BigNum::from_slice(&bytes)?;
        serial.add_word(1)?;
        let serial = serial.to_asn1_integer()?;
        let mut cert = X509::builder()?;
        cert.set_version(2)?;
        cert.set_serial_number(&serial)?;
        cert.set_subject_name(&subject)?;
        cert.set_issuer_name(issuer.map_or(subject.as_ref(), |ca| ca.subject_name()))?;
        cert.set_pubkey(&key)?;
        cert.set_not_before(&start)?;
        cert.set_not_after(&end)?;
        Ok((cert, key))
    };
    let (mut root, signer) = certificate("TenkaCloudSimulator ephemeral local SSO", None)?;
    root.append_extension(KeyUsage::new().critical().key_cert_sign().build()?)?;
    root.append_extension(BasicConstraints::new().critical().ca().pathlen(0).build()?)?;
    let id = SubjectKeyIdentifier::new().build(&root.x509v3_context(None, None))?;
    root.append_extension(id)?;
    root.sign(&signer, MessageDigest::sha256())?;
    let root = root.build();

    let mut leaves = Vec::with_capacity(count);
    for _ in 0..count {
        let (mut leaf, key) = certificate("TenkaCloudSimulator loopback", Some(&root))?;
        leaf.append_extension(KeyUsage::new().critical().digital_signature().build()?)?;
        leaf.append_extension(ExtendedKeyUsage::new().server_auth().build()?)?;
        let ctx = leaf.x509v3_context(Some(&root), None);
        let id = AuthorityKeyIdentifier::new().keyid(true).build(&ctx)?;
        let san = SubjectAlternativeName::new().ip("127.0.0.1").build(&ctx)?;
        leaf.append_extension(id)?;
        leaf.append_extension(san)?;
        leaf.sign(&signer, MessageDigest::sha256())?;
        let certificate = leaf.build();
        leaves.push(Leaf { certificate, key });
    }
    Ok((String::from_utf8(root.to_pem()?)?, leaves))
}
