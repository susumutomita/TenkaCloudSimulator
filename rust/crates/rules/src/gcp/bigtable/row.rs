//! Rows: their cells in order, and what mutations and rules make of them.
use super::{Result, exhausted, precondition, table::Table};
use crate::gcp::rest::invalid;
use alloc::{format, rc::Rc, string::String, vec::Vec};
use core::cmp::Ordering;

// Limits of Bigtable.
const MAX_KEY: usize = 4 << 10;
const MAX_QUALIFIER: usize = 16 << 10;

// Local bounds. Bigtable allows 256 MB in a row.
const MAX_ROW_CELLS: usize = 5_000;
const MAX_ROW_BYTES: i64 = 4 << 20;
const MAX_MUTATIONS: usize = 5_000;
const MAX_SPANS: usize = 2_000;
const MAX_WRITTEN: usize = 16 << 20;
/// The bytes that a cell costs beside its content.
pub const CELL_OVERHEAD: i64 = 128;

/// One version of a column. A copy shares the bytes.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Cell {
    pub family: Rc<str>,
    pub qualifier: Rc<[u8]>,
    pub stamp: i64,
    pub value: Rc<[u8]>,
}

impl Cell {
    pub fn cost(&self, key: &[u8]) -> i64 {
        let content = key.len() + self.family.len() + self.qualifier.len() + self.value.len();
        content as i64 + CELL_OVERHEAD
    }

    pub fn same_column(&self, other: &Self) -> bool {
        self.family == other.family && self.qualifier == other.qualifier
    }

    /// The order of cells in a row: the column, then the newest first.
    pub fn order(&self, other: &Self) -> Ordering {
        self.family
            .cmp(&other.family)
            .then_with(|| self.qualifier.cmp(&other.qualifier))
            .then_with(|| other.stamp.cmp(&self.stamp))
    }
}

pub fn accept_key(key: &[u8]) -> Result<()> {
    if (1..=MAX_KEY).contains(&key.len()) {
        return Ok(());
    }
    Err(invalid("A row key must have 1 to 4096 bytes."))
}

/// The byte strings from low to before high, or all from low.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Span {
    pub low: Vec<u8>,
    pub high: Option<Vec<u8>>,
}

/// The string that follows another one in the order of bytes.
fn after(mut text: Vec<u8>) -> Vec<u8> {
    text.push(0);
    text
}

/// The ends of a range message.
#[derive(Clone, Debug, Default)]
pub struct Ends {
    pub start_closed: Option<Vec<u8>>,
    pub start_open: Option<Vec<u8>>,
    pub end_closed: Option<Vec<u8>>,
    pub end_open: Option<Vec<u8>>,
}

impl Ends {
    pub fn span(self, what: &str) -> Result<Span> {
        if self.start_closed.is_some() && self.start_open.is_some()
            || self.end_closed.is_some() && self.end_open.is_some()
        {
            return Err(invalid(format!(
                "A {what} range must have at most one start and one end."
            )));
        }
        let span = Span {
            low: self
                .start_closed
                .or(self.start_open.map(after))
                .unwrap_or_default(),
            high: self
                .end_closed
                .map(after)
                .or(self.end_open.filter(|end| !end.is_empty())),
        };
        if span.high.as_ref().is_some_and(|high| span.low > *high) {
            return Err(invalid(format!(
                "A {what} range must not end before it starts."
            )));
        }
        Ok(span)
    }
}

impl Span {
    /// The span of one row key.
    pub fn of(key: &[u8]) -> Self {
        Self {
            low: key.into(),
            high: Some(after(key.into())),
        }
    }

    pub fn holds(&self, text: &[u8]) -> bool {
        text >= self.low.as_slice() && self.high.as_ref().is_none_or(|h| text < h.as_slice())
    }

    /// The rows of a set as sorted spans that do not overlap.
    pub fn of_rows(keys: Vec<Vec<u8>>, ranges: Vec<Option<Ends>>) -> Result<Vec<Self>> {
        let count = keys.len() + ranges.len();
        if count == 0 {
            return Ok([Self::default()].into());
        }
        if count > MAX_SPANS {
            return Err(invalid(format!(
                "rows must hold at most {MAX_SPANS} row keys and ranges."
            )));
        }
        let mut all = Vec::with_capacity(count);
        for key in keys {
            accept_key(&key)?;
            all.push(Self::of(&key));
        }
        for ends in ranges {
            let ends = ends.ok_or_else(|| invalid("rowRanges must not hold null."))?;
            all.push(ends.span("row key")?);
        }
        all.sort_by(|a, b| a.low.cmp(&b.low));
        let mut merged: Vec<Self> = Vec::new();
        for span in all {
            let Some(last) = merged.last_mut() else {
                merged.push(span);
                continue;
            };
            let Some(end) = &last.high else { break };
            if span.low > *end {
                merged.push(span);
            } else if span.high.as_ref().is_none_or(|high| high > end) {
                last.high = span.high;
            }
        }
        Ok(merged)
    }
}

/// A range of timestamps. An end of 0 is no end.
#[derive(Clone, Copy, Debug, Default)]
pub struct TimeRange {
    pub start: i64,
    pub end: i64,
}

impl TimeRange {
    pub fn check(self) -> Result<Self> {
        if self.start < 0 || self.end < 0 || self.end != 0 && self.end < self.start {
            return Err(invalid(
                "A timestamp range must not be negative or end before it starts.",
            ));
        }
        Ok(self)
    }

    pub fn holds(self, stamp: i64) -> bool {
        stamp >= self.start && (self.end == 0 || stamp < self.end)
    }
}

