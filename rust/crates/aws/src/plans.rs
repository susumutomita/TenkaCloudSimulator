//! Regional Auto Scaling Plans for the simulator's DynamoDB tables.
use crate::{
    parameters::wire::{Fields, encode, normalize},
    sdk::Verified,
    unique::Unique,
};
use http::Response;
use rusqlite::Connection;
use serde::de::DeserializeSeed;
use serde_json::value::RawValue;
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
use tenka_sim_rules::plans::{self, Failure, Result, SERVICE, TARGET, Value, invalid};
mod describe;
mod store;
#[cfg(test)]
mod tests;
type Input = http::Request<Vec<u8>>;
pub fn check(db: &Connection) -> std::result::Result<(), String> {
    let orphan:bool=db.query_row("SELECT EXISTS(SELECT 1 FROM aws_autoscaling_plan_resources r LEFT JOIN aws_autoscaling_plans p ON p.region=r.region AND p.name=r.plan WHERE p.name IS NULL)",[],|r|r.get(0)).map_err(|e|e.to_string())?;
    if orphan {
        return Err("Auto Scaling plan state contains orphaned resources; refusing startup without modifying existing data".into());
    }
    Ok(())
}
fn internal() -> Failure {
    Failure(
        "InternalServiceException",
        "Simulator scaling plan state operation failed.".into(),
    )
}
fn denied(message: impl Into<String>) -> Failure {
    Failure("AccessDeniedException", message.into())
}
fn header<'a>(r: &'a Input, key: &str) -> &'a str {
    r.headers()
        .get(key)
        .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
}
pub fn matches(r: &Input) -> bool {
    let h = r.headers();
    h.get_all("x-amz-target")
        .iter()
        .any(|v| v.as_bytes().starts_with(TARGET.as_bytes()))
        || h.get_all("x-simulator-service")
            .iter()
            .any(|v| v == SERVICE)
        || h.get_all("authorization").iter().any(|v| {
            v.to_str()
                .ok()
                .and_then(|s| s.split_once("Credential="))
                .and_then(|(_, s)| s.split('/').nth(3))
                == Some(SERVICE)
        })
}

fn region(r: &Input) -> Result<&str> {
    for key in [
        "authorization",
        "x-simulator-service",
        "x-simulator-region",
        "x-simulator-principal",
        "x-amz-target",
        "x-amz-security-token",
    ] {
        if r.headers().get_all(key).iter().nth(1).is_some() {
            return Err(invalid(
                "Duplicate routing or authority headers are unsupported.",
            ));
        }
    }
    let mut region = header(r, "x-simulator-region");
    if let Some(scoped) = header(r, "authorization")
        .split_once("Credential=")
        .and_then(|(_, s)| s.split('/').nth(2))
    {
        if !region.is_empty() && region != scoped {
            return Err(invalid("Region header and credential scope disagree."));
        }
        region = scoped;
    }
    Ok(if region.is_empty() {
        "us-east-1"
    } else {
        region
    })
}
fn operation<'a>(r: &'a Input, region: &str) -> Result<&'a str> {
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|v| !v.is_empty())
        || !tenka_sim_rules::logs::media_type(header(r, "content-type"))
    {
        return Err(invalid("Use JSON 1.1 root POST without query parameters."));
    }
    if !tenka_sim_rules::aws::REGIONS.contains(&region) {
        return Err(invalid("Unsupported simulator region."));
    }
    if !matches!(header(r, "x-simulator-service"), "" | SERVICE) {
        return Err(invalid(
            "Service selection and Auto Scaling Plans target disagree.",
        ));
    }
    if !header(r, "x-amz-security-token").is_empty() {
        return Err(invalid("Session tokens are unsupported."));
    }
    let auth = header(r, "authorization");
    if !auth.is_empty() {
        let parts: Vec<_> = auth
            .split_once("Credential=")
            .and_then(|(_, s)| s.split(',').next())
            .unwrap_or_default()
            .split('/')
            .take(6)
            .collect();
        if !auth.starts_with("AWS4-HMAC-SHA256 ")
            || parts.len() != 5
            || !parts[0].starts_with("TCSIM")
            || parts[2] != region
            || parts[3] != SERVICE
            || parts[4] != "aws4_request"
        {
            return Err(denied(
                "Use dummy TCSIM credentials scoped to this region and autoscaling-plans; signatures are not real AWS authentication.",
            ));
        }
    }
    let op = header(r, "x-amz-target")
        .strip_prefix(TARGET)
        .unwrap_or_default();
    plans::fields(op)?;
    Ok(op)
}

