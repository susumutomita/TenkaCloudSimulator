//! CloudTrail management events for JSON and REST JSON catalog calls.
//! Audit failures never replace the response of an already executed call.
use crate::{
    dispatch::{Context, Fields},
    members::text,
    raw::{Raw, encode},
};
use anyhow::{Result, ensure};
use http::Response;
use rusqlite::{Connection, params};
use time::{OffsetDateTime, UtcOffset, format_description::well_known::Rfc3339};
#[cfg(test)]
mod tests;

/// Supply fresh UUIDs from the host. The request UUID is used only if the
/// operation did not return its own request ID. Address is the peer address.
pub struct Event<'a> {
    pub account: &'a str,
    pub event_id: &'a str,
    pub request_id: &'a str,
    pub now: OffsetDateTime,
    pub address: &'a str,
}

/// On a reply, the message that its event keeps in place of the one that the
/// caller gets.
#[derive(Clone)]
pub struct Recorded(pub String);

fn read_only(kind: &str, name: &str) -> bool {
    match kind {
        "read" | "list" | "list-tags" => true,
        "create" | "update" | "delete" | "put" | "tag" | "untag" => false,
        _ => ["Get", "List", "Describe", "Lookup", "Search", "BatchGet"]
            .iter()
            .any(|prefix| name.starts_with(prefix)),
    }
}

fn host(address: &str) -> &str {
    let Some((host, port)) = address.rsplit_once(':') else {
        return address;
    };
    if port.contains(['[', ']']) {
        return address;
    }
    if let Some(ip) = host.strip_prefix('[').and_then(|s| s.strip_suffix(']'))
        && !ip.contains(['[', ']'])
    {
        return ip;
    }
    if host.contains([':', '[', ']']) {
        address
    } else {
        host
    }
}

fn clip(value: &str) -> &str {
    &value[..value.floor_char_boundary(1024)]
}

fn string(value: &str) -> Raw {
    Raw::String(value.into())
}

/// The dispatcher supplies the effective principal, including the configured
/// default actor, and calls this after validation or execution exactly once.
pub fn record(
    db: &Connection,
    call: &Context<'_>,
    reply: &Response<Vec<u8>>,
    event: &Event<'_>,
) -> Result<()> {
    let status = reply.status().as_u16();
    if status >= 500 {
        return Ok(());
    }
    let region = if call.service.definition().global {
        "us-east-1"
    } else {
        call.endpoint
    };
    let source = format!(
        "{}.amazonaws.com",
        call.service.model().metadata.endpoint_prefix
    );
    let read = read_only(text(call.spec, "Kind"), call.name);
    let now = event.now.to_offset(UtcOffset::UTC).replace_nanosecond(0)?;
    let request_id = reply
        .headers()
        .get("x-amzn-requestid")
        .and_then(|v| v.to_str().ok())
        .filter(|v| !v.is_empty())
        .unwrap_or(event.request_id);
    let key = crate::route::header(call.request, "authorization")
        .split_once("Credential=")
        .map_or("", |(_, tail)| tail.split('/').next().unwrap_or_default());
    let mut identity = Fields::from([
        ("type".into(), string("Unknown")),
        ("principalId".into(), string(call.principal)),
        ("accountId".into(), string(event.account)),
        ("userName".into(), string(call.principal)),
    ]);
    if !key.is_empty() {
        identity.insert("accessKeyId".into(), string(key));
    }
    let mut record = Fields::from([
        ("eventVersion".into(), string("1.11")),
        ("userIdentity".into(), Raw::Object(identity)),
        ("eventTime".into(), string(&now.format(&Rfc3339)?)),
        ("eventSource".into(), string(&source)),
        ("eventName".into(), string(call.name)),
        ("awsRegion".into(), string(region)),
        ("sourceIPAddress".into(), string(host(event.address))),
        ("requestParameters".into(), Raw::Null),
        ("responseElements".into(), Raw::Null),
        ("requestID".into(), string(request_id)),
        ("eventID".into(), string(event.event_id)),
        ("readOnly".into(), Raw::Bool(read)),
        ("eventType".into(), string("AwsApiCall")),
        ("managementEvent".into(), Raw::Bool(true)),
        ("recipientAccountId".into(), string(event.account)),
        ("eventCategory".into(), string("Management")),
    ]);
    if let Some(agent) = call
        .request
        .headers()
        .get("user-agent")
        .filter(|v| !v.is_empty())
    {
        let bytes = agent.as_bytes();
        let value = if bytes.len() > 1024 {
            bytes[..1024]
                .utf8_chunks()
                .map(|part| part.valid())
                .collect::<String>()
        } else {
            String::from_utf8_lossy(bytes).into_owned()
        };
        record.insert("userAgent".into(), Raw::String(value));
    }
    if status >= 400 {
        let code = reply
            .headers()
            .get("x-amzn-errortype")
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default();
        record.insert("errorCode".into(), string(clip(code)));
        // Both JSON protocols expose the common writer's message in one of
        // these modeled fields. Never retain the payload itself.
        if let Some(Recorded(message)) = reply.extensions().get() {
            record.insert("errorMessage".into(), string(clip(message)));
        } else if let Ok(body) = serde_json::from_slice::<serde_json::Value>(reply.body())
            && let Some(message) = body
                .get("message")
                .or_else(|| body.get("Message"))
                .and_then(|v| v.as_str())
                .filter(|s| !s.is_empty())
        {
            record.insert("errorMessage".into(), string(clip(message)));
        }
    }
    let json = String::from_utf8(encode(&Raw::Object(record))?)?;
    let second = now.unix_timestamp();
    insert(
        db,
        region,
        second,
        params![
            region,
            event.event_id,
            second,
            source,
            call.name,
            read.to_string(),
            call.principal,
            key,
            json,
            "[]"
        ],
    )
}

fn insert(db: &Connection, region: &str, now: i64, args: impl rusqlite::Params) -> Result<()> {
    let tx = db.unchecked_transaction()?;
    ensure!(tx.execute("INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record,resources) VALUES(?,?,?,?,?,?,?,?,?,?)",args)?==1,"CloudTrail event not inserted");
    // One provider connection per simulator. TEMP state is reset on reopen,
    // and rolls back with the insert when pruning or commit fails.
    tx.execute_batch("CREATE TEMP TABLE IF NOT EXISTS catalog_event_counts(region TEXT PRIMARY KEY, stored INTEGER NOT NULL);")?;
    let count: i64 = tx.query_row(
        "INSERT INTO temp.catalog_event_counts VALUES(?,0)
        ON CONFLICT(region) DO UPDATE SET stored=(stored+1)%256 RETURNING stored",
        [region],
        |row| row.get(0),
    )?;
    if count == 0 {
        tx.execute(
            "DELETE FROM aws_cloudtrail_events WHERE region=? AND event_s<?",
            params![region, now - 90 * 86400],
        )?;
        tx.execute("DELETE FROM aws_cloudtrail_events WHERE region=? AND synthetic=0 AND seq<=
            (SELECT seq FROM aws_cloudtrail_events WHERE region=? AND synthetic=0 ORDER BY seq DESC LIMIT 1 OFFSET 10000)",[region,region])?;
    }
    tx.commit()?;
    Ok(())
}
