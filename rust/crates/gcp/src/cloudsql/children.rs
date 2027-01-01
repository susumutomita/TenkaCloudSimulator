//! Databases, users and backup runs. Their methods are the same.
use super::fields::{self, UNICODE};
use super::instances::Stored;
use super::{Call, Collection, PROJECT, Result, invalid};
use crate::{front::first, rest::go_json};
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, utf8_percent_encode};
use rusqlite::{OptionalExtension, params};
use serde_json::{Value, json};
use tenka_sim_rules::gcp::cloudsql::{BackupRun, Database, User, user_key};

/// What Go's url.PathEscape leaves as it is.
const SEGMENT: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~')
    .remove(b'$')
    .remove(b'&')
    .remove(b'+')
    .remove(b'=')
    .remove(b':')
    .remove(b'@');

/// A stored one with its output-only members.
fn show(of: Collection, instance: &Stored, key: &str, spec: &str) -> Result<Value> {
    let mut out: Value = serde_json::from_str(spec)?;
    out["instance"] = json!(instance.instance.name);
    let link = || {
        let id = utf8_percent_encode(key, SEGMENT);
        json!(format!("{}/{}/{id}", instance.link(), of.name()))
    };
    match of {
        Collection::Databases => {
            out["kind"] = json!("sql#database");
            out["project"] = json!(PROJECT);
            out["selfLink"] = link();
        }
        Collection::Users => {
            out["kind"] = json!("sql#user");
            out["project"] = json!(PROJECT);
        }
        Collection::BackupRuns => {
            out["kind"] = json!("sql#backupRun");
            out["type"] = json!("ON_DEMAND");
            out["status"] = json!("ENQUEUED");
            out["selfLink"] = link();
        }
    }
    Ok(out)
}

impl Call<'_> {
    pub(super) fn insert_child(&self, of: Collection) -> Result<Value> {
        let given = fields::child(of, self.body)?;
        let instance = self.instance()?;
        let (stored, last) = self.tx.query_row(
            "SELECT count(*), coalesce(max(CAST(key AS INTEGER)), 0) FROM gcp_sql_children WHERE instance=? AND kind=?",
            params![instance.seq, of.name()],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        of.room(stored)?;
        let parent = instance.parent();
        let (key, spec) = match of {
            Collection::Databases => {
                let database =
                    serde_json::from_value::<Database>(given)?.accept(&parent, UNICODE)?;
                (database.name.clone(), go_json(&database)?)
            }
            Collection::Users => {
                let user = serde_json::from_value::<User>(given)?.accept(&parent, UNICODE)?;
                (user_key(&user.name, &user.host), go_json(&user)?)
            }
            Collection::BackupRuns => {
                let millis = (self.now / 1_000_000) as i64;
                let run = serde_json::from_value::<BackupRun>(given)?;
                let run = run.accept(&parent, millis, last, self.stamp())?;
                (run.id.to_string(), go_json(&run)?)
            }
        };
        let seq = self
            .tx
            .query_row(
                "INSERT INTO gcp_sql_children(instance, kind, key, spec) VALUES(?,?,?,?) ON CONFLICT DO NOTHING RETURNING seq",
                params![instance.seq, of.name(), key, spec],
                |r| r.get(0),
            )
            .optional()?
            .ok_or_else(|| of.taken())?;
        self.begin(of.creates(), parent.name, instance.seq, seq)
    }

    /// The one that the request names, as its position, key and text.
    fn child(&self, of: Collection) -> Result<(Stored, i64, String, String)> {
        let name = match self.ids.get(1) {
            Some(id) => id,
            None => first(&self.query, "name"),
        };
        let key = match of {
            Collection::Users if name.is_empty() => {
                return Err(invalid("Name the user with the query parameter name.").into());
            }
            Collection::Users => user_key(name, first(&self.query, "host")),
            _ => name.to_owned(),
        };
        let instance = self.instance()?;
        let (seq, spec) = self
            .tx
            .query_row(
                "SELECT seq, spec FROM gcp_sql_children WHERE instance=? AND kind=? AND key=?",
                params![instance.seq, of.name(), key],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .optional()?
            .ok_or_else(|| of.missing())?;
        Ok((instance, seq, key, spec))
    }

    pub(super) fn get_child(&self, of: Collection) -> Result<Value> {
        let (instance, _, key, spec) = self.child(of)?;
        show(of, &instance, &key, &spec)
    }

    pub(super) fn delete_child(&self, of: Collection) -> Result<Value> {
        let (instance, seq, ..) = self.child(of)?;
        self.tx
            .execute("DELETE FROM gcp_sql_children WHERE seq=?", [seq])?;
        self.withdraw(instance.seq, Some(seq))?;
        self.finish(of.deletes(), &instance.instance.name, instance.seq)
    }

    pub(super) fn list_children(&self, of: Collection) -> Result<Value> {
        let instance = self.instance()?;
        self.page(
            of.list(),
            "SELECT seq, key, spec FROM gcp_sql_children WHERE instance=? AND kind=?",
            &[&instance.seq, &of.name()],
            json!([instance.seq, of.name()]),
            |row| {
                let (key, spec): (String, String) = (row.get(1)?, row.get(2)?);
                Ok((row.get(0)?, show(of, &instance, &key, &spec)?))
            },
        )
    }
}
