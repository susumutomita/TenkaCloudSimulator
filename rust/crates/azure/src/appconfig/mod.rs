//! App Configuration operations within the caller's authorized ARM transaction.
//! The caller checks the addressed body, supplies Host time and fresh ETags,
//! and rolls back the transaction on any error, including a late quota failure.
mod names;
pub use names::{handle, owner_refused};
use rusqlite::{Transaction, params};
use tenka_sim_rules::azure::appconfig::{
    Action, Change, Conditions, Fields, Record, Refusal, address, decide,
};

#[derive(Debug)]
pub enum Error {
    Database(rusqlite::Error),
    Tags(serde_json::Error),
    Rejected(Refusal),
    UnexpectedRowCount,
}

impl From<rusqlite::Error> for Error {
    fn from(e: rusqlite::Error) -> Self {
        Self::Database(e)
    }
}
impl From<Refusal> for Error {
    fn from(e: Refusal) -> Self {
        Self::Rejected(e)
    }
}

#[derive(Debug)]
pub struct Entry {
    pub key: String,
    pub label: String,
    pub record: Record,
}

#[derive(Debug)]
pub struct Page {
    pub items: Vec<Entry>,
    /// Last returned address, only when a further matching row exists.
    pub next: Option<(String, String)>,
}

pub struct Store<'a> {
    pub tx: &'a Transaction<'a>,
    pub id: &'a str,
    pub now_ms: i64,
    pub free: bool,
}

fn one(rows: usize) -> Result<(), Error> {
    if rows == 1 {
        Ok(())
    } else {
        Err(Error::UnexpectedRowCount)
    }
}

