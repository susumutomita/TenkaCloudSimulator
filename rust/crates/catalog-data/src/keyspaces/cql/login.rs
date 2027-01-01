//! Signs a client in: with SASL PLAIN, or with the two messages of the SigV4
//! plugin of Amazon Keyspaces.
//! https://github.com/aws/aws-sigv4-auth-cassandra-python-driver-plugin
use super::{Place, clock};
use std::{collections::BTreeMap, fmt::Write};

const OLDEST: i128 = 15 * 60 * 1_000_000_000;
const EARLIEST: i128 = -5 * 60 * 1_000_000_000;

/// What a client shows to sign in.
pub enum Proof<'m> {
    Password { user: String, password: &'m [u8] },
    Signature(Signed<'m>),
}
/// The plugin signs a time with milliseconds, so this is no signature of a
/// request. A session token in the answer is not compared.
pub struct Signed<'m> {
    pub access_key: &'m str,
    pub scope: String,
    pub time: &'m str,
    pub request: String,
    pub signature: &'m str,
}

pub fn password(answer: &[u8]) -> Option<Proof<'_>> {
    let parts = answer.split(|byte| *byte == 0).collect::<Vec<_>>();
    match parts.as_slice() {
        [[], user, password] if !user.is_empty() => Some(Proof::Password {
            user: String::from_utf8_lossy(user).into_owned(),
            password,
        }),
        _ => None,
    }
}

/// What the plugin signed for this nonce.
pub fn signature<'m>(answer: &'m [u8], nonce: &str, place: &Place, now: i128) -> Option<Proof<'m>> {
    let fields = std::str::from_utf8(answer)
        .ok()?
        .split(',')
        .map(|field| field.split_once('=').unwrap_or((field, "")))
        .collect::<BTreeMap<_, _>>();
    let field = |name| fields.get(name).copied().unwrap_or_default();
    let (access_key, time) = (field("access_key"), field("amzdate"));
    let (signed, day) = clock::signed(time)?;
    if !(EARLIEST..=OLDEST).contains(&(now - signed)) {
        return None;
    }
    let scope = format!("{day}/{}/cassandra/aws4_request", place.region);
    let request = format!(
        "PUT\n/authenticate\nX-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential={}&X-Amz-Date={}&X-Amz-Expires=900\nhost:cassandra\n\nhost\n{}",
        escape(&format!("{access_key}/{scope}")),
        escape(time),
        hex(&sha2::Digest::finalize(
            <sha2::Sha256 as sha2::Digest>::new_with_prefix(nonce)
        ))
    );
    Some(Proof::Signature(Signed {
        access_key,
        scope,
        time,
        request,
        signature: field("signature"),
    }))
}

pub fn hex(bytes: &[u8]) -> String {
    bytes.iter().fold(String::new(), |mut text, byte| {
        let _ = write!(text, "{byte:02x}");
        text
    })
}

/// A text as a value of a query.
fn escape(text: &str) -> String {
    let mut out = String::new();
    for byte in text.bytes() {
        match byte {
            b'a'..=b'z' | b'A'..=b'Z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => {
                out.push(byte.into());
            }
            b' ' => out.push('+'),
            _ => {
                let _ = write!(out, "%{byte:02X}");
            }
        }
    }
    out
}
