//! KMS JSON 1.1. Capture the caller's IAM policy once, before choosing a
//! target. Only a verified role session may exercise a DescribeKey grant.
use crate::{
    sdk::{Session, Verified},
    shared::wire,
};
use http::{Request, Response};
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::{aws::REGIONS, sdk::Service};
mod aliases;
mod crypto;
mod grants;
mod input;
pub(crate) mod store;
use input::Input;
type Result<T> = std::result::Result<T, Error>;
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) struct Error(&'static str, &'static str);
impl Error {
    fn invalid() -> Self {
        Self(
            "ValidationException",
            "Invalid or unsupported KMS request fields.",
        )
    }
    fn internal() -> Self {
        Self("KMSInternalException", "Local KMS state operation failed.")
    }
    fn denied() -> Self {
        Self(
            "AccessDeniedException",
            "The caller cannot describe this KMS key.",
        )
    }
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::internal()
    }
}
const MEDIA: &str = "application/x-amz-json-1.1";
type Http = Request<Vec<u8>>;
fn header<'a>(r: &'a Http, name: &str) -> &'a str {
    r.headers()
        .get(name)
        .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
}
pub fn matches(r: &Http) -> bool {
    header(r, "x-amz-target").starts_with("TrentService.")
        || header(r, "x-simulator-service") == "kms"
        || r.headers().get_all("authorization").iter().any(|v| {
            v.to_str()
                .ok()
                .and_then(|s| s.split_once("Credential="))
                .and_then(|(_, s)| s.split('/').nth(3))
                == Some("kms")
        })
}
fn region(r: &Http) -> Result<&str> {
    let mut region = header(r, "x-simulator-region");
    if !matches!(header(r, "x-simulator-service"), "" | "kms")
        || !header(r, "x-amz-security-token").is_empty()
    {
        return Err(Error::invalid());
    }
    let auth = header(r, "authorization");
    if !auth.is_empty() {
        let denied = Error(
            "AccessDeniedException",
            "Use unsigned requests or dummy TCSIM credentials for KMS.",
        );
        let (_, scope) = auth.split_once("Credential=").ok_or(denied)?;
        let parts: Vec<_> = scope.splitn(5, '/').collect();
        if !auth.starts_with("AWS4-HMAC-SHA256 ")
            || parts.len() != 5
            || !parts[0].starts_with("TCSIM")
            || parts[1].is_empty()
            || parts[3] != "kms"
            || !parts[4].starts_with("aws4_request,")
        {
            return Err(denied);
        }
        if !region.is_empty() && region != parts[2] {
            return Err(Error::invalid());
        }
        region = parts[2];
    }
    if region.is_empty() {
        region = "us-east-1"
    }
    REGIONS
        .contains(&region)
        .then_some(region)
        .ok_or_else(Error::invalid)
}
fn request(r: &Http) -> Result<(&str, Input)> {
    let op = header(r, "x-amz-target")
        .strip_prefix("TrentService.")
        .ok_or_else(Error::invalid)?;
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|q| !q.is_empty())
        || ["x-amz-target", "content-type"]
            .iter()
            .any(|k| r.headers().get_all(*k).iter().count() != 1)
        || !tenka_sim_rules::logs::media_parameters(header(r, "content-type"), MEDIA).is_some_and(
            |p| {
                p.iter()
                    .all(|(k, v)| k == "charset" && v.eq_ignore_ascii_case("utf-8"))
            },
        )
        || r.body().len() > 64 << 10
    {
        return Err(Error::invalid());
    }
    Ok((op, input::decode(r.body(), op)?))
}
fn describe(
    db: &mut Connection,
    host: &dyn Host,
    session: &Session,
    region: &str,
    input: &Input,
    decision: &mut Option<Decision>,
) -> Result<Value> {
    let id = store::id(region, &input.key_id)?;
    let tx = store::begin(db, host)?;
    *decision = Some(Decision::ImplicitDeny);
    let (role, name) = session
        .user_id()
        .split_once(':')
        .ok_or_else(Error::denied)?;
    if name.is_empty() || role.is_empty() || session.expires() <= host.unix_millis() {
        return Err(Error::denied());
    }
    let policy = session.checked_snapshot(&tx).map_err(|e| match e {
        tenka_sim_rules::sdk::s3::Error::Key => Error::denied(),
        _ => Error::internal(),
    })?;
    let d = policy.decision("kms:DescribeKey", &store::arn(region, id));
    if d == Decision::ExplicitDeny {
        *decision = Some(d);
        return Err(Error::denied());
    }
    // STS can also issue sessions for legacy CloudFormation roles. KMS
    // requires the active native IAM role, even with an explicit allow.
    let current = crate::roles::get(&tx, session.name()).map_err(|e| {
        if e.code == "NoSuchEntity" {
            Error::denied()
        } else {
            Error::internal()
        }
    })?;
    if current.id != role
        || !matches!(d, Decision::Allowed | Decision::ImplicitDeny)
        || !grants::allows(
            &tx,
            region,
            id,
            role,
            &input.grant_tokens,
            d == Decision::ImplicitDeny,
        )?
    {
        return Err(Error::denied());
    }
    *decision = Some(Decision::Allowed);
    let key = store::read(&tx, region, id)?;
    tx.commit()?;
    Ok(json!({"KeyMetadata":key.metadata(region)}))
}
fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    r: &Http,
    decision: &mut Option<Decision>,
) -> Result<Value> {
    let region = region(r)?;
    if let Some(session) = r.extensions().get::<Session>() {
        if !r
            .extensions()
            .get::<Verified>()
            .is_some_and(|v| v.service() == Service::Kms && v.role().is_some())
        {
            return Err(Error::denied());
        }
        let (op, input) = request(r)?;
        if op != "DescribeKey" {
            return Err(Error::denied());
        }
        return describe(db, host, session, region, &input, decision);
    }
    let policy = Identities::snapshot_in(db, principal).map_err(|_| Error::internal())?;
    if principal != ADMINISTRATOR && policy.policy().is_none() {
        return Err(Error(
            "AccessDeniedException",
            "KMS identity is unavailable.",
        ));
    }
    let (op, input) = request(r)?;
    let mut allow = |action: &str, resource: &str| {
        let d = policy.decision(action, resource);
        *decision = Some(d);
        d == Decision::Allowed
    };
    match op {
        "CreateGrant" | "ListGrants" | "RevokeGrant" => {
            let id = store::id(region, &input.key_id)?;
            if !allow(&format!("kms:{op}"), &store::arn(region, id)) {
                return Err(Error(
                    "AccessDeniedException",
                    "The caller cannot manage grants on this KMS key.",
                ));
            }
            let tx = store::begin(db, host)?;
            let result = grants::run(&tx, host, region, id, op, &input)?;
            tx.commit()?;
            Ok(result)
        }
        "DescribeKey" if !input.grant_tokens.is_empty() => Err(Error::invalid()),
        "CreateAlias" | "UpdateAlias" | "DeleteAlias" | "ListAliases" => {
            aliases::run(db, host, region, op, &input, &mut allow)
        }
        "Encrypt" | "Decrypt" => crypto::run(db, host, region, op, &input, &mut allow),
        _ => {
            let resource = if matches!(op, "CreateKey" | "ListKeys") {
                "*".into()
            } else {
                store::arn(region, store::id(region, &input.key_id)?)
            };
            if !allow(&format!("kms:{op}"), &resource) {
                return Err(Error("AccessDeniedException", "KMS permission denied."));
            }
            store::run(db, host, region, op, &input)
        }
    }
}
/// A customer managed key for another local service, in its transaction: the
/// ARN and whether it is enabled. A text that names no key of the Region has
/// none, and the error is that of a damaged key.
pub fn customer_key(
    db: &Connection,
    region: &str,
    key: &str,
) -> std::result::Result<Option<(String, bool)>, &'static str> {
    let Ok(id) = store::id(region, key) else {
        return Ok(None);
    };
    match store::read(db, region, id) {
        Ok(key) => Ok(Some((store::arn(region, id), key.state == "Enabled"))),
        Err(Error("NotFoundException", _)) => Ok(None),
        Err(Error(_, message)) => Err(message),
    }
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    r: &Http,
) -> Response<Vec<u8>> {
    let mut decision = None;
    let result = dispatch(db, host, principal, r, &mut decision);
    let mut reply = Response::builder().header("content-type", MEDIA);
    if let Some(d) = decision {
        reply = reply.header("x-simulator-iam-decision", d.as_str());
    }
    let value = match result {
        Ok(v) => v,
        Err(Error(code, message)) => {
            let status = match code {
                "AccessDeniedException" => 403,
                "UnknownOperationException" => 501,
                "KMSInternalException" => 500,
                _ => 400,
            };
            reply = reply.status(status).header("x-amzn-errortype", code);
            json!({"__type":code,"message":message})
        }
    };
    let body = if value.is_null() {
        Vec::new()
    } else {
        (wire::encode(&value) + "\n").into_bytes()
    };
    reply.body(body).unwrap()
}

