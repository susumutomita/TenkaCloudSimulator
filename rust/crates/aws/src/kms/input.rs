//! KMS HTTP input validation. Resource resolution and grant semantics run
//! after decoding, as in internal/aws/kms_http.go.
use super::{Error, Result};
use crate::{parameters::wire, unique::Unique};
use base64::{
    Engine, alphabet,
    engine::general_purpose::{GeneralPurpose, GeneralPurposeConfig},
};
use serde::{Deserialize, Deserializer, de::DeserializeSeed};
use std::collections::BTreeMap;

#[cfg(test)]
mod tests;

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields, rename_all = "PascalCase")]
pub struct Input {
    pub pending_window_in_days: i64,
    pub grantee_principal: String,
    pub operations: Vec<String>,
    pub grant_id: String,
    pub name: String,
    pub grant_tokens: Vec<String>,
    pub description: String,
    pub key_spec: String,
    pub key_usage: String,
    pub origin: String,
    pub multi_region: bool,
    pub key_id: String,
    pub alias_name: String,
    pub target_key_id: String,
    pub policy_name: String,
    pub limit: i64,
    pub marker: String,
    #[serde(deserialize_with = "binary")]
    pub plaintext: Vec<u8>,
    #[serde(deserialize_with = "binary")]
    pub ciphertext_blob: Vec<u8>,
    pub encryption_context: BTreeMap<String, String>,
    pub encryption_algorithm: String,
}

fn binary<'de, D: Deserializer<'de>>(decoder: D) -> std::result::Result<Vec<u8>, D::Error> {
    // Go's standard base64 decoder ignores CR/LF and accepts nonzero pad bits.
    const DECODE: GeneralPurpose = GeneralPurpose::new(
        &alphabet::STANDARD,
        GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
    );
    let s = String::deserialize(decoder)?;
    DECODE
        .decode(s.replace(['\r', '\n'], ""))
        .map_err(serde::de::Error::custom)
}

pub fn context(fields: &BTreeMap<String, String>) -> Result<Vec<u8>> {
    if fields.len() > 100 || fields.contains_key("") {
        return Err(Error::invalid());
    }
    let bytes = wire::encode(fields).into_bytes();
    if bytes.len() > 8192 {
        return Err(Error::invalid());
    }
    Ok(bytes)
}

fn fields(op: &str) -> Result<&'static [&'static str]> {
    Ok(match op {
        "ScheduleKeyDeletion" => &["KeyId", "PendingWindowInDays"],
        "CancelKeyDeletion" | "EnableKey" | "DisableKey" => &["KeyId"],
        "CreateKey" => &[
            "Description",
            "KeySpec",
            "KeyUsage",
            "Origin",
            "MultiRegion",
        ],
        "CreateGrant" => &["KeyId", "GranteePrincipal", "Operations", "Name"],
        "ListGrants" => &["KeyId", "Limit", "Marker", "GranteePrincipal", "GrantId"],
        "RevokeGrant" => &["KeyId", "GrantId"],
        "DescribeKey" => &["KeyId", "GrantTokens"],
        "ListKeys" => &["Limit", "Marker"],
        "GetKeyPolicy" => &["KeyId", "PolicyName"],
        "Encrypt" => &[
            "KeyId",
            "Plaintext",
            "EncryptionContext",
            "EncryptionAlgorithm",
        ],
        "Decrypt" => &[
            "KeyId",
            "CiphertextBlob",
            "EncryptionContext",
            "EncryptionAlgorithm",
        ],
        "CreateAlias" | "UpdateAlias" => &["AliasName", "TargetKeyId"],
        "DeleteAlias" => &["AliasName"],
        "ListAliases" => &["KeyId", "Limit", "Marker"],
        _ => {
            return Err(Error(
                "UnknownOperationException",
                "This KMS operation is not implemented.",
            ));
        }
    })
}

pub fn decode(data: &[u8], op: &str) -> Result<Input> {
    let allowed = fields(op)?;
    // Walk the original bytes before materializing a map. Deserializing
    // strings directly rejects invalid UTF-8 and unpaired UTF-16 escapes.
    let mut decoder = serde_json::Deserializer::from_slice(data);
    Unique::<8>(0)
        .deserialize(&mut decoder)
        .map_err(|_| Error::invalid())?;
    decoder.end().map_err(|_| Error::invalid())?;
    let wire::Fields(map) = serde_json::from_slice(data).map_err(|_| Error::invalid())?;
    for (key, value) in &map {
        if !allowed.contains(&key.as_str()) || (key != "Description" && value.get() == r#""""#) {
            return Err(Error::invalid());
        }
    }
    let mut request: Input = serde_json::from_slice(data).map_err(|_| Error::invalid())?;
    let present = |key: &str| map.iter().any(|(name, _)| name == key);
    match op {
        "ScheduleKeyDeletion" if !present("PendingWindowInDays") => {
            request.pending_window_in_days = 30
        }
        "ListKeys" if !present("Limit") => request.limit = 100,
        "ListAliases" | "ListGrants" if !present("Limit") => request.limit = 50,
        _ => {}
    }
    if !matches!(request.key_spec.as_str(), "" | "SYMMETRIC_DEFAULT")
        || !matches!(request.key_usage.as_str(), "" | "ENCRYPT_DECRYPT")
        || !matches!(request.origin.as_str(), "" | "AWS_KMS")
        || request.multi_region
        || request.description.chars().count() > 8192
        || !matches!(
            request.encryption_algorithm.as_str(),
            "" | "SYMMETRIC_DEFAULT"
        )
    {
        return Err(Error::invalid());
    }
    context(&request.encryption_context)?;
    let missing = match op {
        "CreateAlias" | "UpdateAlias" => {
            request.alias_name.is_empty() || request.target_key_id.is_empty()
        }
        "DeleteAlias" => request.alias_name.is_empty(),
        "CreateKey" | "ListKeys" | "ListAliases" | "Decrypt" => false,
        _ => request.key_id.is_empty(),
    };
    let valid = match op {
        "ScheduleKeyDeletion" => (7..=30).contains(&request.pending_window_in_days),
        "ListAliases" | "ListGrants" => (1..=100).contains(&request.limit),
        "ListKeys" => (1..=1000).contains(&request.limit),
        "Encrypt" => (1..=4096).contains(&request.plaintext.len()),
        "Decrypt" => (1..=6144).contains(&request.ciphertext_blob.len()),
        "GetKeyPolicy" => matches!(request.policy_name.as_str(), "" | "default"),
        _ => true,
    };
    if missing || !valid {
        return Err(Error::invalid());
    }
    Ok(request)
}
