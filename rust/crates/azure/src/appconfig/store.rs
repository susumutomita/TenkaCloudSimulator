//! The rows of a store. A row of azure_appconfig_revisions is one state of a
//! key-value: current while `until` is null, and history after that. The state
//! of a store at a past time is therefore a condition on the same rows.
use super::{
    problem::{INTERNAL, Problem, Result},
    request::Call,
};
use crate::dataplane::encode;
use rusqlite::{Row, ToSql, params};
use serde_json::{Value, json};
use tenka_sim_rules::azure::appconfig::{
    Content, KeyValue, MAX_ALL_HISTORY, MAX_HISTORY, MAX_HISTORY_BYTES, MAX_KEY_VALUES, MAX_STORED,
    ROW, Refusal, retention, snapshot,
};

/// The columns that a revision and an item of a snapshot share.
pub const CONTENT: &str = "size,key,label,etag,locked,modified,content_type,value,tags,description";

fn read(row: &Row<'_>) -> Result<KeyValue> {
    let tags: String = row.get(8)?;
    Ok(KeyValue {
        key: row.get(1)?,
        label: row.get(2)?,
        etag: row.get(3)?,
        locked: row.get(4)?,
        modified: row.get(5)?,
        content: Content {
            content_type: row.get(6)?,
            value: row.get(7)?,
            tags: serde_json::from_str(&tags)?,
            description: row.get(9)?,
        },
    })
}

pub fn wire(kv: &KeyValue) -> Value {
    let c = &kv.content;
    json!({
        "key": kv.key, "label": name(&kv.label), "etag": kv.etag, "locked": kv.locked,
        "last_modified": super::moment::stamp(kv.modified), "content_type": c.content_type,
        "value": c.value, "tags": c.tags, "description": c.description
    })
}

/// No label is null.
pub fn name(text: &str) -> Option<&str> {
    (!text.is_empty()).then_some(text)
}

pub fn one(rows: usize) -> Result<()> {
    if rows == 1 { Ok(()) } else { Err(INTERNAL) }
}

/// Where the key-values of a request are read from: a store now or at a past
/// time, its whole history, or a snapshot.
pub struct Source {
    pub from: String,
    pub values: Vec<Box<dyn ToSql>>,
}

impl Source {
    pub fn new(from: &str, value: impl ToSql + 'static) -> Self {
        Self {
            from: from.into(),
            values: vec![Box::new(value)],
        }
    }

    pub fn and(
        mut self,
        condition: &str,
        values: impl IntoIterator<Item = Box<dyn ToSql>>,
    ) -> Self {
        self.from += " AND ";
        self.from += condition;
        self.values.extend(values);
        self
    }
}