/// A change of a row, of the kinds that change cells of raw bytes.
#[derive(Clone, Debug)]
pub enum Mutation {
    SetCell(Cell),
    DeleteFromColumn {
        family: String,
        qualifier: Vec<u8>,
        times: TimeRange,
    },
    DeleteFromFamily(String),
    DeleteFromRow,
    /// A message that does not have exactly one kind.
    Unclear,
}

pub enum Modify {
    Append(Vec<u8>),
    Increment(i64),
    /// A rule that does not have exactly one kind.
    Unclear,
}

pub struct ModifyRule {
    pub family: String,
    pub qualifier: Vec<u8>,
    pub modify: Modify,
}

/// Adds a cell to sorted cells or replaces the one with its timestamp.
fn put(cells: &mut Vec<Cell>, cell: Cell) -> Result<()> {
    if cell.qualifier.len() > MAX_QUALIFIER {
        return Err(invalid("A column qualifier must have at most 16384 bytes."));
    }
    match cells.binary_search_by(|other| other.order(&cell)) {
        Ok(at) => cells[at] = cell,
        Err(at) => cells.insert(at, cell),
    }
    Ok(())
}

impl Table {
    /// The cells of a row after mutations in their order, or the first refusal.
    pub fn mutate(&self, cells: &[Cell], mutations: &[Mutation], now: i64) -> Result<Vec<Cell>> {
        let mut cells = cells.to_vec();
        for mutation in mutations {
            match mutation {
                Mutation::Unclear => {
                    return Err(invalid(
                        "Each mutation must have one of setCell, deleteFromColumn, deleteFromFamily and deleteFromRow.",
                    ));
                }
                Mutation::DeleteFromRow => cells.clear(),
                Mutation::DeleteFromFamily(family) => {
                    self.family(family)?;
                    cells.retain(|c| *c.family != **family);
                }
                Mutation::DeleteFromColumn {
                    family,
                    qualifier,
                    times,
                } => {
                    times.check()?;
                    self.family(family)?;
                    cells.retain(|c| {
                        *c.family != **family
                            || *c.qualifier != **qualifier
                            || !times.holds(c.stamp)
                    });
                }
                Mutation::SetCell(cell) => {
                    self.family(&cell.family)?;
                    let mut cell = cell.clone();
                    if cell.stamp == -1 {
                        cell.stamp = now;
                    }
                    if cell.stamp < 0 || cell.stamp % 1000 != 0 {
                        return Err(invalid(
                            "timestampMicros must be -1 for the server time or a multiple of 1000, because tables keep milliseconds.",
                        ));
                    }
                    put(&mut cells, cell)?;
                }
            }
        }
        Ok(cells)
    }

    /// The new cells of a row as they are kept, without the garbage among them.
    pub fn keep(&self, key: &[u8], cells: Vec<Cell>, now: i64) -> Result<Vec<Cell>> {
        let cells = self.live(cells, now);
        let size: i64 = cells.iter().map(|c| c.cost(key)).sum();
        if cells.len() > MAX_ROW_CELLS || size > MAX_ROW_BYTES {
            return Err(exhausted(
                "The simulator stores at most 5,000 cells and 4 MiB in a row, with 128 bytes for each cell.",
            ));
        }
        Ok(cells)
    }

    /// Reads, modifies and writes columns in the order of the rules. It returns
    /// the cells of the row and the changed ones among them.
    pub fn read_modify_write(
        &self,
        cells: &[Cell],
        rules: Vec<ModifyRule>,
        now: i64,
    ) -> Result<(Vec<Cell>, Vec<Cell>)> {
        let (mut cells, mut changed, mut written) = (cells.to_vec(), Vec::new(), 0);
        for rule in rules {
            if matches!(rule.modify, Modify::Unclear) {
                return Err(invalid(
                    "Each rule must have either appendValue or incrementAmount.",
                ));
            }
            self.family(&rule.family)?;
            let mut next = Cell {
                family: rule.family.into(),
                qualifier: rule.qualifier.into(),
                stamp: i64::MAX,
                value: Rc::default(),
            };
            // The latest cell is the first of its column.
            let (Ok(at) | Err(at)) = cells.binary_search_by(|other| other.order(&next));
            let latest = cells.get(at).filter(|cell| cell.same_column(&next));
            next.stamp = latest.map_or(now, |cell| now.max(cell.stamp));
            let latest = latest.map(|cell| &cell.value);
            next.value = match rule.modify {
                Modify::Append(more) => {
                    let value = latest.map_or(&[][..], |value| value);
                    written += value.len() + more.len();
                    if written > MAX_WRITTEN {
                        return Err(exhausted(
                            "The rules of this request write more than 16 MiB.",
                        ));
                    }
                    [value, &more].concat().into()
                }
                Modify::Increment(amount) => {
                    let before = match latest {
                        Some(value) => <[u8; 8]>::try_from(&**value).map_err(|_| {
                            precondition(
                                "incrementAmount needs a value of 8 bytes, a big-endian signed integer.",
                            )
                        })?,
                        None => [0; 8],
                    };
                    let sum = i64::from_be_bytes(before).wrapping_add(amount);
                    sum.to_be_bytes().into()
                }
                Modify::Unclear => continue,
            };
            put(&mut cells, next.clone())?;
            put(&mut changed, next)?;
        }
        Ok((cells, changed))
    }
}

pub fn check_mutations(total: usize) -> Result<()> {
    if (1..=MAX_MUTATIONS).contains(&total) {
        return Ok(());
    }
    Err(invalid(format!(
        "A request must have 1 to {MAX_MUTATIONS} mutations."
    )))
}

pub fn check_rules(total: usize) -> Result<()> {
    if (1..=MAX_MUTATIONS).contains(&total) {
        return Ok(());
    }
    Err(invalid(format!(
        "rules must hold 1 to {MAX_MUTATIONS} rules."
    )))
}
