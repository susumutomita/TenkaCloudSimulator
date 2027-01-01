use super::*;

#[derive(Default)]
pub(super) struct Change {
    pub matched: i32,
    pub modified: i32,
    pub inserted: Option<B>,
    before: Option<Doc>,
    after: Option<Doc>,
}

impl Tx<'_> {
    pub(super) fn change(
        &mut self,
        name: &str,
        filter: &Doc,
        update: &Update,
        sort: Option<&Sort>,
        many: bool,
        upsert: bool,
    ) -> Result<Change> {
        let c = self.collection(name, upsert)?;
        let query = Query::new(&mut self.work, filter)?;
        let rows = self.matching(c.as_ref(), &query, sort, usize::from(!many))?;
        let mut out = Change {
            matched: rows.len() as i32,
            ..Change::default()
        };
        let Some(c) = c else { return Ok(out) };
        for mut row in rows {
            if !self.work.spend(row.raw.len()) {
                return Err(work_error());
            }
            let before = bson::decode(&row.raw)?;
            let mut after = update.apply(&mut self.work, std::mem::take(&mut row.d), false)?;
            if bson::compare(bson::get(&after, "_id"), bson::get(&before, "_id")).is_ne() {
                return Err(immutable());
            }
            if bson::encode(&after)? != row.raw {
                after = self.put(&c, Some(&row), after)?;
                out.modified += 1;
            }
            out.before = Some(before);
            out.after = Some(after);
        }
        if out.matched == 0 && upsert {
            let mut seed = Vec::new();
            query::seed(&mut self.work, &mut seed, filter, update.replaces)?;
            let id = seed
                .iter()
                .find(|(k, _)| k == "_id")
                .map(|(_, v)| bson::key(v));
            let after = update.apply(&mut self.work, seed, true)?;
            if id.is_some_and(|prior| prior != bson::key(bson::get(&after, "_id"))) {
                return Err(immutable());
            }
            let inserted = self.put(&c, None, after)?;
            out.inserted = Some(bson::get(&inserted, "_id").clone());
            out.after = Some(inserted);
        }
        Ok(out)
    }

    pub(super) fn find_and_modify(&mut self, name: &str, f: &mut Fields<'_>) -> Result<Doc> {
        let filter = f.doc("query");
        let change = f.any("update");
        let remove = f.flag("remove");
        let after = f.flag("new");
        let upsert = f.flag("upsert");
        let sort = Sort::new(f.doc("sort"))?;
        let projection = Shape::new(&mut self.work, f.doc("fields"), false);
        f.done()?;
        let projection = projection?;
        if remove != matches!(change, B::None) || remove && (after || upsert) {
            return Err(Error(2,"findAndModify needs either an update or remove, and remove has neither new nor upsert.".into()));
        }
        let (last, value) = if remove {
            let c = self.collection(name, false)?;
            let query = Query::new(&mut self.work, filter)?;
            let found = self.matching(c.as_ref(), &query, sort.as_ref(), 1)?.pop();
            if let Some(row) = &found {
                self.remove(row)?
            }
            (
                vec![("n".into(), B::Int(i32::from(found.is_some())))],
                found.map(|r| r.d),
            )
        } else {
            let update = update::parse(&mut self.work, change)?;
            let result = self.change(name, filter, &update, sort.as_ref(), false, upsert)?;
            let n = result.matched + i32::from(result.inserted.is_some());
            let mut last = vec![
                ("n".into(), B::Int(n)),
                ("updatedExisting".into(), B::Bool(result.matched > 0)),
            ];
            if let Some(id) = result.inserted {
                last.push(("upserted".into(), id))
            }
            (last, if after { result.after } else { result.before })
        };
        let value = match (value, projection) {
            (Some(d), Some(shape)) => B::Doc(shape.apply(&mut self.work, &d)),
            (Some(d), None) => B::Doc(d),
            (None, _) => B::Null,
        };
        Ok(vec![
            ("lastErrorObject".into(), B::Doc(last)),
            ("value".into(), value),
        ])
    }
}
