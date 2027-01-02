//! Per-engine TLS identity for the catalog's IPv4 loopback listeners.
//! Only the public authority leaves this module as PEM. Neither key is exported.
use anyhow::Result;
use openssl::{
    asn1::{Asn1Object, Asn1OctetString, Asn1Time},
    bn::{BigNum, BigNumContext, MsbOption},
    ec::{EcGroup, EcKey, PointConversionForm},
    hash::MessageDigest,
    nid::Nid,
    pkey::{PKey, Private},
    ssl::{SslAcceptor, SslMethod, SslVersion},
    x509::{
        X509, X509Builder, X509Extension, X509Name,
        extension::{
            AuthorityKeyIdentifier, BasicConstraints, ExtendedKeyUsage, KeyUsage,
            SubjectAlternativeName,
        },
    },
};
use sha2::{Digest, Sha256};
use time::{Date, Duration, OffsetDateTime};

// RFC 5280 NameConstraints: permittedSubtrees [0] contains dNSName localhost
// and iPAddress 127.0.0.1 with a /32 mask. Keep this extension critical.
const LOOPBACK: &[u8] =
    b"\x30\x1b\xa0\x19\x30\x0b\x82\x09localhost\x30\x0a\x87\x08\x7f\x00\x00\x01\xff\xff\xff\xff";

fn extension(oid: &str, critical: bool, der: &[u8]) -> Result<X509Extension> {
    let id = Asn1Object::from_str(oid)?;
    let data = Asn1OctetString::new_from_bytes(der)?;
    Ok(X509Extension::new_from_der(&id, critical, &data)?)
}

fn subject_key_id(key: &PKey<Private>) -> Result<X509Extension> {
    // Go 1.26 uses RFC 7093 method 1, the first 160 bits of SHA-256
    // over the uncompressed EC point, encoded as an OCTET STRING.
    let key = key.ec_key()?;
    let mut ctx = BigNumContext::new()?;
    let point =
        key.public_key()
            .to_bytes(key.group(), PointConversionForm::UNCOMPRESSED, &mut ctx)?;
    let mut der = [0x04, 0x14].to_vec();
    der.extend_from_slice(&Sha256::digest(point)[..20]);
    extension("2.5.29.14", false, &der)
}

