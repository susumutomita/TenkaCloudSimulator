//! The user of a directory with a password and an authenticator app.
use super::secret::{opaque, random};
use crate::Host;
use openssl::{error::ErrorStack, hash::MessageDigest, pkey::PKey, sign::Signer};
use serde::Serialize;

/// The user of a directory as a program knows them that signs in like a
/// person: with the address, the password and an authenticator app.
#[derive(Clone, Serialize)]
pub struct Member {
    pub email: String,
    pub password: String,
    /// Base32 of RFC 4648 without padding.
    #[serde(rename = "totpSecret")]
    pub totp_secret: String,
}

/// RFC 4226 recommends 160 bits.
pub type Secret = [u8; 20];

impl Member {
    pub fn new(email: &str, host: &Host) -> Result<(Self, Secret), String> {
        let secret: Secret = random(host)?;
        let member = Self {
            email: email.into(),
            password: opaque(host)?,
            totp_secret: base32(&secret),
        };
        Ok((member, secret))
    }
}

/// Five bytes make eight letters, and a secret has no other rest.
fn base32(bytes: &Secret) -> String {
    const LETTERS: &[u8; 32] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
    let letters = bytes.as_chunks::<5>().0.iter().flat_map(|five| {
        let bits = five
            .iter()
            .fold(0_u64, |bits, byte| bits << 8 | u64::from(*byte));
        (0..8)
            .rev()
            .map(move |at| LETTERS[(bits >> (5 * at)) as usize & 31])
    });
    letters.map(char::from).collect()
}

/// The seconds that one code of an authenticator app is shown.
pub const PERIOD: i128 = 30;

/// The value of one period as RFC 6238 defines it, with SHA-1 and six digits.
pub fn one_time(secret: &[u8], period: i64) -> Result<String, ErrorStack> {
    let key = PKey::hmac(secret)?;
    let mut signer = Signer::new(MessageDigest::sha1(), &key)?;
    let sum = signer.sign_oneshot_to_vec(&period.to_be_bytes())?;
    let at = usize::from(sum.last().copied().unwrap_or_default() & 15);
    let value = sum.iter().skip(at).take(4);
    let value = value.fold(0_u32, |value, byte| value << 8 | u32::from(*byte));
    Ok(format!("{:06}", (value & 0x7fff_ffff) % 1_000_000))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn codes_are_those_of_an_authenticator_app() {
        // From appendix B of RFC 6238, without the first two of eight digits.
        let secret = b"12345678901234567890";
        for (seconds, code) in [
            (59, "287082"),
            (1_111_111_109, "081804"),
            (20_000_000_000, "353130"),
        ] {
            assert_eq!(one_time(secret, seconds / 30).unwrap(), code);
        }
        assert_eq!(base32(secret), "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ");
    }
}
