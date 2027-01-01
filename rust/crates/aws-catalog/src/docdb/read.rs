//! Document commands over the transaction's ordered scan and cursor state.
use super::{
    B, Doc, Error, Fields, Result, Tx, Work, aggregate, bson,
    cursor::MAX_REPLY,
    query::{self, Query, Shape, Sort},
    store::{Collection, Row},
    work_error,
};
use std::collections::BTreeSet;

const FIRST_BATCH: i64 = 101;
const ELEMENT_NAME: usize = 8;

impl Tx<'_> {
    pub(super) fn read(&mut self, cmd: &str, f: &mut Fields<'_>) -> Result<Doc> {
        let name = f.string(cmd);
        let c = self.collection(name, false)?;
        match cmd {
            "find" => self.find(c.as_ref(), name, f),
            "count" => self.count(c.as_ref(), f),
            "distinct" => self.distinct(c.as_ref(), f),
            "aggregate" => self.aggregate(c.as_ref(), name, f),
            _ => Err(Error::internal()),
        }
    }

    fn find(&mut self, c: Option<&Collection>, name: &str, f: &mut Fields<'_>) -> Result<Doc> {
        let filter = f.doc("filter");
        let order = f.doc("sort");
        let fields = f.doc("projection");
        let mut skip = f.number("skip", 0);
        let limit = f.number("limit", 0);
        let batch = f.number("batchSize", FIRST_BATCH);
        let single = f.flag("singleBatch");
        f.done()?;
        let sort = Sort::new(order)?;
        let shown = Shape::new(&mut self.work, fields, false)?;
        let query = Query::new(&mut self.work, filter)?;
        let mut found = Vec::new();
        let mut add = |tx: &mut Self, row: Row| -> Result<bool> {
            let raw = if let Some(shape) = &shown {
                let raw = bson::encode(&shape.apply(&mut tx.work, &row.d))?;
                if !tx.work.spend(raw.len()) {
                    return Err(work_error());
                }
                raw
            } else {
                row.raw
            };
            found.push(raw);
            Ok(found.len() as i64 != limit)
        };
        if let Some(sort) = sort {
            let bound = |n: i64| n.min(i64::from(i32::MAX)) as usize;
            for row in self.sorted(c, &query, &sort, bound(skip), bound(limit))? {
                if !add(self, row)? {
                    break;
                }
            }
        } else if let Some(c) = c {
            self.scan(c, Some(&query), |tx, row| {
                if skip > 0 {
                    skip -= 1;
                    return Ok(true);
                }
                add(tx, row)
            })?;
        }
        if self.work.exhausted() {
            return Err(work_error());
        }
        self.cursor(format!("{}.{name}", self.db), found, batch, single)
    }

    fn count(&mut self, c: Option<&Collection>, f: &mut Fields<'_>) -> Result<Doc> {
        let filter = f.doc("query");
        let skip = f.number("skip", 0);
        let limit = f.number("limit", 0);
        let query = Query::new(&mut self.work, filter);
        f.done()?;
        let query = query?;
        let mut n: i64 = 0;
        if let Some(c) = c {
            if filter.is_empty() {
                n = self
                    .conn
                    .query_row(
                        "SELECT count(*) FROM aws_docdb_documents WHERE collection=?",
                        [c.id],
                        |r| r.get(0),
                    )
                    .map_err(|_| Error::internal())?;
            } else {
                self.scan(c, Some(&query), |_, _| {
                    n += 1;
                    Ok(true)
                })?;
            }
        }
        n = (n - skip).max(0);
        if limit > 0 {
            n = n.min(limit);
        }
        Ok(vec![("n".into(), B::Int(n as i32))])
    }

    fn distinct(&mut self, c: Option<&Collection>, f: &mut Fields<'_>) -> Result<Doc> {
        f.required("key");
        let path = f.string("key");
        let query = Query::new(&mut self.work, f.doc("query"));
        f.done()?;
        let query = query?;
        let mut found = Distinct::default();
        if let Some(c) = c {
            let path: Vec<_> = path.split('.').map(str::to_owned).collect();
            self.scan(c, Some(&query), |tx, row| {
                found.visit(&mut tx.work, &row.d, &path)?;
                Ok(true)
            })?;
        }
        Ok(vec![("values".into(), B::Array(found.values))])
    }

    fn aggregate(&mut self, c: Option<&Collection>, name: &str, f: &mut Fields<'_>) -> Result<Doc> {
        let (pipeline, batch) = pipeline_options(f)?;
        let stages = aggregate::parse(&mut self.work, pipeline)?;
        let mut docs = Vec::new();
        if let Some(c) = c {
            self.scan(c, stages.query.as_ref(), |_, row| {
                docs.push(row.d);
                Ok(true)
            })?;
        }
        let found = stages.run(&mut self.work, docs)?;
        self.cursor(format!("{}.{name}", self.db), found, batch, false)
    }
}

