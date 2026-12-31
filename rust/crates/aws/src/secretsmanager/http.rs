//! Service entry point after authentication and SDK verification. Authority
//! always comes from the selected principal supplied by the trusted ingress.
pub use super::list::initialize;
use super::{Error, Policy, REGIONS, ResultOf, list, metadata_request, resolve, versions};
use ::http::{Request, Response};
use rusqlite::{Connection, TransactionBehavior};
use serde::Deserialize;
use serde_json::{Value, json};
use tenka_sim_core::{
    Host,
    policy::{Decision, Identities},
};
type Http = Request<Vec<u8>>;
const MEDIA: &str = "application/x-amz-json-1.1";
fn header<'a>(r: &'a Http, name: &str) -> ResultOf<&'a str> {
    let mut values = r.headers().get_all(name).iter();
    let value = values
        .next()
        .map_or(Ok(""), |v| v.to_str().map_err(|_| Error::InvalidParameter))?;
    if values.next().is_some() {
        return Err(Error::InvalidParameter);
    }
    Ok(value)
}
fn region(r: &Http) -> ResultOf<&str> {
    let mut region = header(r, "x-simulator-region")?;
    let auth = header(r, "authorization")?;
    if !auth.is_empty() {
        let scope = auth
            .strip_prefix("AWS4-HMAC-SHA256 ")
            .and_then(|s| s.split_once("Credential="))
            .map(|(_, s)| s.split(',').next().unwrap_or_default())
            .ok_or(Error::Credentials)?;
        let parts: Vec<_> = scope.split('/').collect();
        if parts.len() != 5
            || !parts[0].starts_with("TCSIM")
            || parts[3] != "secretsmanager"
            || parts[4] != "aws4_request"
        {
            return Err(Error::Credentials);
        }
        if !region.is_empty() && region != parts[2] {
            return Err(Error::InvalidParameter);
        }
        region = parts[2];
    }
    if region.is_empty() {
        region = "us-east-1"
    }
    if !REGIONS.contains(&region)
        || r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|s| !s.is_empty())
        || !tenka_sim_rules::logs::media_type(header(r, "content-type")?)
        || !matches!(header(r, "x-simulator-service")?, "" | "secretsmanager")
        || !header(r, "x-amz-security-token")?.is_empty()
    {
        return Err(Error::InvalidParameter);
    }
    Ok(region)
}

