//! Reads the rows that a SELECT names, a page at a time.
use super::{
    Backend, MAX_ANSWER,
    plan::Plan,
    record::{Cursor, Record},
    span::Span,
    table::{MAX_ROW, Table},
    types::{Scalar, Type},
    value::Env,
    wire::{Refusal, Shown, Writer},
    work::Work,
};
use rusqlite::{Connection, params_from_iter, types::Value};
use std::sync::Arc;

const PAGE_ROWS: usize = 5000;
/// Bytes that are read for one page.
const PAGE_BYTES: usize = 1 << 20;

/// A RESULT message.
pub enum Answer {
    Nothing,
    Rows(Rows),
    InUse(String),
    /// The change of the schema, what changed and its names.
    Changed(Vec<String>),
}
pub struct Rows {
    pub table: Arc<Table>,
    pub columns: Vec<Shown>,
    pub count: usize,
    pub body: Writer,
    /// The paging state, when there are more rows.
    pub next: Option<Vec<u8>>,
    /// A SELECT can still be refused when its rows are known.
    pub read: bool,
}
impl Answer {
    pub fn write(&self, out: &mut Writer) {
        match self {
            Self::Nothing => out.int(1),
            Self::Rows(rows) => {
                out.int(2);
                out.metadata(
                    Some(&rows.table),
                    &rows.columns,
                    rows.next.as_deref(),
                    false,
                );
                out.int(rows.count as i64);
                out.write(&rows.body.data);
            }
            Self::InUse(keyspace) => {
                out.int(3);
                out.text(keyspace);
            }
            Self::Changed(names) => {
                out.int(5);
                for name in names {
                    out.text(name);
                }
            }
        }
    }
}

/// What is told about every row: its keys, its size and its values. The answer
/// is whether the next row is wanted.
pub type Visit<'v> = dyn FnMut(&[u8], &[u8], usize, &Record) -> Result<bool, Refusal> + 'v;

/// A span in SQL.
pub fn condition(table: &Table, span: &Span, now: i64) -> (String, Vec<Value>) {
    let mut condition = "owner=? AND (expires IS NULL OR expires>?)".to_owned();
    let mut args = vec![Value::from(table.seq()), Value::from(now)];
    if let Some(partition) = &span.partition {
        condition.push_str(" AND pk=? AND ck>=?");
        args.push(partition.clone().into());
        args.push(span.low.clone().into());
        if let Some(high) = &span.high {
            condition.push_str(" AND ck<?");
            args.push(high.clone().into());
        }
    }
    (condition, args)
}

impl Table {
    fn scan(
        &self,
        db: &Connection,
        late: &dyn Fn() -> Result<(), Refusal>,
        way: &Way<'_>,
        now: i64,
        visit: &mut Visit<'_>,
    ) -> Result<(), Refusal> {
        let (mut condition, mut args) = condition(self, way.span, now);
        let (order, beyond) = if way.back {
            ("pk DESC, ck DESC", "<")
        } else {
            ("pk, ck", ">")
        };
        if let Some(from) = way.from {
            condition.push_str(&format!(" AND (pk, ck) {beyond} (?, ?)"));
            args.push(from.partition.clone().into());
            args.push(from.clustering.clone().into());
        }
        let mut statement = db.prepare(&format!(
            "SELECT pk, ck, data FROM aws_catalog_keyspaces_rows WHERE {condition} ORDER BY {order}"
        ))?;
        let mut rows = statement.query(params_from_iter(args))?;
        while let Some(row) = rows.next()? {
            late()?;
            let bytes = |place| row.get_ref(place)?.as_blob().map_err(rusqlite::Error::from);
            let (partition, clustering, data) = (bytes(0)?, bytes(1)?, bytes(2)?);
            let mut record = Record::decode(data, self.keys).ok_or_else(Refusal::store)?;
            let size = partition.len() + clustering.len() + data.len();
            if record.prune(now) && !visit(partition, clustering, size, &record)? {
                break;
            }
        }
        Ok(())
    }
}

/// Which rows are read and in which direction.
pub struct Way<'w> {
    pub span: &'w Span,
    pub back: bool,
    /// The last row that was read before.
    pub from: Option<&'w Cursor>,
}

