use super::{Error, PROJECT, ROOT, cloudsql, internal, invalid};
use base64::{
    Engine,
    alphabet::URL_SAFE,
    engine::{GeneralPurpose, general_purpose::NO_PAD},
};
use rusqlite::{OptionalExtension, ToSql, Transaction, params_from_iter};
use serde_json::{Value, json};

pub(super) struct Operation {
    pub id: String,
    pub kind: String,
    pub target: String,
    pub created: String,
    pub ended: String,
    pub failure: String,
}

impl Operation {
    fn read(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            id: row.get(1)?,
            kind: row.get(2)?,
            target: row.get(3)?,
            created: row.get(4)?,
            ended: row.get(5)?,
            failure: row.get(6)?,
        })
    }
    pub fn show(self) -> Value {
        let status = if self.ended.is_empty() {
            "PENDING"
        } else {
            "DONE"
        };
        let mut op = json!({
            "kind":"sql#operation","name":self.id,"operationType":self.kind,"status":status,
            "insertTime":self.created,"targetId":self.target,"targetProject":PROJECT,
            "targetLink":format!("{ROOT}{PROJECT}/instances/{}",self.target),
            "selfLink":format!("{ROOT}{PROJECT}/operations/{}",self.id)
        });
        if let Some(message) = cloudsql::warning(&self.kind, &self.ended) {
            op["apiWarning"] = json!({"code":"SQL_API_WARNING_CODE_UNSPECIFIED","message":message});
        }
        if !self.ended.is_empty() {
            op["endTime"] = json!(self.ended);
            if self.failure.is_empty() {
                op["startTime"] = json!(self.created);
            } else {
                op["error"] = json!({"kind":"sql#operationErrors","errors":[{
                    "kind":"sql#operationError","code":"WITHDRAWN","message":self.failure
                }]});
            }
        }
        op
    }
}

pub(super) fn get(tx: &Transaction<'_>, id: &str) -> Result<Value, Error> {
    tx.query_row(
        "SELECT seq,id,type,target,created,ended,failure FROM gcp_sql_operations WHERE project=? AND id=?",
        [PROJECT.get(),id],Operation::read,
    ).optional().map_err(internal)?.map(Operation::show).ok_or_else(||Error{
        code:404,reason:"operationDoesNotExist",message:"The Cloud SQL instance operation does not exist.".into()
    })
}

pub(super) fn list(tx: &Transaction<'_>, query: &super::Query) -> Result<Value, Error> {
    let name = query.get("instance");
    page(
        tx,
        query,
        "sql#operationsList",
        "SELECT seq,id,type,target,created,ended,failure FROM gcp_sql_operations WHERE project=? AND (?='' OR target=?)",
        &[PROJECT.get(), name, name],
        |row| Operation::read(row).map(Operation::show),
    )
}

pub(super) fn instances(tx: &Transaction<'_>, query: &super::Query) -> Result<Value, Error> {
    page(
        tx,
        query,
        "sql#instancesList",
        "SELECT seq,spec,created FROM gcp_sql_instances WHERE project=?",
        &[PROJECT.get()],
        |row| super::Stored::read(row).map(super::Stored::show),
    )
}

fn page(
    tx: &Transaction<'_>,
    query: &super::Query,
    kind: &str,
    select: &str,
    values: &[&str],
    show: impl Fn(&rusqlite::Row<'_>) -> rusqlite::Result<Value>,
) -> Result<Value, Error> {
    // Go's RawURLEncoding ignores line breaks and unused trailing bits.
    const TOKEN: GeneralPurpose =
        GeneralPurpose::new(&URL_SAFE, NO_PAD.with_decode_allow_trailing_bits(true));
    let size = cloudsql::page_size(query.get("maxResults"))?;
    let scope = crate::rest::go_json(&json!([kind, values])).map_err(internal)?;
    let before = match query.get("pageToken") {
        "" => 1_i64 << 62,
        token => TOKEN
            .decode(token.replace(['\r', '\n'], ""))
            .ok()
            .and_then(|v| String::from_utf8(v).ok())
            .and_then(|s| s.strip_prefix(&scope)?.parse::<i64>().ok())
            .ok_or_else(|| invalid("pageToken is not a token of this list."))?,
    };
    let mut stmt = tx
        .prepare(&format!("{select} AND seq<? ORDER BY seq DESC LIMIT ?"))
        .map_err(internal)?;
    let limit = size as i64 + 1;
    let bounds: [&dyn ToSql; 2] = [&before, &limit];
    let params = values.iter().map(|v| v as &dyn ToSql).chain(bounds);
    let mut rows = stmt.query(params_from_iter(params)).map_err(internal)?;
    let mut reply = json!({"kind":kind});
    let mut items = Vec::new();
    let mut last = before;
    while let Some(row) = rows.next().map_err(internal)? {
        if items.len() == size {
            reply["nextPageToken"] = json!(TOKEN.encode(format!("{scope}{last}")));
            break;
        }
        last = row.get(0).map_err(internal)?;
        items.push(show(row).map_err(internal)?);
    }
    reply["items"] = Value::Array(items);
    Ok(reply)
}
