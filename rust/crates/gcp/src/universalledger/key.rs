//! Public keys of the P-256 curve in PEM, and the signatures made with them.
use super::from_base64;
use base64::{Engine, engine::general_purpose::STANDARD};
use openssl::ec::EcKey;
use openssl::ecdsa::EcdsaSig;
use openssl::nid::Nid;
use openssl::pkey::{Id, PKey, Public};
use regex::Regex;
use sha2::{Digest, Sha256};
use std::sync::LazyLock;

/// In bytes of the PEM text.
const MAX: usize = 1 << 10;

/// The PEM text of a key alone, without the spaces that may stand around it.
/// The error completes a sentence of the caller.
pub fn alone(text: &[u8]) -> Result<String, String> {
    read(text).map(|(_, alone)| alone)
}

fn read(text: &[u8]) -> Result<(EcKey<Public>, String), String> {
    static BLOCK: LazyLock<Regex> = LazyLock::new(|| {
        let pattern = r"(?m)^-----BEGIN ([^\n]*)-----[ \t]*\r?\n(?:[^:\n]*:[^\n]*\n)*([A-Za-z0-9+/= \t\r\n]*)^-----END ([^\n]*)-----[ \t]*(?:\r?\n|\z)";
        Regex::new(pattern).expect("fixed pattern")
    });
    if text.len() > MAX {
        return Err(format!("it has more than {MAX} bytes"));
    }
    let text = String::from_utf8_lossy(text);
    let der = BLOCK
        .captures(&text)
        .filter(|block| &block[1] == "PUBLIC KEY" && &block[3] == "PUBLIC KEY")
        .and_then(|block| from_base64(&compact(&block[2])))
        .ok_or("it must be one PEM block of the type PUBLIC KEY")?;
    let code = STANDARD.encode(&der);
    let lines: Vec<&str> = (0..code.len())
        .step_by(64)
        .map(|at| &code[at..code.len().min(at + 64)])
        .collect();
    let alone = format!(
        "-----BEGIN PUBLIC KEY-----\n{}\n-----END PUBLIC KEY-----\n",
        lines.join("\n")
    );
    if compact(&text) != compact(&alone) {
        return Err("it must be one PEM block without headers or other text".into());
    }
    Ok((curve_key(&der)?, alone))
}

fn compact(text: &str) -> String {
    text.split_whitespace().collect()
}

fn curve_key(der: &[u8]) -> Result<EcKey<Public>, &'static str> {
    const NONE: &str = "it holds no public key";
    let key = PKey::public_key_from_der(der).map_err(|_| NONE)?;
    // The parser also takes other encodings of the same key.
    if key.public_key_to_der().ok().as_deref() != Some(der) {
        return Err(NONE);
    }
    let Ok(curve_key) = key.ec_key() else {
        return Err(match key.id() {
            Id::RSA | Id::DSA | Id::ED25519 | Id::X25519 => OTHER,
            _ => NONE,
        });
    };
    // The bytes of a point that is not compressed end the encoding.
    let bytes = |coordinate: usize| {
        let at = der.len().checked_sub(2 * coordinate + 1);
        at.and_then(|at| der.get(at)) == Some(&4)
    };
    match curve_key.group().curve_name() {
        Some(Nid::X9_62_PRIME256V1) if bytes(32) => Ok(curve_key),
        Some(Nid::SECP224R1) if bytes(28) => Err(OTHER),
        Some(Nid::SECP384R1) if bytes(48) => Err(OTHER),
        Some(Nid::SECP521R1) if bytes(66) => Err(OTHER),
        _ => Err(NONE),
    }
}
const OTHER: &str = "it must be an elliptic curve key of the P-256 curve";

/// Checks a signature in DER over the SHA-256 digest of a message. An empty key
/// has signed nothing.
pub fn signed(key: &[u8], message: &[u8], signature: &[u8]) -> bool {
    let (Ok((key, _)), Ok(parsed)) = (read(key), EcdsaSig::from_der(signature)) else {
        return false;
    };
    parsed.to_der().is_ok_and(|der| der == signature)
        && parsed
            .verify(&Sha256::digest(message), &key)
            .unwrap_or(false)
}
