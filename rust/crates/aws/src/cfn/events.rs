//! CloudFormation history is keyed by generation. Every write runs in the
//! caller's transaction, including delete-token retention and history pruning.
use super::{
    Error, Result, escape,
    records::{Record, Resource, internal},
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_core::{Host, clock, id};
use tenka_sim_rules::cfn::events as rules;

#[cfg(test)]
mod tests;

fn sql(_: rusqlite::Error) -> Error {
    internal()
}

pub(super) fn begin(tx: &Transaction<'_>, record: &Record) -> Result<()> {
    tx.execute(
        "INSERT INTO aws_cfn_event_history(stack_id,region,stack_name)
        VALUES(?,?,?) ON CONFLICT(stack_id) DO NOTHING",
        [&record.id, &record.region, &record.name],
    )
    .map_err(sql)?;
    Ok(())
}

pub(super) fn append(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    resource: Option<&Resource>,
    status: &str,
    reason: &str,
) -> Result<()> {
    let (logical, physical, kind) = match resource {
        Some(r) => (&r.logical_id, &r.physical_id, r.kind.as_str()),
        None => (&record.name, &record.id, "AWS::CloudFormation::Stack"),
    };
    let event_id = id::random_hex::<16>(host).map_err(|_| internal())?;
    let timestamp = clock::timestamp(host).map_err(|_| internal())?;
    let insert = "INSERT INTO aws_cfn_events(event_id,stack_id,logical_id,physical_id,
        resource_type,timestamp,status,reason) VALUES(?,?,?,?,?,?,?,?)";
    let rows = tx
        .execute(
            insert,
            params![
                event_id, record.id, logical, physical, kind, timestamp, status, reason
            ],
        )
        .map_err(sql)?;
    if rows != 1 {
        return Err(internal());
    }
    let rows = tx
        .execute(
            "UPDATE aws_cfn_event_history SET last_sequence=? WHERE stack_id=?",
            params![tx.last_insert_rowid(), record.id],
        )
        .map_err(sql)?;
    if rows != 1 {
        return Err(internal());
    }
    Ok(())
}

pub(super) fn finish(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    deleted: bool,
) -> Result<()> {
    append(tx, host, record, None, rules::completion(deleted), "")?;
    if deleted {
        tx.execute(
            "UPDATE aws_cfn_event_history SET deleted=1 WHERE stack_id=?",
            [&record.id],
        )
        .map_err(sql)?;
        // Keep every live stack and the latest 100 deleted stacks globally.
        let prune="DELETE FROM aws_cfn_event_history WHERE deleted=1 AND stack_id NOT IN (
            SELECT stack_id FROM aws_cfn_event_history WHERE deleted=1 ORDER BY last_sequence DESC LIMIT ?)";
        tx.execute(prune, [rules::HISTORY_LIMIT]).map_err(sql)?;
        let check =
            "SELECT (SELECT count(*) FROM aws_cfn_event_history WHERE stack_id=? AND deleted=1),
            (SELECT count(*) FROM aws_cfn_event_history WHERE deleted=1)";
        let (kept, total) = tx
            .query_row(check, [&record.id], |r| Ok((r.get(0)?, r.get(1)?)))
            .map_err(sql)?;
        if !rules::retained(kept, total) {
            return Err(internal());
        }
    }
    Ok(())
}

pub(super) fn save_token(tx: &Transaction<'_>, record: &Record, token: &str) -> Result<()> {
    if !token.is_empty() {
        tx.execute(
            "INSERT INTO aws_cfn_delete_tokens(stack_id,token) VALUES(?,?) ON CONFLICT DO NOTHING",
            [record.id.as_str(), token],
        )
        .map_err(sql)?;
    }
    Ok(())
}

