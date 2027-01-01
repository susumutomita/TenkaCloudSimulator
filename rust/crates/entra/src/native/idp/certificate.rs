//! Public certificates of both sides.
use super::moment::{Nanos, SECOND};
use openssl::{
    asn1::{Asn1Time, Asn1TimeRef},
    hash::MessageDigest,
    pkey::{PKey, Public},
    sign::Verifier,
    x509::{X509, X509KeyUsage},
};

const LONGEST: usize = 4096;

#[derive(Clone)]
pub struct Certificate {
    pub der: Vec<u8>,
    pub from: Nanos,
    pub until: Nanos,
    signs: bool,
    key: PKey<Public>,
}

impl Certificate {
    pub fn read(der: &[u8]) -> Option<Self> {
        let parsed = X509::from_der(der).ok()?;
        // Nothing may follow the certificate.
        if parsed.to_der().ok()? != der || parsed.serial_number().to_bn().ok()?.is_negative() {
            return None;
        }
        Some(Self {
            der: der.to_vec(),
            from: instant(parsed.not_before())?,
            until: instant(parsed.not_after())?,
            signs: parsed
                .key_usage()
                .is_none_or(|usage| usage.contains(X509KeyUsage::DIGITAL_SIGNATURE)),
            key: parsed.public_key().ok()?,
        })
    }

    /// Reads the certificate that a service provider signs its requests with.
    pub fn of_service_provider(der: &[u8], now: Nanos) -> Result<Self, &'static str> {
        if der.is_empty() || der.len() > LONGEST {
            return Err("one bounded SP signing certificate is required");
        }
        let certificate = Self::read(der)
            .filter(|c| c.current(now) && c.signs)
            .ok_or("a current public SP signing certificate is required")?;
        let strong = certificate.key.rsa().is_ok_and(|key| {
            (2048..=4096).contains(&key.n().num_bits()) && key.e().to_string() == "65537"
        });
        if !strong {
            return Err("the SP pin must be RSA 2048–4096 with exponent 65537");
        }
        Ok(certificate)
    }

    pub fn current(&self, now: Nanos) -> bool {
        now >= self.from && now < self.until
    }

    /// Tells whether this is the certificate of a key, given as a DER
    /// SubjectPublicKeyInfo.
    pub fn certifies(&self, public: &[u8]) -> bool {
        self.key.rsa().is_ok()
            && PKey::public_key_from_der(public).is_ok_and(|key| self.key.public_eq(&key))
    }

    /// Checks RSASSA-PKCS1-v1_5 with SHA-256.
    pub fn verifies(&self, message: &[u8], signature: &[u8]) -> bool {
        Verifier::new(MessageDigest::sha256(), &self.key)
            .and_then(|mut verifier| verifier.verify_oneshot(signature, message))
            .unwrap_or(false)
    }
}

fn instant(time: &Asn1TimeRef) -> Option<Nanos> {
    let since = Asn1Time::from_unix(0).ok()?.diff(time).ok()?;
    Some((Nanos::from(since.days) * 86_400 + Nanos::from(since.secs)) * SECOND)
}
