//! SQLite operations scoped to the cluster and transaction of one command.
//! Snapshot owners are negative and excluded from live storage accounting.
use super::{
    Error, Result, Tx,
    bson::{self, B, Doc},
    query::{self, Query},
    storable, work_error,
};
use rusqlite::{OptionalExtension, ToSql, params, params_from_iter};

mod index;
mod write;
pub(super) use index::{Entry, Index};
const CLUSTER_BYTES: i64 = 16 << 20;
pub(super) const KEY_HELD: i64 = 64;
const COLLECTIONS: i64 = 200;

pub(super) struct Collection {
    pub id: i64,
    pub ns: String,
    pub indexes: Vec<Index>,
}

pub(super) struct Row {
    pub id: i64,
    pub raw: Vec<u8>,
    pub d: Doc,
}

#[derive(Clone, Copy)]
pub(super) struct Usage {
    documents: i64,
    bytes: i64,
    all_documents: i64,
    all_bytes: i64,
}

pub(super) fn immutable() -> Error {
    Error(
        66,
        "Performing an update on the path '_id' would modify the immutable field '_id'".into(),
    )
}
fn full() -> Error {
    Error(14031,"The simulator holds at most 10000 documents and 16 MB in a cluster, and 40000 and 64 MB in all.".into())
}

impl Tx<'_> {
    pub(super) fn collection(&mut self, name: &str, create: bool) -> Result<Option<Collection>> {
        let ns = format!("{}.{name}", self.db);
        if name.is_empty()
            || ns.len() > 255
            || name.contains(['$', '\0'])
            || name.starts_with("system.")
            || name.starts_with('.')
            || name.ends_with('.')
        {
            return Err(Error(
                73,
                format!("Invalid namespace specified '{ns:.300}'"),
            ));
        }
        let id: Option<i64> = self
            .conn
            .query_row(
                "SELECT id FROM aws_docdb_collections WHERE owner=? AND db=? AND name=?",
                params![self.owner, self.db, name],
                |r| r.get(0),
            )
            .optional()?;
        let mut indexes = Vec::new();
        let id = if let Some(id) = id {
            let mut stmt = self
                .conn
                .prepare("SELECT id,spec FROM aws_docdb_indexes WHERE collection=? ORDER BY id")?;
            let mut rows = stmt.query([id])?;
            while let Some(row) = rows.next()? {
                let raw: Vec<u8> = row.get(1)?;
                indexes.push(Index::new(row.get(0)?, bson::decode(&raw)?));
            }
            id
        } else if create {
            let held: i64 = self.conn.query_row(
                "SELECT count(*) FROM aws_docdb_collections WHERE owner=?",
                [self.owner],
                |r| r.get(0),
            )?;
            if held >= COLLECTIONS {
                return Err(Error(
                    14031,
                    format!("The simulator holds at most {COLLECTIONS} collections in a cluster."),
                ));
            }
            let other:Option<String>=self.conn.query_row(
                "SELECT db FROM aws_docdb_collections WHERE owner=?1 AND db=?2 COLLATE NOCASE AND db<>?2 LIMIT 1",
                params![self.owner,self.db],|r|r.get(0)).optional()?;
            if let Some(db) = other {
                return Err(Error(
                    13297,
                    format!(
                        "db already exists with different case already have: [{db}] trying to create [{}]",
                        self.db
                    ),
                ));
            }
            self.conn.query_row(
                "INSERT INTO aws_docdb_collections(owner,db,name) VALUES(?,?,?) RETURNING id",
                params![self.owner, self.db, name],
                |r| r.get(0),
            )?
        } else {
            return Ok(None);
        };
        Ok(Some(Collection { id, ns, indexes }))
    }

    /// Callers skip this operation on a missing collection. Return false from
    /// the callback to stop at a limit without reading another document.
    pub(super) fn scan(
        &mut self,
        c: &Collection,
        query: Option<&Query>,
        mut each: impl FnMut(&mut Self, Row) -> Result<bool>,
    ) -> Result<()> {
        let mut sql = "SELECT id,document FROM aws_docdb_documents WHERE collection=?".to_string();
        let mut args: Vec<&dyn ToSql> = vec![&c.id];
        if let Some(ids) = query.and_then(|q| q.ids.as_ref()) {
            sql.push_str(" AND key IN (");
            for (i, key) in ids.iter().enumerate() {
                if i != 0 {
                    sql.push(',')
                }
                sql.push('?');
                args.push(key);
            }
            sql.push(')');
        }
        sql.push_str(" ORDER BY id");
        let conn = self.conn;
        let mut stmt = conn.prepare(&sql)?;
        let mut rows = stmt.query(params_from_iter(args))?;
        while let Some(row) = rows.next()? {
            let id = row.get(0)?;
            let raw: Vec<u8> = row.get(1)?;
            self.work.spend(500 + raw.len());
            let d = bson::decode(&raw)?;
            let matches = query.is_none_or(|q| q.matches(&mut self.work, &d));
            if self.work.exhausted() {
                return Err(work_error());
            }
            if matches && !each(self, Row { id, raw, d })? {
                break;
            }
        }
        Ok(())
    }

    pub(super) fn room(&mut self, documents: i64, bytes: i64) -> Result<()> {
        let mut usage=match self.usage{
            Some(u)=>u,
            None=>self.conn.query_row(
                "SELECT coalesce(sum(owner=?1),0),coalesce(sum(CASE WHEN owner=?1 THEN size END),0),
                 count(*),coalesce(sum(size),0) FROM aws_docdb_documents WHERE owner>0",
                [self.owner],|r|Ok(Usage{documents:r.get(0)?,bytes:r.get(1)?,all_documents:r.get(2)?,all_bytes:r.get(3)?}))?
        };
        usage.documents = usage.documents.checked_add(documents).ok_or_else(full)?;
        usage.bytes = usage.bytes.checked_add(bytes).ok_or_else(full)?;
        usage.all_documents = usage
            .all_documents
            .checked_add(documents)
            .ok_or_else(full)?;
        usage.all_bytes = usage.all_bytes.checked_add(bytes).ok_or_else(full)?;
        if documents > 0 && (usage.documents > 10_000 || usage.all_documents > 40_000)
            || bytes > 0 && (usage.bytes > CLUSTER_BYTES || usage.all_bytes > 64 << 20)
        {
            return Err(full());
        }
        self.usage = Some(usage);
        Ok(())
    }
}
