//! Keys are concatenated BSON comparison encodings. A sparse index skips an
//! entirely absent tuple, and a unique multikey index holds equal keys once
//! per document. Even a non-unique index checks key sizes and array expansion.
use super::*;
use std::collections::BTreeMap;

pub struct Index {
    pub id: i64,
    pub name: String,
    pub keys: Doc,
    pub paths: Vec<Vec<String>>,
    pub unique: bool,
    pub sparse: bool,
    pub spec: Doc,
}
impl Index {
    pub fn new(id: i64, spec: Doc) -> Self {
        let name = match bson::get(&spec, "name") {
            B::String(v) => v.clone(),
            _ => String::new(),
        };
        let keys = match bson::get(&spec, "key") {
            B::Doc(d) => d.clone(),
            _ => vec![],
        };
        let paths = keys
            .iter()
            .map(|(name, _)| name.split('.').map(str::to_owned).collect())
            .collect();
        Self {
            id,
            name,
            keys,
            paths,
            unique: bson::get(&spec, "unique") == &B::Bool(true),
            sparse: bson::get(&spec, "sparse") == &B::Bool(true),
            spec,
        }
    }
}
pub struct Entry<'i> {
    pub index: &'i Index,
    pub key: Vec<u8>,
    pub tuple: Vec<B>,
}

pub(super) fn check_length(c: &Collection, index: &str, n: usize) -> Result<()> {
    if n > 2048 {
        return Err(Error(
            17280,
            format!(
                "A key of the index '{index}' of {} is longer than 2048 bytes.",
                c.ns
            ),
        ));
    }
    Ok(())
}

impl Tx<'_> {
    pub(super) fn duplicate(
        &mut self,
        c: &Collection,
        index: &str,
        keys: &Doc,
        tuple: Vec<B>,
    ) -> Error {
        let value = keys.iter().map(|(k, _)| k.clone()).zip(tuple).collect();
        self.more = vec![
            ("keyPattern".into(), B::Doc(keys.clone())),
            ("keyValue".into(), B::Doc(value)),
        ];
        Error(
            11000,
            format!(
                "E11000 duplicate key error collection: {} index: {index}",
                c.ns
            ),
        )
    }

    pub(in crate::docdb) fn entries<'i>(
        &mut self,
        c: &Collection,
        index: &'i Index,
        d: &Doc,
    ) -> Result<Vec<Entry<'i>>> {
        let tuples = query::tuples(&mut self.work, d, &index.paths)?;
        if index.unique && !self.work.spend(1000 * tuples.len()) {
            return Err(work_error());
        }
        let mut keys = BTreeMap::new();
        let mut size = 0;
        for tuple in tuples {
            if index.sparse && tuple.iter().all(|v| matches!(v, B::None)) {
                continue;
            }
            let mut key = Vec::new();
            for &v in &tuple {
                let part = if matches!(v, B::None) { &B::Null } else { v };
                key.extend(bson::key(part));
                check_length(c, &index.name, key.len())?;
            }
            size += key.len() as i64 + KEY_HELD;
            if size > CLUSTER_BYTES {
                return Err(full());
            }
            if index.unique {
                // Empty arrays retain a distinct key, but the duplicate-key
                // diagnostic represents undefined as BSON null.
                let values = tuple
                    .into_iter()
                    .map(|v| match v {
                        B::None | B::Empty => B::Null,
                        _ => v.clone(),
                    })
                    .collect();
                keys.insert(key, values);
            }
        }
        Ok(keys
            .into_iter()
            .map(|(key, tuple)| Entry { index, key, tuple })
            .collect())
    }

    pub(in crate::docdb) fn hold(
        &mut self,
        c: &Collection,
        id: i64,
        entries: Vec<Entry<'_>>,
    ) -> Result<()> {
        for entry in entries {
            let n = self.conn.execute(
                "INSERT INTO aws_docdb_keys(idx,key,document) VALUES(?,?,?) ON CONFLICT DO NOTHING",
                params![entry.index.id, entry.key, id],
            )?;
            if n != 1 {
                return Err(self.duplicate(c, &entry.index.name, &entry.index.keys, entry.tuple));
            }
        }
        Ok(())
    }
}
