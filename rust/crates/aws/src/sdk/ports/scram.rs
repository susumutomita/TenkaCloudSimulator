//! SCRAM-SHA-256 server for the local DocumentDB listener (RFC 5802, 7677).
//! Bind the challenge to a single credential issuance. The password never
//! leaves the issuing authority and policy is resolved again at each command.
use super::{Authority, Identity, OPERATOR};
use crate::sdk::Hmac256;
use base64::{Engine as _, engine::general_purpose::STANDARD};
use hmac::{KeyInit, Mac};
use sha2::{Digest, Sha256};
use tenka_sim_core::Host;

pub struct Challenge {
    identity: Option<Identity>,
    salted: [u8; 32],
    nonce: String,
    header: String,
    transcript: String,
}
fn mac(key: &[u8], input: &[u8]) -> [u8; 32] {
    let mut m = Hmac256::new_from_slice(key).expect("arbitrary HMAC key size");
    m.update(input);
    m.finalize().into_bytes().into()
}
// RFC 5802 Hi() with a pre-keyed PRF, a single SHA-256 output block.
fn hi(prf: &Hmac256, salt: &[u8]) -> [u8; 32] {
    let mut first = prf.clone();
    first.update(salt);
    first.update(&1u32.to_be_bytes());
    let mut u: [u8; 32] = first.finalize().into_bytes().into();
    let mut out = u;
    for _ in 1..4096 {
        let mut next = prf.clone();
        next.update(&u);
        u = next.finalize().into_bytes().into();
        for (b, v) in out.iter_mut().zip(u) {
            *b ^= v
        }
    }
    out
}
fn attribute<'a>(s: &'a str, k: &str) -> Option<&'a str> {
    s.split(',').find_map(|p| p.strip_prefix(k))
}
impl Authority {
    pub fn scram_start(
        &self,
        host: &dyn Host,
        seed: &[u8; 32],
        payload: &str,
    ) -> Option<(Challenge, String)> {
        let header = payload.get(..3).filter(|h| matches!(*h, "n,," | "y,,"))?;
        let bare = &payload[3..];
        let user = attribute(bare, "n=")?
            .replace("=2C", ",")
            .replace("=3D", "=");
        let client = attribute(bare, "r=").filter(|n| !n.is_empty())?;
        let mut random = [0; 24];
        host.random(&mut random).ok()?;
        let nonce = format!("{client}{}", STANDARD.encode(random));
        let salt = mac(seed, format!("salt\0{user}").as_bytes());
        let mut identity = self.port_binding(&user, None, host.unix_millis());
        let key = if user == OPERATOR {
            Some(self.2.scram.clone())
        } else {
            let sessions = self.1.lock().ok()?;
            sessions
                .get(&user)
                .filter(|c| {
                    identity.as_ref().is_some_and(|id| {
                        id.0.ptr_eq(&std::sync::Arc::downgrade(&c.binding.issuance))
                    })
                })
                .map(|c| c.binding.scram.clone())
        };
        let prf = match key {
            Some(v) if identity.is_some() => v,
            _ => {
                identity = None;
                Hmac256::new_from_slice(&mac(seed, format!("unknown\0{user}").as_bytes())).ok()?
            }
        };
        let salted = hi(&prf, &salt[..16]);
        let first = format!("r={nonce},s={},i=4096", STANDARD.encode(&salt[..16]));
        Some((
            Challenge {
                identity,
                salted,
                nonce,
                header: STANDARD.encode(header),
                transcript: format!("{bare},{first}"),
            },
            first,
        ))
    }
}
impl Challenge {
    pub fn finish(self, payload: &str) -> Option<(Identity, String)> {
        let (final_message, proof) = payload.split_once(",p=")?;
        let given = STANDARD.decode(proof).ok()?;
        let client = mac(&self.salted, b"Client Key");
        let stored = Sha256::digest(client);
        let transcript = format!("{},{final_message}", self.transcript);
        let mut expected = mac(&stored, transcript.as_bytes());
        for (v, b) in expected.iter_mut().zip(client) {
            *v ^= b
        }
        if !constant_time_eq::constant_time_eq(&expected, &given)
            || attribute(final_message, "r=")? != self.nonce
            || attribute(final_message, "c=")? != self.header
        {
            return None;
        }
        let server = mac(&self.salted, b"Server Key");
        let signature = mac(&server, transcript.as_bytes());
        Some((self.identity?, format!("v={}", STANDARD.encode(signature))))
    }
}
