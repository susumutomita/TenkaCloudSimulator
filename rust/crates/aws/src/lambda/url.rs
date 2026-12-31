//! Configuration for the regional function URL API. Resource-policy
//! evaluation belongs to invocation, separate from these management calls.
pub(crate) mod visit;
use super::{Error, Result, store::arn};
use crate::parameters::wire::{Fields, normalize};
use http::Request;
use rusqlite::{Connection, OptionalExtension, Transaction};
use serde_json::{Value, json};
use tenka_sim_core::{Host, id};
use time::{OffsetDateTime, macros::format_description};

#[cfg(test)]
mod tests;

fn missing() -> Error {
    Error(
        "ResourceNotFoundException",
        "The resource you requested does not exist.".into(),
    )
}

fn options(body: &[u8]) -> Result<()> {
    let malformed = || Error::invalid("Use AuthType and InvokeMode. Cors is not supported.");
    if body.len() > 32 << 10 {
        return Err(Error::oversized(malformed().1));
    }
    let bytes = normalize(body);
    let Fields(fields) = serde_json::from_slice(&bytes).map_err(|_| malformed())?;
    let (mut auth, mut mode) = (String::new(), String::new());
    for (key, value) in fields {
        let field = match key.as_str() {
            "AuthType" => &mut auth,
            "InvokeMode" => &mut mode,
            _ => return Err(malformed()),
        };
        // Go decodes each member into an existing string. A later null
        // leaves that string unchanged, even after a duplicate field.
        if let Some(text) =
            serde_json::from_str::<Option<String>>(value.get()).map_err(|_| malformed())?
        {
            *field = text;
        }
    }
    check(&auth, &mode)
}
pub(crate) fn check(auth: &str, mode: &str) -> Result<()> {
    if auth == "AWS_IAM" {
        return Err(Error::unsupported(
            "A local function URL cannot check signatures: only AuthType NONE is supported.",
        ));
    }
    if mode == "RESPONSE_STREAM" {
        return Err(Error::unsupported(
            "A local function URL cannot stream: only InvokeMode BUFFERED is supported.",
        ));
    }
    if auth != "NONE" || !matches!(mode, "" | "BUFFERED") {
        return Err(Error::invalid("Use AuthType NONE and InvokeMode BUFFERED."));
    }
    Ok(())
}

fn configuration(region: &str, name: &str, id: &str, created: &str) -> Value {
    json!({
        "FunctionUrl":format!("https://{id}.lambda-url.{region}.on.aws/"),
        "FunctionArn":arn(region,name),
        "AuthType":"NONE",
        "InvokeMode":"BUFFERED",
        "CreationTime":created
    })
}

pub(crate) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    id: &str,
) -> Result<Value> {
    let created = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())
        .map_err(|_| Error::internal())?
        .format(format_description!(
            "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:6]Z"
        ))
        .map_err(|_| Error::internal())?;
    let sql = "SELECT EXISTS(SELECT 1 FROM aws_lambda_functions WHERE region=?1 AND name=?2),
        EXISTS(SELECT 1 FROM aws_lambda_urls WHERE region=?1 AND function_name=?2)";
    let (function, exists): (bool, bool) =
        tx.query_row(sql, (region, name), |row| Ok((row.get(0)?, row.get(1)?)))?;
    if !function {
        return Err(Error(
            "ResourceNotFoundException",
            "Function not found.".into(),
        ));
    }
    if exists {
        return Err(Error(
            "ResourceConflictException",
            "FunctionUrlConfig exists for this Lambda function.".into(),
        ));
    }
    tx.execute(
        "INSERT INTO aws_lambda_urls(id,region,function_name,created) VALUES(?,?,?,?)",
        (id, region, name, &created),
    )?;
    Ok(configuration(region, name, id, &created))
}

pub(super) fn config(
    db: &mut Connection,
    host: &dyn Host,
    region: &str,
    name: &str,
    request: &Request<Vec<u8>>,
    authorize: &mut dyn FnMut(&str, &str) -> Result<()>,
) -> Result<(u16, Option<Value>)> {
    let resource = arn(region, name);
    match request.method().as_str() {
        "GET" => {
            authorize("lambda:GetFunctionUrlConfig", &resource)?;
            let sql = "SELECT id,function_name,created FROM aws_lambda_urls WHERE region=? AND function_name=?";
            let (id, function, created): (String, String, String) = db
                .query_row(sql, (region, name), |row| {
                    Ok((row.get(0)?, row.get(1)?, row.get(2)?))
                })
                .optional()?
                .ok_or_else(missing)?;
            let mut output = configuration(region, &function, &id, &created);
            output["LastModifiedTime"] = created.into();
            Ok((200, Some(output)))
        }
        "POST" => {
            authorize("lambda:CreateFunctionUrlConfig", &resource)?;
            options(request.body())?;
            let id = id::random_hex::<16>(host).map_err(|_| Error::internal())?;
            let tx = db.transaction()?;
            let output = create(&tx, host, region, name, &id)?;
            tx.commit()?;
            Ok((201, Some(output)))
        }
        "DELETE" => {
            authorize("lambda:DeleteFunctionUrlConfig", &resource)?;
            if db.execute(
                "DELETE FROM aws_lambda_urls WHERE region=? AND function_name=?",
                (region, name),
            )? == 0
            {
                return Err(missing());
            }
            Ok((204, None))
        }
        _ => Err(Error::unsupported(
            "This function URL operation is not implemented.",
        )),
    }
}
