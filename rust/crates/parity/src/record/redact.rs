//! Redact the synthetic fixture fields before serialization. Keep JSON number
//! spellings, whitespace and duplicate fields intact for the comparison.
use std::sync::{LazyLock, OnceLock};

use anyhow::{Result, ensure};
use base64::prelude::*;
use regex::{Captures, Regex};
use serde::Serialize;
use sha2::{Digest, Sha256};

#[derive(serde::Deserialize, Serialize)]
#[serde(untagged)]
pub(super) enum Bytes {
    Text(String),
    Binary { base64: String },
}

// Match repeated synthetic fields across launches of this e2e only.
// The random prefix is never stored with the records.
static SALT: OnceLock<String> = OnceLock::new();
pub(super) fn init(salt: String) -> Result<()> {
    ensure!(
        !salt.is_empty() && SALT.set(salt).is_ok(),
        "invalid recording salt"
    );
    Ok(())
}

pub(super) fn marker(value: &[u8]) -> String {
    #[cfg(test)]
    SALT.get_or_init(|| "test".into());
    let salt = SALT.get().expect("recording salt");
    let id = Sha256::new()
        .chain_update(salt.as_bytes())
        .chain_update(value)
        .finalize();
    format!("[redacted:{id:x}]")
}

fn sensitive(name: &str) -> bool {
    let name = name.to_ascii_lowercase().replace(['-', '_'], "");
    name.ends_with("token")
        || name.ends_with("password")
        || name.ends_with("passphrase")
        || name.ends_with("privatekey")
        || name.ends_with("secret")
        || name.ends_with("accesskey")
        || name.ends_with("secretkey")
        || name.ends_with("accesskeyid")
        || name.ends_with("apikey")
        || name.ends_with("signature")
        || name.ends_with("encryptioncustomerkey")
        || matches!(
            name.as_str(),
            "credential"
                | "xamzcredential"
                | "cookie"
                | "setcookie"
                | "authorization"
                | "proxyauthorization"
                | "secretstring"
                | "secretbinary"
        )
}

pub(super) fn column(table: &str, name: &str) -> bool {
    sensitive(name)
        || matches!(
            name,
            "pkcs8" | "material" | "cursor_key" | "signing_key" | "page_key"
        )
        || (name == "key" && (table.ends_with("_key") || table.ends_with("_authority")))
        || (table == "aws_iam_access_keys" && name == "key_id")
        || (name == "data"
            && matches!(
                table,
                "gcp_secret_values" | "gcp_parameter_values" | "gcp_ca_keys" | "gcp_kms_material"
            ))
        || (table == "aws_secret_versions" && name == "value")
}

static SCOPE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^[0-9]{8}/[a-z0-9-]+/[a-z0-9-]+/aws4_request, SignedHeaders=[a-z0-9;-]+$").unwrap()
});

pub(super) fn header(name: &str, value: &[u8]) -> Bytes {
    if name.eq_ignore_ascii_case("authorization")
        && let Ok(auth) = std::str::from_utf8(value)
        && let Some(rest) = auth.strip_prefix("AWS4-HMAC-SHA256 Credential=")
        && let Some((key, suffix)) = rest.split_once('/')
        && let Some((scope, _)) = suffix.split_once(", Signature=")
        && SCOPE.is_match(scope)
    {
        // Replay needs the region, signing service and list of signed headers.
        return Bytes::Text(format!(
            "AWS4-HMAC-SHA256 Credential={}/{scope}, Signature=[redacted]",
            marker(key.as_bytes())
        ));
    }
    if sensitive(name) && !value.is_empty() {
        return Bytes::Text(marker(value));
    }
    match std::str::from_utf8(value) {
        Ok(text) => Bytes::Text(target(text)),
        Err(_) => Bytes::Binary {
            base64: BASE64_STANDARD.encode(value),
        },
    }
}

static PARAM: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"(^|[?&])([a-zA-Z0-9_.-]+)=([^&\s]+)").unwrap());
pub(super) fn target(value: &str) -> String {
    PARAM
        .replace_all(value, |c: &Captures| {
            if sensitive(&c[2]) {
                format!("{}{}={}", &c[1], &c[2], marker(c[3].as_bytes()))
            } else {
                c[0].into()
            }
        })
        .into_owned()
}

static PAIR: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r#""((?:[^"\\]|\\.)*)"\s*:\s*"((?:[^"\\]|\\.)*)""#).unwrap());
static XML: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"<([A-Za-z0-9_.-]+)>([^<]+)</").unwrap());

#[derive(Clone, Copy)]
pub(super) enum Payload {
    Ordinary,
    Ssm,
    VaultSecret,
    VaultKey,
    GcpSecret,
    Inference,
}

impl Payload {
    pub(super) fn for_target(method: &str, target: &str, operation: Option<&[u8]>) -> Self {
        let path = target
            .split('?')
            .next()
            .unwrap_or_default()
            .to_ascii_lowercase();
        if path.starts_with("/_simulator/providers/gcp/secretmanager/")
            || path.starts_with("/_simulator/providers/gcp/parametermanager/")
        {
            return Self::GcpSecret;
        }
        if let Some(vault) = path.strip_prefix("/_simulator/providers/azure-keyvault/") {
            return match vault.split('/').nth(1) {
                Some("secrets" | "deletedsecrets") => Self::VaultSecret,
                Some("keys" | "deletedkeys") => Self::VaultKey,
                _ => Self::Ordinary,
            };
        }
        let aws = path
            .strip_prefix("/_simulator/providers/aws")
            .unwrap_or(&path);
        // Q Business ChatSync (?sync) keeps both sides of a conversation
        // request-local. Drop the full payload, including retrieved context.
        let chat = aws.starts_with("/applications/")
            && aws.trim_end_matches('/').ends_with("/conversations");
        if method == "POST" && (aws.starts_with("/model/") || aws == "/v1/messages" || chat) {
            return Self::Inference;
        }
        if matches!(
            operation,
            Some(
                b"AmazonSSM.PutParameter"
                    | b"AmazonSSM.GetParameter"
                    | b"AmazonSSM.GetParameters"
                    | b"AmazonSSM.GetParametersByPath"
                    | b"AmazonSSM.GetParameterHistory"
            )
        ) {
            return Self::Ssm;
        }
        Self::Ordinary
    }