pub fn capabilities() -> Value {
    json!({
      "operations": [
        "CreateKey",
        "DescribeKey",
        "ListKeys",
        "EnableKey",
        "DisableKey",
        "GetKeyPolicy",
        "Encrypt",
        "Decrypt",
        "CreateAlias",
        "ListAliases",
        "UpdateAlias",
        "DeleteAlias",
        "CreateGrant",
        "ListGrants",
        "RevokeGrant",
        "ScheduleKeyDeletion",
        "CancelKeyDeletion"
      ],
      "protocol": "JSON 1.1 (X-Amz-Target TrentService.*)",
      "keySpecs": [
        "SYMMETRIC_DEFAULT"
      ],
      "keyStates": [
        "Enabled",
        "Disabled",
        "PendingDeletion"
      ],
      "keyLimit": 1000,
      "requestBytes": 65536,
      "plaintextBytes": 4096,
      "ciphertextBytes": 6144,
      "encryptionContextEntries": 100,
      "encryptionContextBytes": 8192,
      "descriptionCharacters": 8192,
      "ciphertextFormat": "local TCSIMKMS1; incompatible with AWS KMS",
      "keyMaterialStorage": "raw provider SQLite; not an HSM or at-rest encryption guarantee",
      "policy": "immutable default delegation through local identity policies",
      "aliasTypes": [
        "customer"
      ],
      "aliasLimit": 1000,
      "aliasesPerKey": 50,
      "aliasNameCharacters": 256,
      "aliasListDefault": 50,
      "aliasListMaximum": 100,
      "aliasCryptoIdentifiers": [
        "Encrypt",
        "Decrypt"
      ],
      "aliasTargets": "same-region/account concrete key UUID or ARN; Enabled/Disabled",
      "aliasPaging": "opaque persisted HMAC marker bound to region/filter/limit/revision; stale markers fail",
      "aliasConsistency": "immediate local SQLite; expiration removes remaining aliases targeting the key",
      "grantOperations": [
        "DescribeKey"
      ],
      "grantGrantee": "verified existing local IAM role generation",
      "unsupported": [
        "AWS-managed/predefined aliases",
        "alias-based policy conditions",
        "alias identifiers for DescribeKey/EnableKey/DisableKey/GetKeyPolicy",
        "RetireGrant and other grant operations or grantee types",
        "multi-Region key deletion and immediate operator deletion",
        "rotation",
        "custom key policies",
        "asymmetric/HMAC/data keys",
        "CloudFormation and other-service encryption integration"
      ]
    })
}