pub fn new(now: OffsetDateTime) -> Result<(Vec<u8>, SslAcceptor)> {
    // AddDate(1, 0, 0) normalizes February 29 to March 1.
    let first = Date::from_calendar_date(now.year() + 1, now.month(), 1)?;
    let anniversary = now.replace_date(first) + Duration::days(i64::from(now.day()) - 1);
    let start = Asn1Time::from_unix(now.unix_timestamp() - 60)?;
    let end = Asn1Time::from_unix(anniversary.unix_timestamp())?;
    let curve = EcGroup::from_curve_name(Nid::X9_62_PRIME256V1)?;
    let certificate = |name: &str, issuer: Option<&X509>| -> Result<(X509Builder, PKey<Private>)> {
        let key = PKey::from_ec_key(EcKey::generate(&curve)?)?;
        let mut subject = X509Name::builder()?;
        subject.append_entry_by_nid(Nid::COMMONNAME, name)?;
        let subject = subject.build();
        let mut serial = BigNum::new()?;
        serial.rand(127, MsbOption::MAYBE_ZERO, false)?;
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
    let (mut ca, signer) = certificate("TenkaCloudSimulator local ports", None)?;
    ca.append_extension(KeyUsage::new().critical().key_cert_sign().build()?)?;
    ca.append_extension(BasicConstraints::new().critical().ca().pathlen(0).build()?)?;
    ca.append_extension(subject_key_id(&signer)?)?;
    ca.append_extension(extension("2.5.29.30", true, LOOPBACK)?)?;
    ca.sign(&signer, MessageDigest::sha256())?;
    let ca = ca.build();

    let (mut leaf, key) = certificate("TenkaCloudSimulator loopback", Some(&ca))?;
    leaf.append_extension(KeyUsage::new().critical().digital_signature().build()?)?;
    leaf.append_extension(ExtendedKeyUsage::new().server_auth().build()?)?;
    let ctx = leaf.x509v3_context(Some(&ca), None);
    let id = AuthorityKeyIdentifier::new().keyid(true).build(&ctx)?;
    let san = SubjectAlternativeName::new()
        .dns("localhost")
        .ip("127.0.0.1")
        .build(&ctx)?;
    leaf.append_extension(id)?;
    leaf.append_extension(san)?;
    leaf.sign(&signer, MessageDigest::sha256())?;

    let mut tls = SslAcceptor::mozilla_intermediate_v5(SslMethod::tls_server())?;
    tls.set_min_proto_version(Some(SslVersion::TLS1_2))?;
    tls.set_certificate(&leaf.build())?;
    tls.set_private_key(&key)?;
    tls.check_private_key()?;
    Ok((ca.to_pem()?, tls.build()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use openssl::{
        stack::Stack,
        x509::{X509PurposeId, X509StoreContext, store::X509StoreBuilder, verify::X509VerifyParam},
    };
    use time::Month;

    #[test]
    fn fresh_authority_and_calendar_validity() -> Result<()> {
        let now = Date::from_calendar_date(2024, Month::February, 29)?
            .with_hms(3, 4, 5)?
            .assume_utc();
        let (pem, tls) = new(now)?;
        let ca = X509::from_pem(&pem)?;
        let leaf = tls.context().certificate().unwrap();
        assert_eq!(pem, ca.to_pem()?);
        assert_ne!(pem, new(now)?.0);
        let public = ca.public_key()?;
        assert!(ca.verify(&public)? && leaf.verify(&public)?);
        assert_eq!(ca.pathlen(), Some(0));
        let constraint = extension("2.5.29.30", true, LOOPBACK)?.to_der()?;
        assert!(
            ca.to_der()?
                .windows(constraint.len())
                .any(|w| w == constraint)
        );
        assert_eq!(
            ca.subject_key_id().unwrap().as_slice(),
            leaf.authority_key_id().unwrap().as_slice()
        );
        let from = Asn1Time::from_str_x509("240229030305Z")?;
        let until = Asn1Time::from_str_x509("250301030405Z")?;
        for cert in [ca.as_ref(), leaf] {
            assert!(cert.not_before() == from);
            assert!(cert.not_after() == until);
            assert!(cert.serial_number().to_bn()?.num_bits() <= 127);
            assert_eq!(
                cert.public_key()?.ec_key()?.group().curve_name(),
                Some(Nid::X9_62_PRIME256V1)
            );
        }
        Ok(())
    }

    #[test]
    fn verifies_only_the_two_server_names_in_memory() -> Result<()> {
        let now = OffsetDateTime::from_unix_timestamp(1_800_000_000)?;
        let (pem, tls) = new(now)?;
        let leaf = tls.context().certificate().unwrap();
        assert_eq!(leaf.subject_alt_names().unwrap().len(), 2);
        for (name, valid) in [
            ("localhost", true),
            ("127.0.0.1", true),
            ("127.0.0.2", false),
            ("::1", false),
            ("other.invalid", false),
        ] {
            let mut param = X509VerifyParam::new()?;
            param.set_time(now.unix_timestamp());
            param.set_purpose(X509PurposeId::SSL_SERVER)?;
            if let Ok(ip) = name.parse() {
                param.set_ip(ip)?;
            } else {
                param.set_host(name)?;
            }
            let mut store = X509StoreBuilder::new()?;
            store.add_cert(X509::from_pem(&pem)?)?;
            store.set_param(&param)?;
            let chain = Stack::new()?;
            let mut ctx = X509StoreContext::new()?;
            assert_eq!(
                ctx.init(&store.build(), leaf, &chain, |ctx| ctx.verify_cert())?,
                valid,
                "{name}"
            );
        }
        Ok(())
    }
}