    fn protects(self, key: &str) -> bool {
        sensitive(key)
            || match self {
                Self::GcpSecret => {
                    key.eq_ignore_ascii_case("data") || key.eq_ignore_ascii_case("renderedPayload")
                }
                Self::VaultSecret => key.eq_ignore_ascii_case("value"),
                // Private fields of imported JSON Web Keys, and wrap/unwrap data.
                Self::VaultKey => matches!(
                    key.to_ascii_lowercase().as_str(),
                    "d" | "p" | "q" | "dp" | "dq" | "qi" | "k" | "value"
                ),
                _ => false,
            }
    }

    pub(super) fn clean(self, data: &[u8]) -> Result<Bytes> {
        if matches!(self, Self::Inference) && !data.is_empty() {
            return Ok(Bytes::Text("[redacted:inference]".into()));
        }
        let Ok(text) = std::str::from_utf8(data) else {
            ensure!(
                !data
                    .windows(b"PRIVATE KEY-----".len())
                    .any(|w| w == b"PRIVATE KEY-----"),
                "unclassified private key in binary fixture"
            );
            return Ok(Bytes::Binary {
                base64: BASE64_STANDARD.encode(data),
            });
        };
        let plain = matches!(self, Self::Ssm).then(|| plain_ssm_values(text));
        let clean = match text.trim_start().as_bytes().first() {
            Some(b'{' | b'[') => PAIR
                .replace_all(text, |c: &Captures| {
                    let name = &c[1];
                    let decoded;
                    let key = if name.contains('\\') {
                        decoded = serde_json::from_str::<String>(&format!("\"{name}\""))
                            .unwrap_or_default();
                        &decoded
                    } else {
                        name
                    };
                    let parameter = key.eq_ignore_ascii_case("Value")
                        && plain.as_ref().is_some_and(|values| {
                            let span = c.get(2).unwrap();
                            let quoted = &text[span.start() - 1..span.end() + 1];
                            !values.iter().any(|value| std::ptr::eq(*value, quoted))
                        });
                    if (parameter || self.protects(key) || c[2].contains("PRIVATE KEY-----"))
                        && !c[2].is_empty()
                    {
                        let prefix = c.get(2).unwrap().start() - c.get(0).unwrap().start();
                        format!("{}{}\"", &c[0][..prefix], marker(c[2].as_bytes()))
                    } else {
                        c[0].to_owned()
                    }
                })
                .into_owned(),
            Some(b'<') => XML
                .replace_all(text, |c: &Captures| {
                    if sensitive(&c[1]) {
                        format!("<{}>{}</", &c[1], marker(c[2].as_bytes()))
                    } else {
                        c[0].into()
                    }
                })
                .into_owned(),
            _ => target(text),
        };
        ensure!(
            !clean.contains("PRIVATE KEY-----"),
            "unclassified private key in fixture"
        );
        Ok(Bytes::Text(clean))
    }
}

// A batch can mix plain and secure parameters. Borrow the exact JSON spans so
// the order and spelling of unrelated fields survive. An untyped overwrite
// inherits the old parameter type, so only explicitly plain values can stay.
fn plain_ssm_values(text: &str) -> Vec<&str> {
    #[derive(serde::Deserialize)]
    #[serde(rename_all = "PascalCase")]
    struct Parameter<'a> {
        #[serde(rename = "Type")]
        kind: Option<String>,
        #[serde(borrow)]
        value: Option<&'a serde_json::value::RawValue>,
    }
    #[derive(serde::Deserialize)]
    #[serde(rename_all = "PascalCase")]
    struct Response<'a> {
        #[serde(borrow)]
        parameter: Option<Parameter<'a>>,
        #[serde(borrow, default)]
        parameters: Vec<Parameter<'a>>,
    }
    let Ok(root) = serde_json::from_str::<Parameter>(text) else {
        return vec![];
    };
    let Ok(response) = serde_json::from_str::<Response>(text) else {
        return vec![];
    };
    std::iter::once(root)
        .chain(response.parameter)
        .chain(response.parameters)
        .filter(|p| matches!(p.kind.as_deref(), Some("String" | "StringList")))
        .filter_map(|p| p.value.map(|v| v.get()))
        .collect()
}

#[test]
fn markers_link_fixture_tokens_without_rewriting_other_values() -> Result<()> {
    let item = Payload::Ordinary.clean(
        br#"{"n":1.0,"Access\u0054oken":"abc","PrivateKey":"def","nested":[{"Passphrase":"ghi"}]}"#,
    )?;
    let Bytes::Text(text) = item else {
        unreachable!()
    };
    assert!(text.contains("\"n\":1.0"));
    let json: serde_json::Value = serde_json::from_str(&text)?;
    assert_eq!(
        json["AccessToken"],
        serde_json::to_value(header("X-Simulator-Token", b"abc"))?
    );
    assert_eq!(json["PrivateKey"], marker(b"def"));
    assert_eq!(json["nested"][0]["Passphrase"], marker(b"ghi"));
    assert!(!target("/?X-Amz-Credential=example&x=2").contains("example"));
    assert!(column("aws_acm_certificates", "pkcs8"));
    assert!(column("aws_cloudtrail_events", "access_key"));
    Ok(())
}