/// The caller authorizes the returned stack ID, without deleting anything.
/// A failed delete may be retried, even with the same token.
pub(super) fn replay(
    db: &Connection,
    region: &str,
    name: &str,
    token: &str,
) -> Result<Option<Record>> {
    if token.is_empty() {
        return Ok(None);
    }
    let query="SELECT h.stack_id,h.stack_name FROM aws_cfn_delete_tokens t
        JOIN aws_cfn_event_history h ON h.stack_id=t.stack_id
        WHERE h.region=? AND t.token=? AND (h.stack_id=? OR h.stack_name=?)
        AND (h.deleted=1 OR EXISTS(SELECT 1 FROM aws_cfn_stacks s
          WHERE s.id=h.stack_id AND json_extract(s.document,'$.Status')='DELETE_IN_PROGRESS')) LIMIT 1";
    db.query_row(query, [region, token, name, name], |r| {
        Ok(Record {
            region: region.into(),
            id: r.get(0)?,
            name: r.get(1)?,
            ..Default::default()
        })
    })
    .optional()
    .map_err(sql)
}

pub(super) fn describe(
    db: &Connection,
    region: &str,
    name: &str,
    token: &str,
    mut authorize: impl FnMut(&str) -> Result<()>,
) -> Result<String> {
    rules::page(name, token).map_err(Error::validation)?;
    // Ingress may already hold a transaction for its IAM snapshot.
    let _read = db
        .is_autocommit()
        .then(|| db.unchecked_transaction())
        .transpose()
        .map_err(sql)?;
    let query="SELECT h.stack_id,h.stack_name FROM aws_cfn_event_history h
        WHERE h.region=? AND (h.stack_id=? OR h.stack_id=(SELECT id FROM aws_cfn_stacks WHERE region=? AND name=?))";
    let (id, stack): (String, String) = db
        .query_row(query, [region, name, region, name], |r| {
            Ok((r.get(0)?, r.get(1)?))
        })
        .optional()
        .map_err(sql)?
        .ok_or_else(|| Error::validation("Stack event history does not exist."))?;
    authorize(&id)?;
    let before = if token.is_empty() {
        i64::MAX
    } else {
        db.query_row(
            "SELECT sequence FROM aws_cfn_events WHERE event_id=? AND stack_id=?",
            [token, id.as_str()],
            |r| r.get(0),
        )
        .optional()
        .map_err(sql)?
        .ok_or_else(|| Error::validation("Invalid NextToken for this stack generation."))?
    };
    let mut stmt = db
        .prepare(
            "SELECT event_id,logical_id,physical_id,resource_type,timestamp,status,reason
        FROM aws_cfn_events WHERE stack_id=? AND sequence<? ORDER BY sequence DESC LIMIT ?",
        )
        .map_err(sql)?;
    let mut rows = stmt
        .query(params![id, before, rules::PAGE_SIZE + 1])
        .map_err(sql)?;
    let mut out = String::from("<StackEvents>");
    let mut count = 0;
    let mut last = String::new();
    let mut more = false;
    while let Some(row) = rows.next().map_err(sql)? {
        let field = |i: usize| row.get::<_, String>(i).map_err(sql);
        let event = field(0)?;
        let logical = field(1)?;
        let physical = field(2)?;
        let kind = field(3)?;
        let timestamp = field(4)?;
        let status = field(5)?;
        let reason = field(6)?;
        if count == rules::PAGE_SIZE {
            more = true;
            break;
        }
        out.push_str("<member>");
        for (key, value) in [
            ("StackId", &id),
            ("EventId", &event),
            ("StackName", &stack),
            ("LogicalResourceId", &logical),
            ("PhysicalResourceId", &physical),
            ("ResourceType", &kind),
            ("Timestamp", &timestamp),
            ("ResourceStatus", &status),
        ] {
            out.push_str(&format!("<{key}>{}</{key}>", escape(value)));
        }
        if !reason.is_empty() {
            out.push_str(&format!(
                "<ResourceStatusReason>{}</ResourceStatusReason>",
                escape(&reason)
            ));
        }
        out.push_str("</member>");
        count += 1;
        last = event;
    }
    out.push_str("</StackEvents>");
    if more {
        out.push_str(&format!("<NextToken>{}</NextToken>", escape(&last)));
    }
    Ok(out)
}