#[derive(Default, Deserialize)]
#[serde(default, deny_unknown_fields, rename_all = "PascalCase")]
struct Input {
    name: String,
    description: String,
    client_request_token: String,
    secret_string: String,
    secret_id: String,
    version_id: Option<String>,
    version_stage: Option<String>,
    version_stages: Option<Vec<String>>,
    move_to_version_id: String,
    remove_from_version_id: Option<String>,
    max_results: Option<usize>,
    next_token: Option<String>,
    sort_by: Option<String>,
    sort_order: Option<String>,
    include_deprecated: bool,
}
fn input(op: &str, data: &[u8]) -> ResultOf<Input> {
    let allowed: &[&str] = match op {
        "CreateSecret" => &["Name", "Description", "ClientRequestToken", "SecretString"],
        "DescribeSecret" => &["SecretId"],
        "PutSecretValue" => &[
            "SecretId",
            "ClientRequestToken",
            "SecretString",
            "VersionStages",
        ],
        "GetSecretValue" => &["SecretId", "VersionId", "VersionStage"],
        "UpdateSecretVersionStage" => &[
            "SecretId",
            "VersionStage",
            "MoveToVersionId",
            "RemoveFromVersionId",
        ],
        "ListSecrets" => &["MaxResults", "NextToken", "SortBy", "SortOrder"],
        "ListSecretVersionIds" => &["SecretId", "MaxResults", "NextToken", "IncludeDeprecated"],
        _ => return Err(Error::UnknownOperation),
    };
    if data.len() > 512 << 10 {
        return Err(Error::InvalidParameter);
    }
    // Use RawValue so the field-name check never creates another value DTO.
    let raw: std::collections::BTreeMap<String, &serde_json::value::RawValue> =
        serde_json::from_slice(data).map_err(|_| Error::InvalidParameter)?;
    if raw
        .iter()
        .any(|(k, v)| !allowed.contains(&k.as_str()) || v.get() == "null")
    {
        return Err(Error::InvalidParameter);
    }
    // Deriving the struct from the original bytes rejects duplicate keys.
    let q: Input = serde_json::from_slice(data).map_err(|_| Error::InvalidParameter)?;
    if q.version_id.as_deref().is_some_and(|s| !versions::token(s))
        || q.remove_from_version_id
            .as_deref()
            .is_some_and(|s| !versions::token(s))
        || q.version_stages
            .as_ref()
            .is_some_and(|v| v.as_slice() != [versions::CURRENT])
        || !matches!(
            q.version_stage.as_deref(),
            None | Some(versions::CURRENT | versions::PREVIOUS)
        )
        || (op == "UpdateSecretVersionStage"
            && (q.version_stage.as_deref() != Some(versions::CURRENT)
                || !versions::token(&q.move_to_version_id)))
        || !(1..=100).contains(&q.max_results.unwrap_or(100))
        || q.next_token.as_deref() == Some("")
        || !matches!(q.sort_by.as_deref(), None | Some("name" | "created-date"))
        || !matches!(q.sort_order.as_deref(), None | Some("asc" | "desc"))
        || (op == "ListSecretVersionIds" && (q.secret_id.is_empty() || q.secret_id.len() > 2048))
    {
        return Err(Error::InvalidParameter);
    }
    Ok(q)
}
fn dispatch(
    db: &mut Connection,
    r: &Http,
    host: &dyn Host,
    authorization: &mut Policy<'_>,
) -> ResultOf<Value> {
    let region = region(r)?;
    let target = header(r, "x-amz-target")?;
    let op = target
        .strip_prefix("secretsmanager.")
        .ok_or(Error::UnknownOperation)?;
    if matches!(op, "UpdateSecret" | "DeleteSecret") {
        return metadata_request(db, region, target, r.body(), authorization, || {
            host.unix_millis()
        })
        .map(|v| json!(v));
    }
    let q = input(op, r.body())?;
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    // Narrow profiles install the tables without the full AWS startup binding.
    // Both list operations reach this point only after authorization. Keep the
    // first binding in the same transaction and never create it on a resume.
    let page = || -> ResultOf<list::Page<'_>> {
        if q.next_token.is_none()
            && !tx
                .prepare("SELECT 1 FROM aws_secret_settings WHERE id=1")?
                .exists([])?
        {
            initialize(&tx, host)?;
        }
        Ok(list::Page {
            limit: q.max_results.unwrap_or(100),
            next: q.next_token.as_deref(),
            now: host.unix_millis(),
        })
    };
    let value = match op {
        "CreateSecret" | "PutSecretValue" => {
            let create = op == "CreateSecret";
            versions::Write {
                id: if create { &q.name } else { &q.secret_id },
                description: create.then_some(q.description.as_str()),
                version: &q.client_request_token,
                material: &q.secret_string,
            }
            .apply(&tx, region, authorization, host)?
        }
        "ListSecrets" => {
            authorization("secretsmanager:ListSecrets", "*")?;
            page()?.secrets(
                &tx,
                region,
                q.sort_by.as_deref().unwrap_or("created-date"),
                q.sort_order.as_deref().unwrap_or("asc"),
            )?
        }
        _ => {
            let meta = resolve(&tx, region, &q.secret_id)?;
            authorization(&format!("secretsmanager:{op}"), &meta.identity.arn)?;
            match op {
                "GetSecretValue" => versions::get(
                    &tx,
                    region,
                    meta.identity,
                    q.version_id.as_deref(),
                    q.version_stage.as_deref(),
                )?,
                "DescribeSecret" => versions::metadata(&tx, region, &meta, "VersionIdsToStages")?,
                "UpdateSecretVersionStage" => versions::promote(
                    &tx,
                    region,
                    meta.identity,
                    &q.move_to_version_id,
                    q.remove_from_version_id.as_deref(),
                    host,
                )?,
                "ListSecretVersionIds" => {
                    page()?.versions(&tx, region, &meta, q.include_deprecated)?
                }
                _ => return Err(Error::UnknownOperation),
            }
        }
    };
    tx.commit()?;
    Ok(value)
}
pub fn serve(db: &mut Connection, r: &Http, principal: &str, host: &dyn Host) -> Response<Vec<u8>> {
    let mut decision = None;
    let result = (|| {
        for key in [
            "content-type",
            "x-amz-target",
            "x-simulator-service",
            "x-simulator-region",
            "authorization",
            "x-simulator-principal",
            "x-amz-security-token",
        ] {
            header(r, key)?;
        }
        if principal.is_empty() {
            return Err(Error::AccessDenied);
        }
        let snapshot = Identities::snapshot_in(db, principal).map_err(|_| Error::Internal)?;
        dispatch(db, r, host, &mut |action, arn| {
            let d = snapshot.decision(action, arn);
            decision = Some(d.as_str());
            if d == Decision::Allowed {
                Ok(())
            } else {
                Err(Error::AccessDenied)
            }
        })
    })();
    let mut builder = Response::builder()
        .header("content-type", MEDIA)
        .header("cache-control", "no-store")
        .header("x-simulator-encryption", "none");
    if let Some(d) = decision {
        builder = builder.header("x-simulator-iam-decision", d);
    }
    let value = match result {
        Ok(value) => value,
        Err(error) => {
            let denied = format!("IAM evaluation: {}", decision.unwrap_or("implicitDeny"));
            let (status, code, message) = match error {
                Error::UnknownOperation => (
                    501,
                    "UnknownOperationException",
                    "This Secrets Manager operation is not implemented.",
                ),
                Error::Internal => (
                    500,
                    "InternalServiceError",
                    "Simulator secret storage operation failed.",
                ),
                Error::InvalidParameter => (
                    400,
                    "InvalidParameterException",
                    "Invalid or unsupported Secrets Manager request.",
                ),
                Error::AccessDenied => (403, "AccessDeniedException", denied.as_str()),
                Error::Credentials => (
                    403,
                    "AccessDeniedException",
                    "Use simulator-only credentials for this service and region.",
                ),
                Error::ResourceNotFound => (
                    400,
                    "ResourceNotFoundException",
                    "The local secret or version was not found.",
                ),
                Error::InvalidNextToken => (
                    400,
                    "InvalidNextTokenException",
                    "The version-list continuation token is invalid.",
                ),
                Error::Exists(msg) => (400, "ResourceExistsException", msg),
                Error::InvalidRequest(msg) => (400, "InvalidRequestException", msg),
                Error::Limit(msg) => (400, "LimitExceededException", msg),
            };
            builder = builder.status(status).header("x-amzn-errortype", code);
            json!({"__type":code,"message":message})
        }
    };
    let mut bytes = value.to_string().into_bytes();
    bytes.push(b'\n');
    builder.body(bytes).expect("static response headers")
}
