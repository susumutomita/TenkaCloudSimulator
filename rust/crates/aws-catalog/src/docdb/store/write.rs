use super::*;

impl Tx<'_> {
    pub(in crate::docdb) fn put(
        &mut self,
        c: &Collection,
        old: Option<&Row>,
        mut d: Doc,
    ) -> Result<Doc> {
        storable(&d)?;
        match d.iter().position(|(k, _)| k == "_id") {
            None => {
                let mut id = [0; 12];
                id[..4].copy_from_slice(&(self.now.div_euclid(1000) as u32).to_be_bytes());
                self.random(&mut id[4..])?;
                d.insert(0, ("_id".into(), B::Id(id)));
            }
            Some(i) => d[..=i].rotate_right(1),
        }
        if d[1..].iter().any(|(k, _)| k == "_id") {
            return Err(Error(
                2,
                "can't have multiple _id fields in one document".into(),
            ));
        }
        if matches!(d[0].1, B::Array(_) | B::Regex(..)) {
            return Err(Error(
                53,
                "The '_id' of a document must not be an array or a regular expression.".into(),
            ));
        }
        let raw = bson::encode(&d)?;
        if !self.work.spend(raw.len()) {
            return Err(work_error());
        }
        let key = bson::key(&d[0].1);
        index::check_length(c, "_id_", key.len())?;
        let mut size = raw.len() as i64;
        let mut entries: Vec<Entry<'_>> = Vec::new();
        for index in &c.indexes {
            let found = self.entries(c, index, &d)?;
            for entry in &found {
                size += entry.key.len() as i64 + KEY_HELD
            }
            if size > CLUSTER_BYTES {
                return Err(full());
            }
            entries.extend(found);
        }
        let id = if let Some(old) = old {
            let held: i64 = self.conn.query_row(
                "SELECT size FROM aws_docdb_documents WHERE id=?",
                [old.id],
                |r| r.get(0),
            )?;
            self.room(0, size.checked_sub(held).ok_or_else(full)?)?;
            self.conn.execute(
                "UPDATE aws_docdb_documents SET size=?,document=? WHERE id=?",
                params![size, raw, old.id],
            )?;
            self.conn
                .execute("DELETE FROM aws_docdb_keys WHERE document=?", [old.id])?;
            old.id
        } else {
            self.room(1, size)?;
            let inserted = self
                .conn
                .query_row(
                    "INSERT INTO aws_docdb_documents(owner,collection,key,size,document)
                 VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING RETURNING id",
                    params![self.owner, c.id, key, size, raw],
                    |r| r.get(0),
                )
                .optional()?;
            let Some(id) = inserted else {
                return Err(self.duplicate(
                    c,
                    "_id_",
                    &vec![("_id".into(), B::Int(1))],
                    vec![d[0].1.clone()],
                ));
            };
            id
        };
        self.hold(c, id, entries)?;
        Ok(d)
    }

    pub(in crate::docdb) fn remove(&mut self, r: &Row) -> Result<()> {
        let size: i64 = self.conn.query_row(
            "DELETE FROM aws_docdb_documents WHERE id=? RETURNING size",
            [r.id],
            |r| r.get(0),
        )?;
        if self.usage.is_some() {
            self.room(-1, size.checked_neg().ok_or_else(full)?)?
        }
        Ok(())
    }

    /// Only a modeled refusal can be isolated within a batch. A database or
    /// work-budget failure aborts the enclosing command transaction instead.
    pub(in crate::docdb) fn statement<T>(
        &mut self,
        write: impl FnOnce(&mut Self) -> Result<T>,
    ) -> Result<T> {
        self.conn.execute_batch("SAVEPOINT docdb")?;
        let before = self.usage;
        self.more.clear();
        let result = write(self);
        match &result {
            Err(err) if err.is_refusal() => {
                self.usage = before;
                self.conn
                    .execute_batch("ROLLBACK TO docdb; RELEASE docdb")?;
            }
            Ok(_) => self.conn.execute_batch("RELEASE docdb")?,
            Err(_) => (),
        }
        result
    }
}
