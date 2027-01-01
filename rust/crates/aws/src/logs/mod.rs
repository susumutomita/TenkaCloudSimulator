//! Local CloudWatch Logs JSON 1.1 endpoint.
pub mod build;
mod input;
pub mod lambda;
mod query;
pub(crate) mod store;

use http::{Request, Response};
use input::Input;
use rusqlite::Connection;
use serde_json::{Value, json};
use tenka_sim_core::{
    Host,
    policy::{Decision, Identities},
};
use tenka_sim_rules::logs as rules;

#[derive(Debug)]
pub(crate) struct Error(pub(crate) &'static str, pub(crate) String);
impl Error {
    fn invalid(message: impl Into<String>) -> Self {
        Self("InvalidParameterException", message.into())
    }
    fn internal() -> Self {
        Self(
            "ServiceUnavailableException",
            "Simulator log state operation failed.".into(),
        )
    }
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::internal()
    }
}
type Result<T> = std::result::Result<T, Error>;

pub fn expire(db: &Connection, now: i64) -> std::result::Result<(), String> {
    store::expire(db, now).map_err(|e| e.1)
}
fn field<'a>(r: &'a Request<Vec<u8>>, key: &str) -> &'a str {
    r.headers()
        .get(key)
        .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
}
pub fn matches(r: &Request<Vec<u8>>) -> bool {
    rules::matches(
        r.headers()
            .get("x-amz-target")
            .map_or(&[][..], |v| v.as_bytes()),
        field(r, "x-simulator-service").as_bytes(),
        field(r, "authorization"),
    )
}
fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    r: &Request<Vec<u8>>,
    decision: &mut Option<&'static str>,
) -> Result<Option<Value>> {
    let mut region = field(r, "x-simulator-region");
    let auth = field(r, "authorization");
    if let Some((_, scope)) = auth.split_once("Credential=")
        && let Some(value) = scope.split('/').nth(2)
    {
        if !region.is_empty() && value != region {
            return Err(Error::invalid(
                "Region header and credential scope disagree.",
            ));
        }
        region = value;
    }
    if region.is_empty() {
        region = "us-east-1";
    }
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|q| !q.is_empty())
        || !rules::media_type(field(r, "content-type"))
    {
        return Err(Error::invalid(
            "Use JSON 1.1 root POST without query parameters.",
        ));
    }
    if !tenka_sim_rules::aws::REGIONS.contains(&region) {
        return Err(Error::invalid("Unsupported simulator region."));
    }
    if !matches!(field(r, "x-simulator-service"), "" | "logs") {
        return Err(Error::invalid(
            "Service selection and Logs target disagree.",
        ));
    }
    if !field(r, "x-amz-security-token").is_empty() {
        return Err(Error::invalid("Session tokens are unsupported."));
    }
    if !rules::credential_allowed(auth, region) {
        return Err(Error("AccessDeniedException","Use dummy TCSIM credentials scoped to this region and logs; signatures are not real AWS authentication.".into()));
    }
    let op = field(r, "x-amz-target")
        .strip_prefix(rules::PREFIX)
        .filter(|op| input::fields(op).is_some())
        .ok_or_else(|| {
            Error(
                "UnknownOperationException",
                "This CloudWatch Logs operation is not implemented.".into(),
            )
        })?;
    if r.body().len() > rules::LIMIT {
        return Err(Error::invalid(
            "Request JSON exceeds the 8 MiB simulator transport limit.",
        ));
    }
    let input = input::decode(op, r.body())?;
    let mut arn = format!(
        "arn:aws:logs:{region}:000000000000:log-group:{}",
        input.log_group_name
    );
    match op {
        "DescribeLogGroups" => arn = "*".into(),
        "CreateLogStream" | "DeleteLogStream" | "GetLogEvents" | "PutLogEvents" => {
            arn.push_str(":log-stream:");
            arn.push_str(&input.log_stream_name);
        }
        _ => {}
    }
    let tx = db.transaction()?;
    let snapshot = Identities::snapshot_in(&tx, principal).map_err(|_| Error::internal())?;
    let outcome = snapshot.decision(&format!("logs:{op}"), &arn);
    *decision = Some(outcome.as_str());
    if outcome != Decision::Allowed {
        return Err(Error(
            "AccessDeniedException",
            format!("IAM evaluation: {}", outcome.as_str()),
        ));
    }
    let result = match op {
        "DescribeLogGroups" | "DescribeLogStreams" | "GetLogEvents" => {
            Some(query::query(&tx, host.unix_millis(), region, op, &input)?)
        }
        _ => store::write(&tx, host, region, op, &input)?,
    };
    tx.commit()?;
    Ok(result)
}
pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    r: &Request<Vec<u8>>,
) -> Response<Vec<u8>> {
    let mut decision = None;
    let mut builder = Response::builder().header("content-type", "application/x-amz-json-1.1");
    let body = match dispatch(db, host, principal, r, &mut decision) {
        Ok(output) => output,
        Err(Error(code, message)) => {
            let status = match code {
                "AccessDeniedException" => 403,
                "UnknownOperationException" => 501,
                "ServiceUnavailableException"
                    if message == "Simulator log state operation failed." =>
                {
                    500
                }
                _ => 400,
            };
            builder = builder.status(status).header("x-amzn-errortype", code);
            Some(json!({"__type":code,"message":message}))
        }
    };
    if let Some(d) = decision {
        builder = builder.header("x-simulator-iam-decision", d);
    }
    builder
        .body(body.map_or_else(Vec::new, |value| {
            let mut text = if value.get("events").is_some() {
                #[derive(serde::Serialize)]
                #[serde(rename_all = "camelCase")]
                struct Page<'a> {
                    events: &'a Value,
                    next_forward_token: &'a Value,
                    next_backward_token: &'a Value,
                }
                crate::shared::wire::encode(&Page {
                    events: &value["events"],
                    next_forward_token: &value["nextForwardToken"],
                    next_backward_token: &value["nextBackwardToken"],
                })
            } else {
                crate::shared::wire::encode(&value)
            };
            text.push('\n');
            text.into_bytes()
        }))
        .expect("static Logs headers")
}

pub fn capabilities() -> Value {
    json!({
        "operations":["CreateLogGroup","DescribeLogGroups","DeleteLogGroup","CreateLogStream","DeleteLogStream","DescribeLogStreams","PutRetentionPolicy","DeleteRetentionPolicy","PutLogEvents","GetLogEvents"],
        "protocol":"JSON1.1 Logs_20140328", "logGroupClass":"STANDARD", "sequenceTokenIgnored":true,
        "groupLimit":100,"streamLimit":1000,"eventLimit":100000,"storedMessageBytes":64<<20,
        "batchBytes":1048576,"batchEvents":10000,"cursorTTLHours":24,
        "automaticLambdaDelivery":false,"cloudFormation":true,"metrics":false,"alarms":false,
        "unsupported":["tags","KMS/encryption","non-Standard classes","resource policies/cross-account","data protection/unmask","Logs Insights"]
    })
}
