use super::super::store::KEY_HELD;
use super::*;

const INDEXES: usize = 64;
const CLUSTER_INDEXES: i64 = 1000;
const READ: usize = 500;
const INDEX_BYTES: usize = 4096;

fn spec(item: &B) -> Result<Doc> {
    let empty = Doc::new();
    let mut fields = Fields::new(
        "index",
        match item {
            B::Doc(d) => d,
            _ => &empty,
        },
    );
    let keys = fields.doc("key");
    let name = fields.string("name");
    let unique = fields.flag("unique");
    let sparse = fields.flag("sparse");
    let version = fields.number("v", i64::from(INDEX_VERSION));
    let _ = fields.flag("background");
    fields.done()?;
    if !(1..=i64::from(INDEX_VERSION)).contains(&version) {
        return Err(Error(
            67,
            format!(
                "The simulator takes the index versions 1 to {INDEX_VERSION}, which all make the same index."
            ),
        ));
    }
    if keys.is_empty() || keys.len() > 32 || name.is_empty() || name.len() > 255 {
        return Err(Error(
            67,
            "An index needs a name of 1 to 255 characters and 1 to 32 fields.".into(),
        ));
    }
    for (i, (key, sign)) in keys.iter().enumerate() {
        if !matches!(query::whole(sign), Some(-1 | 1)) {
            return Err(Error(
                67,
                format!(
                    "The simulator has indexes with the values 1 and -1 only; '{key:.128}' has another."
                ),
            ));
        }
        if keys[..i].iter().any(|(k, _)| k == key)
            || key
                .split('.')
                .any(|part| part.is_empty() || part.starts_with('$'))
        {
            return Err(Error(
                67,
                format!("'{key:.128}' is not a field that an index can have."),
            ));
        }
    }
    let mut result = vec![
        ("v".into(), B::Int(INDEX_VERSION)),
        ("key".into(), B::Doc(keys.clone())),
        ("name".into(), B::String(name.into())),
    ];
    if unique {
        result.push(("unique".into(), B::Bool(true)));
    }
    if sparse {
        result.push(("sparse".into(), B::Bool(true)));
    }
    Ok(result)
}

fn same_keys(a: &[(String, B)], b: &[(String, B)]) -> bool {
    a.len() == b.len()
        && a.iter()
            .zip(b)
            .all(|((ka, va), (kb, vb))| ka == kb && bson::compare(va, vb).is_eq())
}

// Return true if the index is already present. The original fields matter
// for _id, including explicit false options omitted from the stored spec.
fn exists(c: &Collection, index: &Index, item: &B) -> Result<bool> {
    if let [(name, direction)] = index.keys.as_slice()
        && name == "_id"
    {
        if let B::Doc(d) = item
            && let Some((field, _)) = d
                .iter()
                .find(|(k, _)| !matches!(k.as_str(), "key" | "name" | "v"))
        {
            return Err(Error(
                197,
                format!("The field '{field}' is not valid for an _id index specification."),
            ));
        }
        if bson::compare(direction, &B::Int(1)).is_ne() {
            return Err(Error(
                2,
                "The field 'key' for an _id index must be {_id: 1}".into(),
            ));
        }
        return Ok(true);
    }
    match index.name.as_str() {
        "_id_" => return Err(Error(
            2,
            "The index name '_id_' is reserved for the _id index, which must have key pattern {_id: 1}".into(),
        )),
        "*"=>return Err(Error(2,"The index name '*' is not valid.".into())),
        _=>{}
    }
    let mut found = false;
    for held in &c.indexes {
        let same = same_keys(&held.keys, &index.keys);
        if same
            && held.name == index.name
            && held.unique == index.unique
            && held.sparse == index.sparse
        {
            found = true;
        } else if held.name == index.name {
            return Err(Error(
                86,
                format!(
                    "An existing index has the same name as the requested index: {}",
                    index.name
                ),
            ));
        } else if same {
            return Err(Error(
                85,
                format!(
                    "Index already exists with a different name or options: {}",
                    held.name
                ),
            ));
        }
    }
    Ok(found)
}

