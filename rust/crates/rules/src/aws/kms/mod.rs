//! KMS identifier formats and operation-specific request fields.
pub fn uuid(value: &str) -> bool {
    value.len() == 36
        && value.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            14 => b == b'4',
            19 => matches!(b, b'8' | b'9' | b'a' | b'b'),
            _ => b.is_ascii_digit() || (b'a'..=b'f').contains(&b),
        })
}

pub fn customer(name: &str) -> bool {
    name.len() <= 256
        && !name.starts_with("alias/aws/")
        && name.strip_prefix("alias/").is_some_and(|s| {
            !s.is_empty()
                && s.bytes()
                    .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'/' | b'_' | b'-'))
        })
}

pub fn fields(op: &str) -> Option<&'static [&'static str]> {
    Some(match op {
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
        _ => return None,
    })
}
