//! Go NewGCMWithRandomNonce wire format: nonce, encrypted payload, tag.
use super::*;
use aes_gcm::{
    Aes256Gcm, KeyInit,
    aead::{Aead, Payload},
};
use base64::engine::general_purpose::STANDARD;

fn aad(region: &str, name: &str, version: i64) -> String {
    format!(
        "TCSIM-SSM-1\0{}\0{name}\0{version}",
        rules::arn(region, name)
    )
}
pub(super) fn seal(
    host: &dyn Host,
    key: Option<&[u8; 32]>,
    region: &str,
    name: &str,
    version: i64,
    value: &str,
) -> Result<String> {
    let cipher = Aes256Gcm::new(key.ok_or_else(Failure::internal)?.into());
    let mut nonce = [0u8; 12];
    host.random(&mut nonce).map_err(|_| Failure::internal())?;
    let mut blob = nonce.to_vec();
    let ciphertext = cipher
        .encrypt(
            &nonce.into(),
            Payload {
                msg: value.as_bytes(),
                aad: aad(region, name, version).as_bytes(),
            },
        )
        .map_err(|_| Failure::internal())?;
    blob.extend(ciphertext);
    Ok(STANDARD.encode(blob))
}
pub(super) fn open(
    key: Option<&[u8; 32]>,
    region: &str,
    name: &str,
    version: i64,
    value: &str,
) -> Option<String> {
    if value.len() > (4096usize + 28).div_ceil(3) * 4 {
        return None;
    }
    let cipher = Aes256Gcm::new(key?.into());
    let blob = STANDARD.decode(value.replace(['\r', '\n'], "")).ok()?;
    if blob.len() <= 28 {
        return None;
    }
    let (nonce, msg) = blob.split_at(12);
    let nonce: [u8; 12] = nonce.try_into().ok()?;
    let bytes = cipher
        .decrypt(
            &nonce.into(),
            Payload {
                msg,
                aad: aad(region, name, version).as_bytes(),
            },
        )
        .ok()?;
    String::from_utf8(bytes).ok()
}

pub fn check_key(db: &Connection, key: Option<&[u8; 32]>) -> std::result::Result<(), &'static str> {
    const INVALID: &str = "secure parameter state requires its original private SSM key";
    let mut statement = db
        .prepare(
            "SELECT region,name,version,value FROM aws_ssm_parameters WHERE type='SecureString'",
        )
        .map_err(|_| INVALID)?;
    let valid = statement
        .query_map([], |row| {
            Ok(open(
                key,
                &row.get::<_, String>(0)?,
                &row.get::<_, String>(1)?,
                row.get(2)?,
                &row.get::<_, String>(3)?,
            )
            .is_some())
        })
        .map_err(|_| INVALID)?;
    for row in valid {
        if !row.map_err(|_| INVALID)? {
            return Err(INVALID);
        }
    }
    Ok(())
}