impl Call<'_> {
    pub fn current(&self) -> Source {
        let source = Source::new(
            "azure_appconfig_revisions WHERE store=?",
            self.store.clone(),
        );
        match self.target.at {
            None => source.and("until IS NULL", []),
            Some(at) => source.and(
                "modified<=? AND (until IS NULL OR until>?)",
                [Box::new(at) as _, Box::new(at) as _],
            ),
        }
    }

    pub fn find(&self, key: &str, label: &str) -> Result<Option<KeyValue>> {
        let values = [
            Box::new(key.to_owned()) as _,
            Box::new(label.to_owned()) as _,
        ];
        let mut found = None;
        self.scan(
            self.current().and("key=? AND label=?", values),
            "seq",
            |kv| {
                found = Some(kv);
                Ok(false)
            },
        )?;
        Ok(found)
    }

    /// Visit the key-values of a source until the visitor returns false.
    pub fn scan(
        &self,
        source: Source,
        order: &str,
        mut visit: impl FnMut(KeyValue) -> Result<bool>,
    ) -> Result<()> {
        let mut statement = self.tx.prepare(&format!(
            "SELECT {CONTENT} FROM {} ORDER BY {order}",
            source.from
        ))?;
        let mut rows = statement.query(rusqlite::params_from_iter(source.values))?;
        while let Some(row) = rows.next()? {
            if !visit(read(row)?)? {
                break;
            }
        }
        Ok(())
    }

    /// Delete the history and the archived snapshots whose time is over.
    pub fn expire(&self) -> Result<()> {
        self.tx.execute(
            "DELETE FROM azure_appconfig_revisions WHERE store=? AND until<=?",
            params![self.store, self.now - retention(self.free)],
        )?;
        self.tx.execute(
            "DELETE FROM azure_appconfig_snapshots WHERE store=? AND expires<=?",
            params![self.store, self.now],
        )?;
        Ok(())
    }

    /// Make the current state of a key-value history. The result is the time of
    /// the change: a clock that went back does not reorder the history.
    pub fn end(&self, kv: &KeyValue) -> Result<i64> {
        let until = kv.modified.max(self.now);
        one(self.tx.execute(
            "UPDATE azure_appconfig_revisions SET until=?
             WHERE store=? AND key=? AND label=? AND until IS NULL",
            params![until, self.store, kv.key, kv.label],
        )?)?;
        Ok(until)
    }

    /// Store a key-value as the current state in the place of the old one. It
    /// gets a new entity tag and the time of the change.
    pub fn save(&self, old: Option<&KeyValue>, kv: &mut KeyValue) -> Result<()> {
        kv.etag = self.etag()?;
        kv.modified = match old {
            Some(old) => self.end(old)?,
            None => {
                self.room(
                    "SELECT count(*) FROM azure_appconfig_revisions WHERE store=? AND until IS NULL",
                    MAX_KEY_VALUES,
                )?;
                self.now
            }
        };
        one(self.tx.execute(
            &format!(
                "INSERT INTO azure_appconfig_revisions(store,{CONTENT})
                 VALUES(?,?,?,?,?,?,?,?,?,?,?)"
            ),
            params![
                self.store,
                kv.size() as i64,
                kv.key,
                kv.label,
                kv.etag,
                kv.locked,
                kv.modified,
                kv.content.content_type,
                kv.content.value,
                encode(&json!(kv.content.tags)),
                kv.content.description
            ],
        )?)?;
        self.within_budget()
    }

    /// Refuse one more row when the count of the store is at its limit.
    pub fn room(&self, count: &str, limit: i64) -> Result<()> {
        let rows: i64 = self.tx.query_row(count, [&self.store], |row| row.get(0))?;
        if rows >= limit {
            return Err(Refusal::OverQuota.into());
        }
        Ok(())
    }

    /// Drop the oldest history of the store and then that of all stores beyond
    /// their limits, so that history never keeps a team from writing. Then
    /// refuse a write that takes the content of all stores over the limit. The
    /// transaction is rolled back then.
    pub fn within_budget(&self) -> Result<()> {
        self.tx.execute(
            "DELETE FROM azure_appconfig_revisions WHERE seq IN (SELECT seq FROM (
             SELECT seq, row_number() OVER newest AS n, sum(size) OVER newest AS bytes
             FROM azure_appconfig_revisions WHERE store=? AND until IS NOT NULL
             WINDOW newest AS (ORDER BY until DESC, seq DESC)) WHERE n>? OR bytes>?)",
            params![self.store, MAX_HISTORY, MAX_HISTORY_BYTES],
        )?;
        let (bytes, history): (i64, i64) = self.tx.query_row(
            "SELECT
             (SELECT coalesce(sum(size+?1),0) FROM azure_appconfig_revisions WHERE until IS NULL)+
             (SELECT coalesce(sum(cost),0) FROM azure_appconfig_snapshots),
             (SELECT coalesce(sum(size+?1),0) FROM azure_appconfig_revisions WHERE until IS NOT NULL)",
            [ROW],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )?;
        if history > MAX_ALL_HISTORY {
            // One write adds less than what 100 rows count at least.
            self.tx.execute(
                "DELETE FROM azure_appconfig_revisions WHERE seq IN (SELECT seq FROM (
                 SELECT seq, sum(size+?1) OVER (ORDER BY until,seq)-size-?1 AS older FROM (
                 SELECT seq,until,size FROM azure_appconfig_revisions
                 WHERE until IS NOT NULL ORDER BY until,seq LIMIT 100)) WHERE older<?2)",
                [ROW, history - MAX_ALL_HISTORY],
            )?;
        }
        if bytes > MAX_STORED {
            return Err(Refusal::OverQuota.into());
        }
        Ok(())
    }

    pub fn revision(&self, etag: &str) -> Result<i64> {
        self.tx
            .query_row(
                "SELECT seq FROM azure_appconfig_revisions WHERE etag=?",
                [etag],
                |row| row.get(0),
            )
            .map_err(Problem::from)
    }

    pub fn snapshots(&self, and: &str, value: &str) -> Result<Vec<Snapshot>> {
        let mut statement = self.tx.prepare(&format!(
            "SELECT seq,name,etag,created,modified,expires,retention,size,items,composition,filters,tags,description
             FROM azure_appconfig_snapshots WHERE store=? AND {and}"
        ))?;
        let mut rows = statement.query([self.store.as_str(), value])?;
        let mut found = Vec::new();
        while let Some(row) = rows.next()? {
            let (filters, tags): (String, String) = (row.get(10)?, row.get(11)?);
            found.push(Snapshot {
                seq: row.get(0)?,
                name: row.get(1)?,
                etag: row.get(2)?,
                created: row.get(3)?,
                modified: row.get(4)?,
                expires: row.get(5)?,
                retention: row.get(6)?,
                size: row.get(7)?,
                items: row.get(8)?,
                composition: row.get(9)?,
                filters: serde_json::from_str(&filters)?,
                tags: serde_json::from_str(&tags)?,
                description: row.get(12)?,
            });
        }
        Ok(found)
    }

    /// The snapshot that an address names.
    pub fn snapshot(&self, name: &[u8]) -> Result<Snapshot> {
        let name = std::str::from_utf8(name).map_err(|_| Refusal::NotFound)?;
        let found = self.snapshots("name=?", name)?.pop();
        Ok(found.ok_or(Refusal::NotFound)?)
    }
}

pub struct Snapshot {
    pub seq: i64,
    pub name: String,
    pub etag: String,
    pub created: i64,
    pub modified: i64,
    pub expires: Option<i64>,
    /// Seconds.
    pub retention: i64,
    pub size: i64,
    pub items: i64,
    pub composition: String,
    pub filters: Value,
    pub tags: Value,
    pub description: Option<String>,
}

impl Snapshot {
    pub fn wire(&self) -> Value {
        use super::moment::stamp;
        json!({
            "name": self.name, "etag": self.etag, "status": snapshot::status(self.expires),
            "created": stamp(self.created), "expires": self.expires.map(stamp),
            "retention_period": self.retention, "size": self.size, "items_count": self.items,
            "composition_type": self.composition, "filters": self.filters, "tags": self.tags,
            "description": self.description
        })
    }
}
