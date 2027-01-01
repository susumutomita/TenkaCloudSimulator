//! Operations, and the pages of every list. An operation without an end is
//! PENDING. It waits for its instance or, if child is not 0, for that child,
//! and ends when what it should create is deleted.
use super::{Call, PROJECT, ROOT, Result, broken, error, invalid, rules};
use crate::{front::first, rest::go_json, retention::History};
use base64::Engine;
use base64::alphabet::URL_SAFE;
use base64::engine::general_purpose::{GeneralPurpose, NO_PAD};
use rusqlite::{OptionalExtension, Row, ToSql, params};
use serde_json::{Value, json};
use tenka_sim_core::id::random_text;

const COLUMNS: &str = "seq, id, type, target, created, ended, failure";

/// As Go reads a token: bits behind the last byte are lost, and so are line ends.
const TOKEN: GeneralPurpose =
    GeneralPurpose::new(&URL_SAFE, NO_PAD.with_decode_allow_trailing_bits(true));

struct Operation {
    id: String,
    kind: String,
    target: String,
    created: String,
    ended: String,
    failure: String,
}

impl Operation {
    fn read(row: &Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            id: row.get(1)?,
            kind: row.get(2)?,
            target: row.get(3)?,
            created: row.get(4)?,
            ended: row.get(5)?,
            failure: row.get(6)?,
        })
    }

    fn show(&self) -> Value {
        let has_ended = !self.ended.is_empty();
        let mut out = json!({
            "kind": "sql#operation", "name": self.id, "operationType": self.kind,
            "status": if has_ended { "DONE" } else { "PENDING" }, "insertTime": self.created,
            "targetId": self.target, "targetProject": PROJECT,
            "targetLink": format!("{ROOT}{PROJECT}/instances/{}", self.target),
            "selfLink": format!("{ROOT}{PROJECT}/operations/{}", self.id),
        });
        if let Some(message) = rules::warning(&self.kind, has_ended) {
            out["apiWarning"] =
                json!({"code": "SQL_API_WARNING_CODE_UNSPECIFIED", "message": message});
        }
        if has_ended {
            out["endTime"] = json!(self.ended);
        }
        if !self.failure.is_empty() {
            out["error"] = json!({"kind": "sql#operationErrors", "errors": [
                {"kind": "sql#operationError", "code": "WITHDRAWN", "message": self.failure}]});
        } else if has_ended {
            out["startTime"] = json!(self.created);
        }
        out
    }
}

impl Call<'_> {
    fn record(
        &self,
        kind: &str,
        target: &str,
        instance: i64,
        child: i64,
        ended: String,
    ) -> Result<Value> {
        let operation = Operation {
            id: random_text(self.host).map_err(|_| broken())?,
            kind: kind.into(),
            target: target.into(),
            created: self.stamp(),
            ended,
            failure: String::new(),
        };
        self.tx.execute(
            "INSERT INTO gcp_sql_operations(project, id, type, target, instance, child, created, ended) VALUES(?,?,?,?,?,?,?,?)",
            params![PROJECT, operation.id, kind, target, instance, child, operation.created, operation.ended],
        )?;
        History::CloudSql.newest(self.tx, PROJECT.get(), rules::MOST_OPERATIONS)?;
        Ok(operation.show())
    }

    /// Records an operation that needs the database server.
    pub(super) fn begin(
        &self,
        kind: &str,
        target: &str,
        instance: i64,
        child: i64,
    ) -> Result<Value> {
        self.record(kind, target, instance, child, String::new())
    }

    /// Records an operation that this transaction has carried out.
    pub(super) fn finish(&self, kind: &str, target: &str, instance: i64) -> Result<Value> {
        self.record(kind, target, instance, 0, self.stamp())
    }

    /// Ends the operations that wait for what is now deleted: one child of an
    /// instance, or the instance with all that it held.
    pub(super) fn withdraw(&self, instance: i64, child: Option<i64>) -> Result<()> {
        self.tx.execute(
            "UPDATE gcp_sql_operations SET ended=?1, failure=?2 WHERE ended='' AND instance=?3 AND child=coalesce(?4, child)",
            params![self.stamp(), rules::WITHDRAWN, instance, child],
        )?;
        Ok(())
    }

    pub(super) fn get_operation(&self) -> Result<Value> {
        let found = self
            .tx
            .query_row(
                &format!("SELECT {COLUMNS} FROM gcp_sql_operations WHERE project=? AND id=?"),
                [PROJECT.get(), &self.ids[0]],
                Operation::read,
            )
            .optional()?;
        let operation = found.ok_or_else(|| {
            error(
                404,
                "operationDoesNotExist",
                "The Cloud SQL instance operation does not exist.",
            )
        })?;
        Ok(operation.show())
    }

    pub(super) fn list_operations(&self) -> Result<Value> {
        let instance = first(&self.query, "instance");
        self.page(
            "sql#operationsList",
            &format!(
                "SELECT {COLUMNS} FROM gcp_sql_operations WHERE project=? AND (?='' OR target=?)"
            ),
            &[&PROJECT.get(), &instance, &instance],
            json!([PROJECT, instance, instance]),
            |row| Ok((row.get(0)?, Operation::read(row)?.show())),
        )
    }

    /// One page of the rows that select gives with values, the newest one first.
    /// A token is the position of the last row that was returned, after the name
    /// of the list and the values, so no other list accepts it.
    pub(super) fn page(
        &self,
        name: &str,
        select: &str,
        values: &[&dyn ToSql],
        scope: Value,
        show: impl Fn(&Row<'_>) -> Result<(i64, Value)>,
    ) -> Result<Value> {
        let scope = go_json(&json!([name, scope]))?;
        let size = rules::page_size(first(&self.query, "maxResults"))?;
        let mut before = match first(&self.query, "pageToken") {
            "" => 1 << 62,
            token => TOKEN
                .decode(token.replace(['\r', '\n'], ""))
                .ok()
                .and_then(|raw| String::from_utf8(raw).ok())
                .and_then(|text| text.strip_prefix(&scope)?.parse::<i64>().ok())
                .ok_or_else(|| invalid("pageToken is not a token of this list."))?,
        };
        let mut statement = self
            .tx
            .prepare(&format!("{select} AND seq<? ORDER BY seq DESC LIMIT ?"))?;
        let limit = size + 1;
        let rest: [&dyn ToSql; 2] = [&before, &limit];
        let all = values.iter().chain(&rest).copied();
        let mut items = statement
            .query(rusqlite::params_from_iter(all))?
            .and_then(show)
            .collect::<Result<Vec<_>>>()?;
        let mut reply = json!({"kind": name});
        if items.len() as i64 == limit {
            items.pop();
            before = items.last().map_or(before, |item| item.0);
            reply["nextPageToken"] = TOKEN.encode(format!("{scope}{before}")).into();
        }
        reply["items"] = items.into_iter().map(|item| item.1).collect();
        Ok(reply)
    }
}
