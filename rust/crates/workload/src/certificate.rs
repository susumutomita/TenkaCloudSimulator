//! The certificate of the services that one container reaches under the names
//! of other hosts. Its authority exists for one container, and the key of the
//! authority is gone when it returns.
use openssl::{
    asn1::Asn1Time,
    bn::BigNum,
    ec::{EcGroup, EcKey},
    error::ErrorStack,
    hash::MessageDigest,
    nid::Nid,
    pkey::{PKey, Private},
    ssl::{SslAcceptor, SslMethod, SslVersion},
    x509::{
        X509, X509Builder, X509Name,
        extension::{
            AuthorityKeyIdentifier, BasicConstraints, ExtendedKeyUsage, KeyUsage,
            SubjectAlternativeName, SubjectKeyIdentifier,
        },
    },
};
use std::net::IpAddr;

/// Certify the names from now on. Returns the authority as PEM. `now` is the
/// time in nanoseconds since 1970.
pub fn create(names: &[String], now: i128) -> Result<(String, SslAcceptor), ErrorStack> {
    let seconds = now.div_euclid(1_000_000_000) as i64;
    let start = Asn1Time::from_unix(seconds - 60)?;
    // The longest build runs for 36 hours.
    let end = Asn1Time::from_unix(seconds + 48 * 3600)?;
    let curve = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1)?;
    let certificate = |name: &str,
                       serial: i128,
                       issuer: Option<&X509>|
     -> Result<(X509Builder, PKey<Private>), ErrorStack> {
        let key = PKey::from_ec_key(EcKey::generate(&curve)?)?;
        let mut subject = X509Name::builder()?;
        subject.append_entry_by_nid(Nid::COMMONNAME, name)?;
        let subject = subject.build();
        let serial = BigNum::from_dec_str(&serial.to_string())?.to_asn1_integer()?;
        let mut builder = X509::builder()?;
        builder.set_version(2)?;
        builder.set_serial_number(&serial)?;
        builder.set_subject_name(&subject)?;
        builder.set_issuer_name(issuer.map_or(subject.as_ref(), |ca| ca.subject_name()))?;
        builder.set_pubkey(&key)?;
        builder.set_not_before(&start)?;
        builder.set_not_after(&end)?;
        Ok((builder, key))
    };
    let (mut root, signer) = certificate("TenkaCloudSimulator build hosts", now, None)?;
    root.append_extension(KeyUsage::new().critical().key_cert_sign().build()?)?;
    root.append_extension(BasicConstraints::new().critical().ca().pathlen(0).build()?)?;
    let id = SubjectKeyIdentifier::new().build(&root.x509v3_context(None, None))?;
    root.append_extension(id)?;
    root.sign(&signer, MessageDigest::sha256())?;
    let root = root.build();

    // A common name has at most 64 characters. Clients read the other names.
    let common: String = names
        .first()
        .into_iter()
        .flat_map(|n| n.chars())
        .take(64)
        .collect();
    let (mut leaf, key) = certificate(&common, now + 1, Some(&root))?;
    leaf.append_extension(KeyUsage::new().critical().digital_signature().build()?)?;
    leaf.append_extension(ExtendedKeyUsage::new().server_auth().build()?)?;
    let mut alternatives = SubjectAlternativeName::new();
    for name in names {
        if name.parse::<IpAddr>().is_ok() {
            alternatives.ip(name);
        } else {
            alternatives.dns(name);
        }
    }
    let context = leaf.x509v3_context(Some(&root), None);
    let id = AuthorityKeyIdentifier::new().keyid(true).build(&context)?;
    let alternatives = alternatives.build(&context)?;
    leaf.append_extension(id)?;
    leaf.append_extension(alternatives)?;
    leaf.sign(&signer, MessageDigest::sha256())?;

    let mut tls = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls_server())?;
    tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
    tls.set_certificate(&leaf.build())?;
    tls.set_private_key(&key)?;
    tls.check_private_key()?;
    let root = String::from_utf8_lossy(&root.to_pem()?).into_owned();
    Ok((root, tls.build()))
}
