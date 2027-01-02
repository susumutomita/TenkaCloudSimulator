//! Numbered definition summaries only. No locale build, alias update or runtime.
use super::*;
use crate::{
    mutation,
    store::write,
    value::{Failure, stamp},
};
use rusqlite::params;
use serde_json::json;

pub(crate) const HOOKS: &[Attachment] = &[
    ("lexv2-models.ListBotVersions.handle", Hook::Handle(list)),
    ("lexv2-models.DeleteBotVersion.handle", Hook::Handle(delete)),
];

fn validation(message: impl Into<String>) -> Failure {
    attach::fault("validation", "ValidationException", message)
}
fn precondition(message: String) -> Failure {
    attach::fault("conflict", "PreconditionFailedException", message)
}

fn list(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["botId", "maxResults", "sortBy", "nextToken"])?;
    let bot = attach::text(q.input, "botId");
    q.auth.authorize(&attach::arn(q, "bot", bot)?)?;
    let region = &q.call.region;
    let op = q.call.name;
    let input = attach::plain(q.input)?;
    let order = input["sortBy"]["order"].as_str();
    // Go's lexPage uses the bot ID and the printed sort specification.
    let scope = match order {
        None => format!("{bot}\0<nil>"),
        Some(order) => format!("{bot}\0map[attribute:BotVersion order:{order}]"),
    };
    let tx = q.db.unchecked_transaction()?;
    if !tx
        .prepare(
            "SELECT 1 FROM aws_catalog_resources
        WHERE service='lexv2-models' AND region=? AND kind='bot' AND parent='' AND id=?",
        )?
        .exists(params![region, bot])?
    {
        return Err(validation(format!("Bot {bot} does not exist.")).into());
    }
    // Do not retrieve the saved locale definitions or the rest of the bot snapshot.
    let mut stmt=tx.prepare("SELECT version,created_ms,json_extract(doc,'$.bot.botName'),json_extract(doc,'$.description')
        FROM aws_lex_versions WHERE region=? AND bot_id=? ORDER BY version LIMIT 101")?;
    let mut rows = stmt.query(params![region, bot])?;
    let mut versions = Vec::new();
    while let Some(row) = rows.next()? {
        let number: i64 = row.get(0)?;
        if number <= 0 || versions.len() == 100 {
            return Err(attach::internal().into());
        }
        let created = OffsetDateTime::from_unix_timestamp_nanos(
            i128::from(row.get::<_, i64>(1)?) * 1_000_000,
        )
        .map_err(|_| attach::internal())?;
        let status = if q.env.now - created < time::Duration::seconds(3) {
            "Creating"
        } else {
            "Available"
        };
        let mut item = json!({
            "botName":row.get::<_,String>(2)?,
            "botVersion":number.to_string(),
            "botStatus":status,
            "creationDateTime":stamp::format(created),
        });
        if let Some(description) = row.get::<_, Option<String>>(3)? {
            item["description"] = description.into();
        }
        versions.push(item);
    }
    if order == Some("Descending") {
        versions.reverse();
    }
    let start = match attach::text(q.input, "nextToken") {
        "" => 0,
        token => page::page_after(token, op, region, &scope)
            .and_then(|v| usize::try_from(v).ok())
            .filter(|i| *i <= versions.len())
            .ok_or_else(|| validation("The nextToken is not valid for this request."))?,
    };
    let size = input["maxResults"].as_u64().unwrap_or(100) as usize;
    let end = start.saturating_add(size).min(versions.len());
    let mut reply = json!({"botId":bot,"botVersionSummaries":&versions[start..end]});
    if end < versions.len() {
        reply["nextToken"] = page::page_token(op, region, &scope, end as i64).into();
    }
    attach::reply(q, &reply)
}

fn delete(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["botId", "botVersion", "skipResourceInUseCheck"])?;
    let bot = attach::text(q.input, "botId");
    q.auth.authorize(&attach::arn(q, "bot", bot)?)?;
    if matches!(q.input.get("skipResourceInUseCheck"), Some(Raw::Bool(true))) {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Version deletion requires the alias check.",
        )
        .into());
    }
    let text = attach::text(q.input, "botVersion");
    let number = text
        .parse::<i64>()
        .ok()
        .filter(|n| *n > 0 && n.to_string() == text)
        .ok_or_else(|| validation("botVersion must name a numbered version."))?;
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    if !tx
        .prepare("SELECT 1 FROM aws_lex_versions WHERE region=? AND bot_id=? AND version=?")?
        .exists(params![region, bot, number])?
    {
        return Err(precondition(format!("Version {text} of bot {bot} does not exist.")).into());
    }
    let count:i64=tx.query_row("SELECT count(*) FROM aws_catalog_resources
        WHERE service='lexv2-models' AND region=? AND kind='botAlias' AND parent=? AND json_extract(document,'$.botVersion')=?",
        params![region,bot,text],|row|row.get(0))?;
    if count != 0 {
        return Err(precondition(format!("Version {text} is used by {count} aliases; delete them first or set skipResourceInUseCheck.")).into());
    }
    // Never delete the monotonic counter or any other definition.
    write::exactly_one(tx.execute(
        "DELETE FROM aws_lex_versions WHERE region=? AND bot_id=? AND version=?",
        params![region, bot, number],
    ))?;
    let reply = attach::reply(
        q,
        &json!({"botId":bot,"botVersion":text,"botStatus":"Deleting"}),
    )?;
    mutation::commit(q.call.request, tx)?;
    Ok(reply)
}
