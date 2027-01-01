//! Local rule metadata. Operations needing SNS/SQS delivery checks stay unadvertised.
pub mod store;
use http::{Request, Response};
use rusqlite::Connection;
use serde::Deserialize;
use serde_json::{Value, json};
use std::sync::OnceLock;
use store::Error;
use tenka_sim_core::{
    Host,
    policy::{Decision, Identities},
};
use tenka_sim_rules::aws::codestar_notifications as notification_rules;

const SERVICE: &str = "codestar-notifications";
type Input = Request<Vec<u8>>;

pub fn capabilities() -> Value {
    json!({"operations":["ListNotificationRules","DeleteNotificationRule"],"protocol":"REST JSON","console":false})
}
pub fn matches(r: &Input) -> bool {
    r.headers()
        .get("x-simulator-service")
        .is_some_and(|v| v == SERVICE)
        || r.headers()
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            .and_then(|v| v.split_once("Credential="))
            .and_then(|(_, s)| s.split('/').nth(3))
            == Some(SERVICE)
}
#[derive(Deserialize)]
#[serde(deny_unknown_fields, rename_all = "PascalCase")]
struct Delete {
    arn: String,
}

fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    key: &OnceLock<[u8; 32]>,
    actor: &str,
    r: &Input,
) -> Result<Option<Value>, Error> {
    let h = r.headers();
    if actor.is_empty()
        || r.extensions().get::<crate::sdk::Session>().is_some()
        || h.contains_key("x-amz-security-token")
        || h.contains_key("authorization")
    {
        return Err(Error::AccessDeniedException);
    }
    for name in [
        "content-type",
        "authorization",
        "x-amz-security-token",
        "x-simulator-service",
        "x-simulator-region",
        "x-simulator-principal",
    ] {
        if h.get_all(name).iter().count() > 1 {
            return Err(Error::ValidationException);
        }
    }
    if r.method() != "POST"
        || r.uri().query().is_some()
        || h.contains_key("x-amz-target")
        || r.body().len() > 64 << 10
        || !h
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .is_some_and(|v| tenka_sim_rules::logs::matches_media_type(v, "application/json"))
    {
        return Err(Error::ValidationException);
    }
    let region = match h.get("x-simulator-region") {
        None => "us-east-1",
        Some(v) => v.to_str().map_err(|_| Error::ValidationException)?,
    };
    if !tenka_sim_rules::aws::REGIONS.contains(&region) {
        return Err(Error::ValidationException);
    }
    let allowed = |tx: &Connection, action: &str, resource: &str| {
        Identities::snapshot_in(tx, actor)
            .is_ok_and(|s| s.decision(action, resource) == Decision::Allowed)
    };
    match r.uri().path() {
        "/listNotificationRules" => {
            if key.get().is_none() {
                let mut bytes = [0; 32];
                host.random(&mut bytes).map_err(|_| Error::Internal)?;
                let _ = key.set(bytes);
            }
            store::list_rules(
                db,
                actor,
                region,
                r.body(),
                key.get().ok_or(Error::Internal)?,
                allowed,
            )
            .map(Some)
        }
        "/deleteNotificationRule" => {
            if r.body().iter().find(|b| !b.is_ascii_whitespace()) != Some(&b'{') {
                return Err(Error::ValidationException);
            }
            let input: Delete =
                serde_json::from_slice(r.body()).map_err(|_| Error::ValidationException)?;
            store::delete_rule(db, actor, region, &input.arn, allowed).map(Some)
        }
        _ => Ok(None),
    }
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    key: &OnceLock<[u8; 32]>,
    actor: &str,
    bound: bool,
    r: &Input,
) -> Response<Vec<u8>> {
    let result = if bound {
        Err(Error::AccessDeniedException)
    } else {
        dispatch(db, host, key, actor, r)
    };
    let mut builder = Response::builder().header("content-type", "application/json");
    let value = match result {
        Ok(Some(v)) => v,
        Ok(None) => {
            let code = "UnknownOperationException";
            builder = builder.status(501).header("x-amzn-errortype", code);
            json!({"__type":code,"Message":"This local notification operation is unsupported."})
        }
        Err(e) => {
            let (status, code) = match e {
                Error::AccessDeniedException => (403, "AccessDeniedException"),
                Error::InvalidNextTokenException => (400, "InvalidNextTokenException"),
                Error::ValidationException => (400, "ValidationException"),
                _ => (500, "InternalServerException"),
            };
            builder = builder.status(status).header("x-amzn-errortype", code);
            json!({"__type":code,"Message":"The local notification operation could not be completed."})
        }
    };
    let mut body = value.to_string().into_bytes();
    body.push(b'\n');
    builder.body(body).expect("static notification response")
}
