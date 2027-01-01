use super::{Error, PROJECT, ROOT, cloudsql, internal, invalid};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::{OptionalExtension, Transaction, params};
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
    let size = cloudsql::page_size(query.get("maxResults"))?;
    let scope = json!(["sql#operationsList", [PROJECT.get(), name, name]]).to_string();
    let before = match query.get("pageToken") {
        "" => 1_i64 << 62,
        token => URL_SAFE_NO_PAD
            .decode(token)
            .ok()
            .and_then(|v| String::from_utf8(v).ok())
            .and_then(|s| s.strip_prefix(&scope)?.parse::<i64>().ok())
            .ok_or_else(|| invalid("pageToken is not a token of this list."))?,
    };
    let mut stmt = tx
        .prepare(
            "SELECT seq,id,type,target,created,ended,failure FROM gcp_sql_operations
         WHERE project=?1 AND (?2='' OR target=?2) AND seq<?3 ORDER BY seq DESC LIMIT ?4",
        )
        .map_err(internal)?;
    let mut rows = stmt
        .query(params![PROJECT, name, before, size as i64 + 1])
        .map_err(internal)?;
    let mut reply = json!({"kind":"sql#operationsList"});
    let mut items = Vec::new();
    let mut last = before;
    while let Some(row) = rows.next().map_err(internal)? {
        if items.len() == size {
            reply["nextPageToken"] = json!(URL_SAFE_NO_PAD.encode(format!("{scope}{last}")));
            break;
        }
        last = row.get(0).map_err(internal)?;
        items.push(Operation::read(row).map_err(internal)?.show());
    }
    reply["items"] = Value::Array(items);
    Ok(reply)
}