// Preserve numeric spelling for integer, version and exponent checks.
fn value(raw: &RawValue) -> serde_json::Result<Value> {
    let s = raw.get();
    Ok(match s.as_bytes()[0] {
        b'{' => {
            let Fields(items) = serde_json::from_str(s)?;
            Value::Object(
                items
                    .into_iter()
                    .map(|(k, v)| Ok((k, value(v)?)))
                    .collect::<serde_json::Result<_>>()?,
            )
        }
        b'[' => Value::Array(
            serde_json::from_str::<Vec<&RawValue>>(s)?
                .into_iter()
                .map(value)
                .collect::<serde_json::Result<_>>()?,
        ),
        b'"' => Value::String(serde_json::from_str(s)?),
        b't' | b'f' => Value::Bool(s == "true"),
        _ => Value::Number(s.into()),
    })
}
fn parse(body: &[u8]) -> Result<Value> {
    if body.len() > 256 << 10 {
        return Err(invalid(
            "Request JSON exceeds the 256 KiB simulator transport limit.",
        ));
    }
    if std::str::from_utf8(body).is_err() {
        return Err(invalid("Request JSON must be UTF-8."));
    }
    let data = normalize(body);
    let mut d = serde_json::Deserializer::from_slice(&data);
    Unique::<32>(0)
        .deserialize(&mut d)
        .map_err(|_| invalid("Expected one JSON object with unique, non-null fields."))?;
    d.end()
        .map_err(|_| invalid("Expected exactly one JSON object."))?;
    serde_json::from_slice(&data)
        .and_then(value)
        .map_err(|_| invalid("Invalid request JSON."))
}

pub fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    r: &Input,
) -> Response<Vec<u8>> {
    let mut decision = None;
    let mut response = Response::builder().header("content-type", "application/x-amz-json-1.1");
    let mut body = match dispatch(db, host, principal, bound, r, &mut decision) {
        Ok(data) => data,
        Err(Failure(code, message)) => {
            if r.version() == http::Version::HTTP_11
                && message == "Request JSON exceeds the 256 KiB simulator transport limit."
            {
                response = response.header("connection", "close");
            }
            response = response
                .header("x-amzn-errortype", code)
                .status(match code {
                    "InternalServiceException" => 500,
                    "AccessDeniedException" => 403,
                    "UnknownOperationException" => 501,
                    _ => 400,
                });
            encode(&serde_json::json!({"__type":code,"message":message}))
        }
    };
    if let Some(v) = decision {
        response = response.header("x-simulator-iam-decision", v)
    }
    body.push('\n');
    response
        .body(body.into_bytes())
        .expect("static Auto Scaling Plans headers")
}
fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    r: &Input,
    decision: &mut Option<&'static str>,
) -> Result<String> {
    let region = region(r)?;
    let tx = db.transaction().map_err(|_| internal())?;
    let snapshot = if let Some(role) = r.extensions().get::<Verified>().and_then(Verified::role) {
        role.snapshot(&tx)
            .filter(|_| role.name() == principal && role.expires() > host.unix_millis())
            .ok_or_else(internal)?
    } else {
        let who = if principal.is_empty() {
            ADMINISTRATOR
        } else {
            principal
        };
        let snapshot = Identities::snapshot_in(&tx, who).map_err(|_| internal())?;
        if who != ADMINISTRATOR && snapshot.policy().is_none() {
            return Err(denied("Auto Scaling Plans identity is unavailable."));
        }
        snapshot
    };
    let op = operation(r, region)?;
    let q = plans::parse(op, region, &parse(r.body())?)?;
    let mut authorize = |action: &str, resource: &str| {
        let d = if bound {
            Decision::ImplicitDeny
        } else {
            snapshot.decision(action, resource)
        };
        *decision = Some(d.as_str());
        if d != Decision::Allowed {
            return Err(denied(format!(
                "IAM evaluation for {action}: {}",
                d.as_str()
            )));
        }
        Ok(())
    };
    authorize(&format!("{SERVICE}:{op}"), "*")?;
    for item in q.instructions.iter().flatten() {
        let table = format!(
            "arn:aws:dynamodb:{region}:000000000000:{}",
            item.resource_id
        );
        authorize("dynamodb:DescribeTable", &table)?;
        authorize("dynamodb:UpdateTable", &table)?;
    }
    let result = match op {
        plans::PLANS => describe::plans(&tx, region, &q),
        plans::RESOURCES => describe::resources(&tx, region, &q),
        _ => store::write(&tx, host, region, op, &q),
    }
    .map_err(|store::Error(e)| e)?;
    tx.commit().map_err(|_| internal())?;
    Ok(result)
}

pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("plans/capabilities.json"))
        .expect("Auto Scaling Plans capabilities")
}
