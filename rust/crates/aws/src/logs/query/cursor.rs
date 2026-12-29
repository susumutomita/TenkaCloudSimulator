//! Continuation tokens share the persisted Logs authority with Go. Both
//! the field order and the escaped inner scope are part of the signed data.
use super::{Error, Result};
use crate::parameters::wire::encode;
use base64::{
    Engine, alphabet,
    engine::{
        DecodePaddingMode,
        general_purpose::{GeneralPurpose, GeneralPurposeConfig, URL_SAFE_NO_PAD},
    },
};
use hmac::{Hmac, KeyInit, Mac};
use rusqlite::Transaction;
use serde::{Deserialize, Serialize};
use sha2::Sha256;

const DAY: i64 = 86_400_000;
// Go's RawURLEncoding accepts nonzero trailing bits and skips CR/LF.
const RAW: GeneralPurpose = GeneralPurpose::new(
    &alphabet::URL_SAFE,
    GeneralPurposeConfig::new()
        .with_decode_allow_trailing_bits(true)
        .with_decode_padding_mode(DecodePaddingMode::RequireNone),
);

fn zero(n: &i64) -> bool {
    *n == 0
}

#[derive(Clone, Default, Serialize, Deserialize)]
#[serde(default)]
pub(super) struct Cursor {
    #[serde(rename = "s")]
    scope: String,
    #[serde(rename = "g", skip_serializing_if = "String::is_empty")]
    pub generation: String,
    #[serde(rename = "d", skip_serializing_if = "String::is_empty")]
    pub direction: String,
    #[serde(rename = "t", skip_serializing_if = "zero")]
    pub timestamp: i64,
    #[serde(rename = "i", skip_serializing_if = "zero")]
    pub id: i64,
    #[serde(rename = "n", skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(rename = "e")]
    expires: i64,
}

pub(super) struct Page {
    mac: Hmac<Sha256>,
    expires: i64,
    pub cursor: Cursor,
}

impl Page {
    pub fn new(tx: &Transaction<'_>, now: i64, token: &str, scope: impl Serialize) -> Result<Self> {
        let key: [u8; 32] =
            tx.query_row("SELECT secret FROM aws_logs_settings WHERE id=1", [], |r| {
                r.get(0)
            })?;
        let mac = Hmac::<Sha256>::new_from_slice(&key).map_err(|_| Error::internal())?;
        let expires = now.saturating_add(DAY);
        let scope = encode(&scope);
        let cursor = if token.is_empty() {
            Cursor {
                scope,
                expires,
                ..Default::default()
            }
        } else {
            let invalid = || Error::invalid("Invalid pagination token.");
            if token.len() > 16384 {
                return Err(invalid());
            }
            let (data, sig) = token.split_once('.').ok_or_else(invalid)?;
            let decode = |s: &str| {
                RAW.decode(s.replace(['\r', '\n'], ""))
                    .map_err(|_| invalid())
            };
            let bytes = decode(data)?;
            let sig = decode(sig)?;
            let rejected =
                || Error::invalid("Invalid, expired, or differently scoped pagination token.");
            let mut verifier = mac.clone();
            verifier.update(&bytes);
            verifier.verify_slice(&sig).map_err(|_| rejected())?;
            let c: Cursor = serde_json::from_slice(&bytes).map_err(|_| rejected())?;
            if c.scope != scope || c.expires <= now {
                return Err(rejected());
            }
            c
        };
        Ok(Self {
            mac,
            expires,
            cursor,
        })
    }
    pub fn sign(&self, mut c: Cursor, renew: bool) -> String {
        if renew {
            c.expires = self.expires
        }
        let bytes = encode(&c);
        let mut mac = self.mac.clone();
        mac.update(bytes.as_bytes());
        format!(
            "{}.{}",
            URL_SAFE_NO_PAD.encode(bytes),
            URL_SAFE_NO_PAD.encode(mac.finalize().into_bytes())
        )
    }
}