impl Tx<'_> {
    pub(super) fn create_indexes(&mut self, f: &mut Fields<'_>) -> Result<Doc> {
        let name = f.string("createIndexes");
        let items = f.array("indexes");
        let _ = f.required("indexes");
        f.done()?;
        if items.is_empty() {
            return Err(Error(2, "Must specify at least one index to create".into()));
        }
        let found = self.collection(name, false)?;
        let created = found.is_none();
        let mut c = match found {
            Some(c) => c,
            None => self.collection(name, true)?.ok_or_else(missing)?,
        };
        let mut held: i64 = self.conn.query_row(
            "SELECT count(*) FROM aws_docdb_indexes WHERE collection IN
             (SELECT id FROM aws_docdb_collections WHERE owner=?)",
            [self.owner],
            |r| r.get(0),
        )?;
        let before = c.indexes.len() as i32 + 1;
        for item in items {
            if !self.work.spend(READ) {
                return Err(work_error());
            }
            let mut index = Index::new(0, spec(item)?);
            if exists(&c, &index, item)? {
                continue;
            }
            if c.indexes.len() + 1 >= INDEXES {
                return Err(Error(
                    67,
                    format!("A collection has at most {INDEXES} indexes."),
                ));
            }
            held += 1;
            if held > CLUSTER_INDEXES {
                return Err(Error(
                    14031,
                    format!("The simulator holds at most {CLUSTER_INDEXES} indexes in a cluster."),
                ));
            }
            let data=bson::encode_limit(&index.spec,INDEX_BYTES).map_err(|_|{
                Error(67,format!("The definition of an index can have at most {INDEX_BYTES} bytes in the simulator."))
            })?;
            index.id = self.conn.query_row(
                "INSERT INTO aws_docdb_indexes(collection,name,spec) VALUES(?,?,?) RETURNING id",
                (c.id, &index.name, data),
                |r| r.get(0),
            )?;
            self.build(&c, &index)?;
            c.indexes.push(index);
        }
        Ok(vec![
            ("numIndexesBefore".into(), B::Int(before)),
            ("numIndexesAfter".into(), B::Int(c.indexes.len() as i32 + 1)),
            ("createdCollectionAutomatically".into(), B::Bool(created)),
        ])
    }

    fn build(&mut self, c: &Collection, index: &Index) -> Result<()> {
        // Read usage before scanning. All checks finish before inserting
        // unique keys or charging their size to the existing documents.
        self.room(0, 0)?;
        let mut found = Vec::new();
        self.scan(c, None, |tx, row| {
            let entries = tx.entries(c, index, &row.d)?;
            let size = entries.iter().map(|e| e.key.len() as i64 + KEY_HELD).sum();
            tx.room(0, size)?;
            if !entries.is_empty() {
                found.push((row.id, size, entries));
            }
            Ok(true)
        })?;
        for (id, size, entries) in found {
            self.hold(c, id, entries)?;
            self.conn.execute(
                "UPDATE aws_docdb_documents SET size=size+? WHERE id=?",
                (size, id),
            )?;
        }
        Ok(())
    }

    pub(super) fn list_indexes(&mut self, f: &mut Fields<'_>) -> Result<Doc> {
        let mut size = f.document("cursor");
        let batch = size.number("batchSize", INDEXES as i64);
        let found = self.collection(f.string("listIndexes"), false)?;
        size.done()?;
        f.done()?;
        let c = found.ok_or_else(|| Error(26, "ns does not exist".into()))?;
        let mut listed = vec![bson::encode(&id_index())?];
        for index in &c.indexes {
            listed.push(bson::encode(&index.spec)?);
        }
        self.cursor(c.ns, listed, batch, false)
    }

    pub(super) fn drop_indexes(&mut self, f: &mut Fields<'_>) -> Result<Doc> {
        let mut c = self
            .collection(f.string("dropIndexes"), false)?
            .ok_or_else(missing)?;
        let named = f.required("index");
        f.done()?;
        let (names, listed) = match named {
            B::Array(list) => (list.as_slice(), true),
            _ => (std::slice::from_ref(named), false),
        };
        let before = c.indexes.len() as i32 + 1;
        for (i, name) in names.iter().enumerate() {
            if !self.work.spend(READ) {
                return Err(work_error());
            }
            let all = match name {
                B::String(s) if s == "_id_" => {
                    return Err(Error(72, "cannot drop _id index".into()));
                }
                B::String(s) => i == 0 && s == "*",
                B::Doc(keys) if !listed => {
                    if same_keys(keys, &[("_id".into(), B::Int(1))]) {
                        return Err(Error(72, "cannot drop _id index".into()));
                    }
                    false
                }
                _ => return Err(Error(
                    14,
                    "'dropIndexes.index' must be a name, a list of names or the keys of an index"
                        .into(),
                )),
            };
            let count = c.indexes.len();
            let mut kept = Vec::new();
            for index in c.indexes {
                if !all
                    && !matches!(name,B::String(s) if *s==index.name)
                    && !matches!(name,B::Doc(d) if same_keys(d,&index.keys))
                {
                    kept.push(index);
                    continue;
                }
                if index.unique {
                    self.conn.execute(
                        "UPDATE aws_docdb_documents SET size=size-(
                            SELECT coalesce(sum(length(key)+?),0) FROM aws_docdb_keys
                            WHERE document=aws_docdb_documents.id AND idx=?
                         ) WHERE collection=?",
                        (KEY_HELD, index.id, c.id),
                    )?;
                }
                self.conn
                    .execute("DELETE FROM aws_docdb_indexes WHERE id=?", [index.id])?;
            }
            if all {
                break;
            }
            if count == kept.len() {
                return Err(Error(
                    27,
                    "index not found with the given name or keys".into(),
                ));
            }
            c.indexes = kept;
        }
        Ok(vec![("nIndexesWas".into(), B::Int(before))])
    }
}
