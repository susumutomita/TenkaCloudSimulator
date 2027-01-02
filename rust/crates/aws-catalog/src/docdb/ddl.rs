//! Collection and index commands run inside the command's transaction.
//! Cursor invalidation is deferred until commit by Tx::dropped.
use super::{
    Error, Fields, Result, Tx,
    bson::{self, B, Doc},
    query::{self, Query},
    store::{Collection, Index},
    work_error,
};

mod indexes;
#[cfg(test)]
mod tests;

const DEFAULT_BATCH: i64 = 200;
const INDEX_VERSION: i32 = 3;

fn id_index() -> Doc {
    vec![
        ("v".into(), B::Int(INDEX_VERSION)),
        ("key".into(), B::Doc(vec![("_id".into(), B::Int(1))])),
        ("name".into(), B::String("_id_".into())),
    ]
}

fn missing() -> Error {
    Error(26, "ns not found".into())
}

impl Tx<'_> {
    pub(super) fn ddl(&mut self, cmd: &str, f: &mut Fields<'_>) -> Result<Doc> {
        match cmd {
            "ping" => {
                let _ = f.any(cmd);
                Ok(vec![])
            }
            "endSessions" => {
                let _ = f.array(cmd);
                Ok(vec![])
            }
            "listDatabases" => self.list_databases(f),
            "listCollections" => self.list_collections(f),
            "create" => {
                let name = f.string(cmd);
                if let Some(existing) = self.collection(name, false)? {
                    return Err(Error(
                        48,
                        format!("Collection {} already exists.", existing.ns),
                    ));
                }
                let _ = self.collection(name, true)?;
                Ok(vec![])
            }
            "drop" => {
                let c = self.collection(f.string(cmd), false)?.ok_or_else(missing)?;
                self.dropped(&c.ns, "");
                self.conn
                    .execute("DELETE FROM aws_docdb_collections WHERE id=?", [c.id])?;
                Ok(vec![
                    ("nIndexesWas".into(), B::Int(c.indexes.len() as i32 + 1)),
                    ("ns".into(), B::String(c.ns)),
                ])
            }
            "dropDatabase" => {
                let _ = f.any(cmd);
                self.dropped("", &format!("{}.", self.db));
                self.conn.execute(
                    "DELETE FROM aws_docdb_collections WHERE owner=? AND db=?",
                    (self.owner, &self.db),
                )?;
                Ok(vec![("dropped".into(), B::String(self.db.clone()))])
            }
            "createIndexes" => self.create_indexes(f),
            "listIndexes" => self.list_indexes(f),
            "dropIndexes" => self.drop_indexes(f),
            _ => Err(Error(
                59,
                format!("no such command: '{cmd:.128}'. The simulator does not serve it."),
            )),
        }
    }

    fn list_databases(&mut self, f: &mut Fields<'_>) -> Result<Doc> {
        let _ = f.any("listDatabases");
        let names = f.flag("nameOnly");
        let query = Query::new(&mut self.work, f.doc("filter"))?;
        if self.db != "admin" {
            return Err(Error(
                13,
                "listDatabases may only be run against the admin database.".into(),
            ));
        }
        let mut select = self.conn.prepare(
            "SELECT c.db, coalesce(sum(d.size),0)
             FROM aws_docdb_collections c
             LEFT JOIN aws_docdb_documents d ON d.collection=c.id
             WHERE c.owner=? GROUP BY c.db ORDER BY c.db",
        )?;
        let mut rows = select.query([self.owner])?;
        let mut total = 0;
        let mut listed = vec![];
        while let Some(row) = rows.next()? {
            let size: i64 = row.get(1)?;
            let mut database = vec![
                ("name".into(), B::String(row.get(0)?)),
                ("sizeOnDisk".into(), B::Long(size)),
                ("empty".into(), B::Bool(size == 0)),
            ];
            if !query.matches(&mut self.work, &database) {
                continue;
            }
            total += size;
            if names {
                database.truncate(1);
            }
            listed.push(B::Doc(database));
        }
        let mut reply = vec![("databases".into(), B::Array(listed))];
        if !names {
            reply.push(("totalSize".into(), B::Long(total)));
        }
        Ok(reply)
    }

    fn list_collections(&mut self, f: &mut Fields<'_>) -> Result<Doc> {
        let _ = f.any("listCollections");
        let names = f.flag("nameOnly");
        let mut size = f.document("cursor");
        let batch = size.number("batchSize", DEFAULT_BATCH);
        let query = Query::new(&mut self.work, f.doc("filter"))?;
        size.done()?;
        let mut listed = vec![];
        {
            let mut select = self.conn.prepare(
                "SELECT name FROM aws_docdb_collections WHERE owner=? AND db=? ORDER BY name",
            )?;
            let mut rows = select.query((self.owner, &self.db))?;
            while let Some(row) = rows.next()? {
                let mut collection = vec![
                    ("name".into(), B::String(row.get(0)?)),
                    ("type".into(), B::String("collection".into())),
                    ("options".into(), B::Doc(vec![])),
                    (
                        "info".into(),
                        B::Doc(vec![("readOnly".into(), B::Bool(false))]),
                    ),
                    ("idIndex".into(), B::Doc(id_index())),
                ];
                if !query.matches(&mut self.work, &collection) {
                    continue;
                }
                if names {
                    collection.truncate(2);
                }
                listed.push(bson::encode(&collection)?);
            }
        }
        f.done()?;
        self.cursor(
            format!("{}.$cmd.listCollections", self.db),
            listed,
            batch,
            false,
        )
    }
}
