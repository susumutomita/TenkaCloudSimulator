//! The simulator envelope uses a 96-bit random nonce followed by AES-GCM
//! ciphertext and tag. Authenticate the exact Go JSON context and key ARN.
use super::*;
use aes_gcm::{
    Aes256Gcm, KeyInit,
    aead::{Aead, Payload},
};
use base64::{Engine, engine::general_purpose::STANDARD};

const FORMAT: &str = "TCSIMKMS1";
const INVALID: Error = Error(
    "InvalidCiphertextException",
    "The local ciphertext is invalid for this request.",
);
fn parse<'a>(region: &str, blob: &'a [u8]) -> Result<(&'a str, &'a [u8])> {
    let tail = blob.strip_prefix(FORMAT.as_bytes()).ok_or(INVALID)?;
    let (&n, tail) = tail.split_first().ok_or(INVALID)?;
    if n as usize != region.len()
        || !tail.starts_with(region.as_bytes())
        || tail.len() < region.len() + 36 + 29
        || blob.len() > 6144
    {
        return Err(INVALID);
    }
    let (key, encrypted) = tail[region.len()..].split_at(36);
    let id = std::str::from_utf8(key).map_err(|_| INVALID)?;
    if !store::uuid(id) {
        return Err(INVALID);
    }
    Ok((id, encrypted))
}
fn apply(
    tx: &rusqlite::Transaction<'_>,
    host: &dyn Host,
    region: &str,
    id: &str,
    input: &Input,
    encrypted: Option<&[u8]>,
) -> Result<Value> {
    let key = store::read(tx, region, id)?;
    match key.state.as_str() {
        "PendingDeletion" => return Err(store::invalid_state()),
        "Enabled" => (),
        _ => return Err(Error("DisabledException", "KMS key is disabled.")),
    }
    let arn = store::arn(region, id);
    #[derive(serde::Serialize)]
    #[serde(rename_all = "PascalCase")]
    struct Metadata<'a> {
        format: &'a str,
        region: &'a str,
        key: &'a str,
        context: &'a std::collections::BTreeMap<String, String>,
    }
    let meta = wire::encode(&Metadata {
        format: FORMAT,
        region,
        key: &arn,
        context: &input.encryption_context,
    });
    let aad = meta.as_bytes();
    let cipher = Aes256Gcm::new_from_slice(&key.material).map_err(|_| Error::internal())?;
    if let Some(bytes) = encrypted {
        let (nonce, msg) = bytes.split_first_chunk::<12>().ok_or(INVALID)?;
        let plaintext = cipher
            .decrypt(&(*nonce).into(), Payload { msg, aad })
            .map_err(|_| INVALID)?;
        if !(1..=4096).contains(&plaintext.len()) {
            return Err(INVALID);
        }
        return Ok(
            json!({"Plaintext":STANDARD.encode(plaintext),"KeyId":arn,"EncryptionAlgorithm":"SYMMETRIC_DEFAULT"}),
        );
    }
    if key.encryptions >= store::MAX_ENCRYPTIONS {
        return Err(Error(
            "LimitExceededException",
            "Local key encryption limit reached.",
        ));
    }
    let mut nonce = [0u8; 12];
    host.random(&mut nonce).map_err(|_| Error::internal())?;
    let ciphertext = cipher
        .encrypt(
            &nonce.into(),
            Payload {
                msg: &input.plaintext,
                aad,
            },
        )
        .map_err(|_| Error::internal())?;
    let blob = [
        FORMAT.as_bytes(),
        &[region.len() as u8],
        region.as_bytes(),
        id.as_bytes(),
        &nonce,
        &ciphertext,
    ]
    .concat();
    store::require_one(tx.execute(
        "UPDATE aws_kms_keys SET encryptions=encryptions+1 WHERE region=? AND key_id=?",
        [region, id],
    )?)?;
    Ok(
        json!({"CiphertextBlob":STANDARD.encode(blob),"KeyId":arn,"EncryptionAlgorithm":"SYMMETRIC_DEFAULT"}),
    )
}

fn check_selected(blob: Option<(&str, &[u8])>, id: &str) -> Result<()> {
    if blob.is_some_and(|(selected, _)| selected != id) {
        return Err(Error(
            "IncorrectKeyException",
            "The specified key does not match this ciphertext.",
        ));
    }
    Ok(())
}

pub fn run(
    db: &mut Connection,
    host: &dyn Host,
    region: &str,
    op: &str,
    input: &Input,
    allow: &mut dyn FnMut(&str, &str) -> bool,
) -> Result<Value> {
    let alias = aliases::selected(&input.key_id);
    let action = format!("kms:{op}");
    let tx;
    let id;
    let blob;
    if alias {
        tx = store::begin(db, host)?;
        aliases::init(&tx, host, region)?;
        blob = (op == "Decrypt")
            .then(|| parse(region, &input.ciphertext_blob))
            .transpose()?;
        id = aliases::crypto_key(&tx, region, &input.key_id)?;
        aliases::authorize(&action, &store::arn(region, &id), allow)?;
        check_selected(blob, &id)?;
    } else {
        id = if op == "Decrypt" && input.key_id.is_empty() {
            parse(region, &input.ciphertext_blob)?.0
        } else {
            store::id(region, &input.key_id)?
        }
        .to_owned();
        if !allow(&action, &store::arn(region, &id)) {
            return Err(Error("AccessDeniedException", "KMS permission denied."));
        }
        blob = (op == "Decrypt")
            .then(|| parse(region, &input.ciphertext_blob))
            .transpose()?;
        // Starting a key transaction can commit expiration. A concrete
        // key mismatch must fail before that boundary.
        check_selected(blob, &id)?;
        tx = store::begin(db, host)?;
    }
    let result = apply(&tx, host, region, &id, input, blob.map(|(_, bytes)| bytes))?;
    tx.commit()?;
    Ok(result)
}