impl Store<'_> {
    fn expire(&self) -> Result<(), Error> {
        let days = if self.free { 7 } else { 30 };
        self.tx.execute(
            "DELETE FROM azure_appconfig_revisions WHERE store=? AND until<=?",
            params![self.id, self.now_ms - days * 86_400_000i64],
        )?;
        self.tx.execute(
            "DELETE FROM azure_appconfig_snapshots WHERE store=? AND expires<=?",
            params![self.id, self.now_ms],
        )?;
        Ok(())
    }

    fn find(&self, key: &str, label: &str, at: Option<i64>) -> Result<Option<Record>, Error> {
        let mut stmt = self.tx.prepare(
            "SELECT etag,locked,modified,content_type,value,tags,description
             FROM azure_appconfig_revisions WHERE store=?1 AND key=?2 AND label=?3
             AND ((?4 IS NULL AND until IS NULL) OR
                  (modified<=?4 AND (until IS NULL OR until>?4)))",
        )?;
        let mut rows = stmt.query(params![self.id, key, label, at])?;
        rows.next()?.map(Self::decode).transpose()
    }

    fn decode(row: &rusqlite::Row<'_>) -> Result<Record, Error> {
        let tags: String = row.get(5)?;
        Ok(Record {
            etag: row.get(0)?,
            locked: row.get(1)?,
            modified: row.get(2)?,
            fields: Fields {
                content_type: row.get(3)?,
                value: row.get(4)?,
                tags: serde_json::from_str(&tags).map_err(Error::Tags)?,
                description: row.get(6)?,
            },
        })
    }

    /// A non-snapshot /kv page. The caller validates filters and decodes
    /// the continuation before passing the predicate and address here.
    pub fn key_values(
        &self,
        at: Option<i64>,
        after: Option<(&str, &str)>,
        matches: impl Fn(&Entry) -> bool,
    ) -> Result<Page, Error> {
        self.expire()?;
        // Empty keys are invalid, so the first page can start before all keys.
        let (key, label) = after.unwrap_or_default();
        let mut stmt = self.tx.prepare(
            "SELECT etag,locked,modified,content_type,value,tags,description,key,label
             FROM azure_appconfig_revisions WHERE store=?1 AND (key,label)>(?2,?3)
             AND ((?4 IS NULL AND until IS NULL) OR
                  (modified<=?4 AND (until IS NULL OR until>?4)))
             ORDER BY key,label",
        )?;
        let mut rows = stmt.query(params![self.id, key, label, at])?;
        let mut items: Vec<Entry> = Vec::new();
        while let Some(row) = rows.next()? {
            let entry = Entry {
                key: row.get(7)?,
                label: row.get(8)?,
                record: Self::decode(row)?,
            };
            if !matches(&entry) {
                continue;
            }
            if items.len() == 100 {
                let next = items.last().map(|e| (e.key.clone(), e.label.clone()));
                return Ok(Page { items, next });
            }
            items.push(entry);
        }
        Ok(Page { items, next: None })
    }

    pub fn get_at(
        &self,
        key: &str,
        label: &str,
        at: i64,
        conditions: Conditions<'_>,
    ) -> Result<Record, Error> {
        self.expire()?;
        let old = self.find(key, address(key, label)?, Some(at))?;
        decide(Action::Get, old.as_ref(), conditions)?;
        old.ok_or(Refusal::NotFound.into())
    }

    /// Returns the previous record on delete and None for an absent delete.
    pub fn apply(
        &self,
        key: &str,
        label: &str,
        action: Action,
        conditions: Conditions<'_>,
        new_etag: impl FnOnce() -> String,
    ) -> Result<Option<Record>, Error> {
        self.expire()?;
        let label = address(key, label)?;
        let old = self.find(key, label, None)?;
        let change = decide(action, old.as_ref(), conditions)?;
        let modified = old
            .as_ref()
            .map_or(self.now_ms, |r| self.now_ms.max(r.modified));
        let (fields, locked) = match change {
            Change::Keep => return Ok(old),
            Change::End => {
                self.end(key, label, modified)?;
                return Ok(old);
            }
            Change::Save(fields, locked) => (fields, locked),
        };
        let size = fields.size(key, label)?;
        if old.is_some() {
            self.end(key, label, modified)?;
        } else {
            let count: i64 = self.tx.query_row(
                "SELECT count(*) FROM azure_appconfig_revisions WHERE store=? AND until IS NULL",
                [self.id],
                |r| r.get(0),
            )?;
            if count >= 1000 {
                return Err(Refusal::OverQuota.into());
            }
        }
        let etag = new_etag();
        // Match encoding/json's sorted map and HTML-sensitive string escapes.
        let tags = serde_json::to_string(&fields.tags)
            .map_err(Error::Tags)?
            .replace('&', r"\u0026")
            .replace('<', r"\u003c")
            .replace('>', r"\u003e")
            .replace('\u{2028}', r"\u2028")
            .replace('\u{2029}', r"\u2029");
        one(self.tx.execute(
            "INSERT INTO azure_appconfig_revisions
            (store,size,key,label,etag,locked,modified,content_type,value,tags,description)
            VALUES(?,?,?,?,?,?,?,?,?,?,?)",
            params![
                self.id,
                size as i64,
                key,
                label,
                etag,
                locked,
                modified,
                fields.content_type,
                fields.value,
                tags,
                fields.description
            ],
        )?)?;
        self.budget()?;
        Ok(Some(Record {
            fields,
            locked,
            modified,
            etag,
        }))
    }

    fn end(&self, key: &str, label: &str, modified: i64) -> Result<(), Error> {
        one(self.tx.execute(
            "UPDATE azure_appconfig_revisions SET until=?
            WHERE store=? AND key=? AND label=? AND until IS NULL",
            params![modified, self.id, key, label],
        )?)
    }

    fn budget(&self) -> Result<(), Error> {
        const MAX: i64 = 32 << 20;
        self.tx.execute(
            "DELETE FROM azure_appconfig_revisions WHERE seq IN (SELECT seq FROM (
            SELECT seq,row_number() OVER newest AS n,sum(size) OVER newest AS bytes
            FROM azure_appconfig_revisions WHERE store=? AND until IS NOT NULL
            WINDOW newest AS (ORDER BY until DESC,seq DESC)) WHERE n>? OR bytes>?)",
            params![self.id, 5000, 8 << 20],
        )?;
        let (live,history):(i64,i64)=self.tx.query_row("SELECT
            (SELECT coalesce(sum(size+256),0) FROM azure_appconfig_revisions WHERE until IS NULL)
            +(SELECT coalesce(sum(cost),0) FROM azure_appconfig_snapshots),
            (SELECT coalesce(sum(size+256),0) FROM azure_appconfig_revisions WHERE until IS NOT NULL)",
            [],|r|Ok((r.get(0)?,r.get(1)?)))?;
        if history > MAX {
            self.tx.execute("DELETE FROM azure_appconfig_revisions WHERE seq IN (SELECT seq FROM (
                SELECT seq,sum(size+256) OVER (ORDER BY until,seq)-size-256 AS older FROM (
                SELECT seq,until,size FROM azure_appconfig_revisions WHERE until IS NOT NULL ORDER BY until,seq LIMIT 100))
                WHERE older<?)",[history-MAX])?;
        }
        if live > MAX {
            return Err(Refusal::OverQuota.into());
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn database() -> rusqlite::Connection {
        let db = rusqlite::Connection::open_in_memory().unwrap();
        db.execute_batch(
            "CREATE TABLE azure_arm_resources(key TEXT PRIMARY KEY);
                          INSERT INTO azure_arm_resources VALUES('sample');",
        )
        .unwrap();
        for statement in include_str!("../../../../generated/schema/default.sql").split(';') {
            if statement
                .trim_start()
                .starts_with("CREATE TABLE azure_appconfig_")
                || statement
                    .trim_start()
                    .starts_with("CREATE UNIQUE INDEX azure_appconfig_")
            {
                db.execute_batch(statement).unwrap();
            }
        }

        db
    }

    #[test]
    fn filtered_page_resumes_at_label_and_preserves_history() {
        let mut db = database();
        let tx = db.transaction().unwrap();
        let mut store = Store {
            tx: &tx,
            id: "sample",
            now_ms: 100,
            free: false,
        };
        for i in (0..=100).rev() {
            store
                .apply(
                    "theme",
                    &format!("{i:03}"),
                    Action::Put(Fields::default()),
                    Conditions::default(),
                    || format!("tag{i}"),
                )
                .unwrap();
        }
        let first = store.key_values(None, None, |_| true).unwrap();
        assert_eq!(first.items.len(), 100);
        let (k, l) = first.next.unwrap();
        assert_eq!((k.as_str(), l.as_str()), ("theme", "099"));
        let last = store.key_values(None, Some((&k, &l)), |_| true).unwrap();
        assert_eq!(last.items.len(), 1);
        assert_eq!(last.items[0].label, "100");
        assert!(last.next.is_none());
        let filtered = store.key_values(None, None, |e| e.label != "000").unwrap();
        assert_eq!(filtered.items.len(), 100);
        assert_eq!(filtered.items[0].label, "001");
        assert!(filtered.next.is_none());
        store.now_ms = 200;
        store
            .apply(
                "theme",
                "100",
                Action::Delete,
                Conditions::default(),
                || "unused".into(),
            )
            .unwrap();
        assert!(
            store
                .key_values(None, None, |_| true)
                .unwrap()
                .next
                .is_none()
        );
        assert!(
            store
                .key_values(Some(199), None, |_| true)
                .unwrap()
                .next
                .is_some()
        );
        assert!(
            store
                .key_values(Some(200), None, |_| true)
                .unwrap()
                .next
                .is_none()
        );
    }

    #[test]
    fn revision_boundaries_survive_a_backward_clock() {
        let mut db = database();
        let tx = db.transaction().unwrap();
        let mut store = Store {
            tx: &tx,
            id: "sample",
            now_ms: 100,
            free: false,
        };
        let put = Action::Put(Fields {
            value: Some("blue".into()),
            ..Default::default()
        });
        store
            .apply("theme", "", put, Conditions::default(), || "one".into())
            .unwrap();
        store.now_ms = 90;
        let locked = store
            .apply(
                "theme",
                "\0",
                Action::Lock(true),
                Conditions::default(),
                || "two".into(),
            )
            .unwrap()
            .unwrap();
        assert_eq!(locked.modified, 100);
        assert!(matches!(
            store.get_at("theme", "", 99, Conditions::default()),
            Err(Error::Rejected(Refusal::NotFound))
        ));
        assert_eq!(
            store
                .get_at("theme", "", 100, Conditions::default())
                .unwrap(),
            locked
        );
        let count: i64 = tx
            .query_row(
                "SELECT count(*) FROM azure_appconfig_revisions WHERE until=100",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(count, 1);
    }
}