fn pipeline_options<'a>(f: &mut Fields<'a>) -> Result<(&'a [B], i64)> {
    f.required("pipeline");
    let pipeline = f.array("pipeline");
    let mut cursor = f.document("cursor");
    let batch = cursor.number("batchSize", FIRST_BATCH);
    f.flag("allowDiskUse");
    f.check()?;
    cursor.done()?;
    f.done()?;
    if !f.has("cursor") {
        return Err(Error(9, "The 'cursor' option is required".into()));
    }
    Ok((pipeline, batch))
}

#[derive(Default)]
struct Distinct {
    values: Vec<B>,
    seen: BTreeSet<Vec<u8>>,
    size: usize,
}

impl Distinct {
    fn visit(&mut self, w: &mut Work, d: &Doc, path: &[String]) -> Result<()> {
        let full = query::walk(w, d, path, true, &mut |w, v| {
            let list = match v {
                B::Array(items) => items.as_slice(),
                B::None => return false,
                _ => std::slice::from_ref(v),
            };
            for item in list {
                let key = bson::key(item);
                if !w.spend(key.len()) || !self.seen.insert(key) {
                    continue;
                }
                let Ok(raw) = bson::encode_limit(&vec![(String::new(), item.clone())], MAX_REPLY)
                else {
                    return true;
                };
                self.size += raw.len() + ELEMENT_NAME;
                if self.size > MAX_REPLY {
                    return true;
                }
                self.values.push(item.clone());
            }
            false
        });
        if full {
            return Err(Error(
                17419,
                format!(
                    "distinct returns at most {} MB in the simulator.",
                    MAX_REPLY >> 20
                ),
            ));
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn distinct_expands_one_level_and_retains_first_representation() {
        let mut found = Distinct::default();
        let mut work = Work::default();
        let path = ["items".into(), "v".into()];
        let row = vec![(
            "items".into(),
            B::Array(vec![
                B::Doc(vec![(
                    "v".into(),
                    B::Array(vec![B::Long(2), B::Int(1), B::Array(vec![B::Int(3)])]),
                )]),
                B::Doc(vec![]),
                B::Doc(vec![("v".into(), B::Int(2))]),
                B::Doc(vec![("v".into(), B::Null)]),
            ]),
        )];
        found.visit(&mut work, &row, &path).unwrap();
        found.visit(&mut work, &row, &path).unwrap();
        assert_eq!(
            found.values,
            vec![B::Long(2), B::Int(1), B::Array(vec![B::Int(3)]), B::Null]
        );
    }

    #[test]
    fn distinct_includes_element_overhead_in_the_reply_limit() {
        let mut found = Distinct {
            size: MAX_REPLY - 16 - ELEMENT_NAME,
            ..Default::default()
        };
        let mut work = Work::default();
        let path = ["field".into()];
        let row = |v| vec![("field".into(), B::Int(v))];
        found.visit(&mut work, &row(1), &path).unwrap();
        found.visit(&mut work, &row(1), &path).unwrap();
        assert_eq!(found.visit(&mut work, &row(2), &path).unwrap_err().0, 17419);
    }

    #[test]
    fn pipeline_validation_prioritizes_field_type_then_nested_then_outer_options() {
        for (pipeline, cursor, code) in [
            (B::Null, B::Doc(vec![]), 40414),
            (B::Int(7), B::Doc(vec![]), 14),
            (
                B::Array(vec![]),
                B::Doc(vec![("batchSize".into(), B::Int(-1))]),
                2,
            ),
            (B::Array(vec![]), B::Doc(vec![]), 303),
        ] {
            let doc = vec![
                ("pipeline".into(), pipeline),
                ("cursor".into(), cursor),
                ("extra".into(), B::Int(2)),
            ];
            assert_eq!(
                pipeline_options(&mut Fields::new("aggregate", &doc))
                    .unwrap_err()
                    .0,
                code
            );
        }
        let doc = vec![("pipeline".into(), B::Array(vec![]))];
        assert_eq!(
            pipeline_options(&mut Fields::new("aggregate", &doc))
                .unwrap_err()
                .0,
            9
        );
    }

    #[test]
    fn reads_use_the_same_stored_rows_and_cursor_format() {
        let conn = rusqlite::Connection::open_in_memory().unwrap();
        let mut tx = Tx::test(&conn, 1, "team");
        let mut command = |name: &str, options: Doc| {
            let mut doc = vec![
                (name.into(), B::String("scores".into())),
                ("$db".into(), B::String("team".into())),
            ];
            doc.extend(options);
            let bytes = tx.run(name, &doc, false, || Ok(()), |_| true).unwrap();
            tx.finish();
            bson::decode(&bytes).unwrap()
        };
        let docs = [3, 4, 3, 1]
            .into_iter()
            .enumerate()
            .map(|(i, n)| {
                B::Doc(vec![
                    ("_id".into(), B::Int(i as i32)),
                    ("n".into(), B::Int(n)),
                ])
            })
            .collect();
        command("insert", vec![("documents".into(), B::Array(docs))]);
        let out = command(
            "count",
            vec![("skip".into(), B::Long(1)), ("limit".into(), B::Long(2))],
        );
        assert_eq!(bson::get(&out, "n"), &B::Int(2));
        let out = command("distinct", vec![("key".into(), B::String("n".into()))]);
        assert_eq!(
            bson::get(&out, "values"),
            &B::Array(vec![B::Int(3), B::Int(4), B::Int(1)])
        );
        let filter = B::Doc(vec![("n".into(), B::Int(3))]);
        let out = command(
            "find",
            vec![
                ("filter".into(), filter.clone()),
                ("sort".into(), B::Doc(vec![("_id".into(), B::Int(-1))])),
                ("projection".into(), B::Doc(vec![("n".into(), B::Int(0))])),
                ("limit".into(), B::Int(1)),
            ],
        );
        let B::Doc(c) = bson::get(&out, "cursor") else {
            panic!()
        };
        assert_eq!(
            bson::get(c, "firstBatch"),
            &B::Array(vec![B::Doc(vec![("_id".into(), B::Int(2))])])
        );
        let out = command(
            "aggregate",
            vec![
                (
                    "pipeline".into(),
                    B::Array(vec![
                        B::Doc(vec![("$match".into(), filter)]),
                        B::Doc(vec![("$count".into(), B::String("total".into()))]),
                    ]),
                ),
                ("cursor".into(), B::Doc(vec![])),
            ],
        );
        let B::Doc(c) = bson::get(&out, "cursor") else {
            panic!()
        };
        assert_eq!(bson::get(c, "ns"), &B::String("team.scores".into()));
        assert_eq!(
            bson::get(c, "firstBatch"),
            &B::Array(vec![B::Doc(vec![("total".into(), B::Int(2))])])
        );
    }
}
