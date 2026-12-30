//! DocumentDB write commands. A batch is one transaction, with one savepoint
//! per item, while findAndModify uses the command transaction directly.
use super::{
    Error, Fields, Result, Tx,
    bson::{self, B, Doc},
    query::{self, Query, Shape, Sort},
    store::{Collection, Row, immutable},
    update::{self, Update},
    work_error,
};
mod change;
mod select;
#[cfg(test)]
mod tests;

fn reply(mut fields: Doc, failed: Vec<B>) -> Doc {
    if !failed.is_empty() {
        fields.push(("writeErrors".into(), B::Array(failed)))
    }
    fields
}

impl Tx<'_> {
    pub(super) fn write(&mut self, cmd: &str, f: &mut Fields<'_>) -> Result<Doc> {
        let name = f.string(&f.of.clone());
        match cmd {
            "insert" => self.insert_batch(name, f),
            "delete" => self.delete_batch(name, f),
            "update" => self.update_batch(name, f),
            "findAndModify" | "findandmodify" => self.find_and_modify(name, f),
            _ => Err(Error(59, format!("no such command: '{cmd:.128}'"))),
        }
    }

    fn batch(
        &mut self,
        f: &mut Fields<'_>,
        name: &str,
        mut write: impl FnMut(&mut Self, i32, &Doc) -> Result<()>,
    ) -> Result<Vec<B>> {
        f.required(name);
        let items = f.array(name);
        let ordered = matches!(f.any("ordered"), B::None) || f.flag("ordered");
        f.done()?;
        if !(1..=1000).contains(&items.len()) {
            return Err(Error(
                16,
                format!(
                    "Write batch sizes must be between 1 and 1000. Got {} operations.",
                    items.len()
                ),
            ));
        }
        let mut failed = Vec::new();
        for (i, item) in items.iter().enumerate() {
            if !self.work.spend(500) {
                return Err(work_error());
            }
            let index = i as i32;
            let result = self.statement(|tx| {
                let B::Doc(d) = item else {
                    return Err(Error(
                        14,
                        format!("An element of '{name}' is not a document."),
                    ));
                };
                write(tx, index, d)
            });
            if let Err(e) = result {
                if !e.is_refusal() {
                    return Err(e);
                }
                let mut error = vec![
                    ("index".into(), B::Int(index)),
                    ("code".into(), B::Int(e.0)),
                    ("errmsg".into(), B::String(e.1)),
                ];
                error.append(&mut self.more);
                failed.push(B::Doc(error));
                if ordered {
                    break;
                }
            }
        }
        Ok(failed)
    }

    fn insert_batch(&mut self, name: &str, f: &mut Fields<'_>) -> Result<Doc> {
        let collection = self
            .collection(name, true)?
            .expect("create always returns the collection");
        let mut n = 0;
        let failed = self.batch(f, "documents", |tx, _, item| {
            tx.put(&collection, None, item.clone())?;
            n += 1;
            Ok(())
        })?;
        Ok(reply(vec![("n".into(), B::Int(n))], failed))
    }
    fn delete_batch(&mut self, name: &str, f: &mut Fields<'_>) -> Result<Doc> {
        let c = self.collection(name, false)?;
        let mut n = 0;
        let failed = self.batch(f, "deletes", |tx, _, item| {
            let mut options = Fields::new("delete", item);
            options.required("q");
            let filter = options.doc("q");
            options.required("limit");
            let limit = options.number("limit", 0);
            options.done()?;
            if limit > 1 {
                return Err(Error(
                    2,
                    format!("The limit field in delete objects must be 0 or 1. Got {limit}"),
                ));
            }
            if tx.retrying && limit != 1 {
                return Err(Error(
                    301,
                    "Retryable writes are not supported for deletes of many documents".into(),
                ));
            }
            let query = Query::new(&mut tx.work, filter)?;
            let found = tx.matching(c.as_ref(), &query, None, limit as usize)?;
            for row in &found {
                tx.remove(row)?
            }
            n += found.len() as i32;
            Ok(())
        })?;
        Ok(reply(vec![("n".into(), B::Int(n))], failed))
    }
    fn update_batch(&mut self, name: &str, f: &mut Fields<'_>) -> Result<Doc> {
        let (mut n, mut modified, mut upserted) = (0, 0, Vec::new());
        let failed = self.batch(f, "updates", |tx, index, item| {
            let mut options = Fields::new("update", item);
            options.required("q");
            let filter = options.doc("q");
            let change = options.required("u");
            let many = options.flag("multi");
            let upsert = options.flag("upsert");
            options.done()?;
            let update = update::parse(&mut tx.work, change)?;
            if many && update.replaces {
                return Err(Error(
                    9,
                    "multi update is not supported for replacement-style update".into(),
                ));
            }
            if tx.retrying && many {
                return Err(Error(
                    301,
                    "Retryable writes are not supported for updates of many documents".into(),
                ));
            }
            let result = tx.change(name, filter, &update, None, many, upsert)?;
            n += result.matched;
            modified += result.modified;
            if let Some(id) = result.inserted {
                n += 1;
                upserted.push(B::Doc(vec![
                    ("index".into(), B::Int(index)),
                    ("_id".into(), id),
                ]));
            }
            Ok(())
        })?;
        let mut fields = vec![
            ("n".into(), B::Int(n)),
            ("nModified".into(), B::Int(modified)),
        ];
        if !upserted.is_empty() {
            fields.push(("upserted".into(), B::Array(upserted)))
        }
        Ok(reply(fields, failed))
    }
}