impl<B: Backend> Work<'_, B> {
    /// Run a SELECT. Return at most one page.
    pub fn read(
        &self,
        plan: Plan<'_>,
        env: &Env<'_>,
        page: i64,
        state: Option<&[u8]>,
    ) -> Result<Rows, Refusal> {
        let table = plan.table.clone();
        let mut out = Rows {
            table: table.clone(),
            columns: Vec::new(),
            count: 0,
            body: Writer::new(0),
            next: None,
            read: true,
        };
        let now = env.seconds();
        let span = plan.span(env)?;
        let mut limit = match &plan.statement.limit {
            Some(term) => integer(term, env)?
                .filter(|limit| *limit > 0)
                .ok_or_else(|| Refusal::invalid("LIMIT must be strictly positive"))?,
            None => 0,
        };
        if plan.statement.count {
            out.columns = plan.answer;
            out.count = 1;
            let count = self.count(&table, &span, now)?;
            out.body.bytes(Some(&count.to_be_bytes()));
            return Ok(out);
        }
        let from = state.map(Cursor::decode).transpose()?;
        if let Some(from) = &from
            && limit > 0
        {
            limit = limit.min(from.left.max(1));
        }
        // Some drivers name no page size when they read the schema, and then do
        // not ask for a second page.
        let (rows, bytes) = if table.system.is_some() {
            (usize::MAX, MAX_ANSWER - MAX_ROW)
        } else {
            (PAGE_ROWS, PAGE_BYTES)
        };
        let page = usize::try_from(page)
            .ok()
            .filter(|page| *page > 0)
            .map_or(rows, |page| page.min(rows));
        let (mut last, mut size) = (Cursor::default(), 0);
        let mut visit = |partition: &[u8], clustering: &[u8], bytes_read, record: &Record| {
            if limit > 0 && out.count as i64 == limit {
                return Ok(false);
            }
            if out.count == page || size >= bytes {
                last.left = (limit - out.count as i64).max(0);
                out.next = Some(last.encode());
                return Ok(false);
            }
            for picked in &plan.picked {
                let column = &table.columns[picked.column];
                if picked.ttl {
                    let left = record
                        .cell(column)
                        .filter(|cell| cell.expires > 0)
                        .map(|cell| ((cell.expires - now) as u32).to_be_bytes());
                    out.body.bytes(left.as_ref().map(<[u8; 4]>::as_slice));
                } else {
                    out.body.bytes(record.value(column));
                }
            }
            out.count += 1;
            size += bytes_read + 4 * plan.picked.len();
            last.partition = partition.to_vec();
            last.clustering = clustering.to_vec();
            self.written(&mut out.body)?;
            Ok(true)
        };
        let way = Way {
            span: &span,
            back: plan.back,
            from: from.as_ref(),
        };
        if let Some(system) = &table.system {
            self.scan_system(&table, system, &way, &mut visit)?;
        } else {
            self.owned(&table, |tx| {
                table.scan(tx, &|| self.late(), &way, now, &mut visit)
            })?;
        }
        out.columns = plan.answer;
        Ok(out)
    }

    /// Count the rows of a span.
    fn count(&self, table: &Table, span: &Span, now: i64) -> Result<i64, Refusal> {
        if let Some(system) = &table.system {
            let mut count = 0;
            let way = Way {
                span,
                back: false,
                from: None,
            };
            self.scan_system(table, system, &way, &mut |_, _, _, _| {
                count += 1;
                Ok(true)
            })?;
            return Ok(count);
        }
        let (condition, args) = condition(table, span, now);
        self.owned(table, |tx| {
            Ok(tx.query_row(
                &format!("SELECT COUNT(*) FROM aws_catalog_keyspaces_rows WHERE {condition}"),
                params_from_iter(args),
                |row| row.get(0),
            )?)
        })
    }
}

/// The value of LIMIT or of TTL. None for null.
pub fn integer(term: &super::statement::Term, env: &Env<'_>) -> Result<Option<i64>, Refusal> {
    let value = Type::scalar(Scalar::Int).value(term, env)?;
    Ok(value.and_then(|value| Some(i32::from_be_bytes(value.try_into().ok()?).into())))
}
