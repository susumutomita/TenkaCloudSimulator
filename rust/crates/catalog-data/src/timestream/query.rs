//! Read the rows of a statement and answer them page by page.
use super::{
    plan::{Column, Plan, ROWS, Source},
    snapshot::{self, Asked, Snapshot},
};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{Input, document, issue, refuse, reply, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::{Fault, Raw, encode},
    references::Result,
    store::{self, Row, read::find_arn},
    table::timestream::{prune, table_arn},
    value::Failure,
};
use time::OffsetDateTime;

/// The bytes of a complete result.
const RESULT: usize = 256 << 10;

fn time_text(stamp: i64) -> Result<String> {
    let at =
        OffsetDateTime::from_unix_timestamp_nanos(i128::from(stamp)).map_err(|_| internal())?;
    Ok(format!(
        "{} {:02}:{:02}:{:02}.{:09}",
        at.date(),
        at.hour(),
        at.minute(),
        at.second(),
        at.nanosecond()
    ))
}

struct Record {
    stamp: i64,
    dimensions: BTreeMap<String, String>,
    measure: String,
    kind: String,
    value: String,
}

fn cell(column: &Column, record: &Record) -> Result<Value> {
    let found = match column.source {
        Source::Time => Some(time_text(record.stamp)?),
        Source::Measure => Some(record.measure.clone()),
        Source::Value => (column.kind == record.kind).then(|| record.value.clone()),
        Source::Dimension => record.dimensions.get(&column.name).cloned(),
    };
    Ok(match found {
        Some(text) => json!({"ScalarValue": text}),
        None => json!({"NullValue": true}),
    })
}

/// The result as it is stored for its later pages.
fn read(tx: &Transaction<'_>, table: &Row, plan: &Plan) -> Result<Fields> {
    let order = if plan.descending { "DESC" } else { "ASC" };
    let mut statement = tx.prepare(&format!(
        "SELECT stamp,dims,measure,kind,value FROM aws_timestream_records WHERE table_seq=?1 AND (?2 IS NULL OR measure=?2) ORDER BY stamp {order},dims,measure LIMIT ?3"
    ))?;
    let mut found = statement.query(params![table.seq, plan.measure, plan.limit as i64])?;
    let mut rows = Vec::new();
    while let Some(row) = found.next()? {
        let dimensions: String = row.get(1)?;
        let record = Record {
            stamp: row.get(0)?,
            dimensions: serde_json::from_str(&dimensions).map_err(|_| internal())?,
            measure: row.get(2)?,
            kind: row.get(3)?,
            value: row.get(4)?,
        };
        let data = plan
            .columns
            .iter()
            .map(|column| cell(column, &record))
            .collect::<Result<Vec<_>>>()?;
        rows.push(json!({"Data": data}));
    }
    let columns: Vec<_> = plan
        .columns
        .iter()
        .map(|column| json!({"Name": column.name, "Type": {"ScalarType": column.kind}}))
        .collect();
    Ok(document(&json!({"Columns": columns, "Rows": rows}))?)
}

fn page_size(input: &Fields) -> std::result::Result<Option<usize>, Failure> {
    let size = match input.get("MaxRows") {
        None => return Ok(None),
        Some(Raw::Number(digits)) => digits.parse().ok(),
        Some(_) => None,
    };
    size.filter(|size| (1..=1000).contains(size))
        .map(Some)
        .ok_or_else(|| Fault::invalid("MaxRows must be between 1 and 1000.").into())
}

pub(super) fn serve(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let statement = text(q.input, "QueryString");
    let plan = Plan::parse(statement)?;
    let arn = table_arn(q, &plan.database, &plan.table)?;
    q.auth.authorize(&arn)?;
    if q.input.contains_key("QueryInsights") {
        return Err(Failure::from(Fault::invalid("QueryInsights is unavailable.")).into());
    }
    let size = page_size(q.input)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let table = find_arn(&tx, "timestream-write", &arn).map_err(|error| match error {
        store::Error::Database(rusqlite::Error::QueryReturnedNoRows) => store::Error::Modeled(
            Fault::invalid("The named Timestream table does not exist."),
            "ValidationException",
        ),
        error => error,
    })?;
    prune(&tx, &table, q.env.now)?;
    let asked = Asked {
        region: &q.call.region,
        principal: q.call.principal,
        table: table.seq,
        statement,
        client: text(q.input, "ClientToken"),
        size,
        now: q.env.now.unix_timestamp(),
    };
    snapshot::forget(&tx, asked.now)?;
    let next = text(q.input, "NextToken");
    let kept = if !next.is_empty() {
        Some(snapshot::resume(&tx, &asked, next)?)
    } else if !asked.client.is_empty() {
        snapshot::repeat(&tx, &asked)?
    } else {
        None
    };
    let shown = match kept {
        Some(snapshot) => snapshot,
        None => {
            let reply = read(&tx, &table, &plan)?;
            let bytes = encode(&Raw::Object(reply.clone())).map_err(Failure::from)?;
            if bytes.len() > RESULT {
                return Err(refuse(
                    "QueryExecutionException",
                    "The local result exceeds 256 KiB.",
                )
                .into());
            }
            let snapshot = Snapshot {
                id: issue(q, "hex:40")?,
                size: size.unwrap_or(ROWS),
                offset: 0,
                reply,
            };
            if !asked.client.is_empty() || snapshot.rows()?.len() > snapshot.size {
                let stored = String::from_utf8(bytes).map_err(|_| internal())?;
                snapshot.keep(&tx, &asked, &stored)?;
            }
            snapshot
        }
    };
    let rows = shown.rows()?;
    let end = (shown.offset + shown.size).min(rows.len());
    let page = rows.get(shown.offset..end).ok_or_else(internal)?;
    let mut out = Fields::from([
        ("QueryId".into(), Raw::String(shown.id.clone())),
        ("Rows".into(), Raw::Array(page.to_vec())),
    ]);
    if let Some(columns) = shown.reply.get("Columns") {
        out.insert("ColumnInfo".into(), columns.clone());
    }
    if end < rows.len() {
        let token = match shown.token(&tx, end)? {
            Some(token) => token,
            None => {
                let token = issue(q, "hex:40")?;
                shown.turn(&tx, end, &token)?;
                token
            }
        };
        out.insert("NextToken".into(), Raw::String(token));
    }
    mutation::commit(q.call.request, tx)?;
    reply(q, &tenka_sim_aws_catalog::attach::plain(&out)?)
}
