//! Filters of the cells of a row. An evaluation counts its work and ends when
//! a request costs too much.
use super::{
    Result, exhausted,
    row::{Cell, Span, TimeRange},
};
use alloc::{boxed::Box, format, string::String, vec::Vec};

/// The cells that an interleave can make of a row.
const MAX_POOLED: usize = 20_000;
/// The steps of a request: one for each instruction and byte, 64 for each cell.
const MAX_WORK: u64 = 500_000_000;

/// A regular expression that a whole byte string must match.
pub trait Pattern {
    /// The size of its program.
    fn cost(&self) -> u64;
    fn matches(&self, text: &[u8]) -> bool;
}

/// A filter without sink, rowSampleFilter, applyLabelTransformer and
/// valueBitmaskFilter.
pub enum Filter<P> {
    PassAll,
    BlockAll,
    Chain(Vec<Self>),
    Interleave(Vec<Self>),
    Condition {
        predicate: Box<Self>,
        matched: Option<Box<Self>>,
        unmatched: Option<Box<Self>>,
    },
    StripValue,
    RowKey(P),
    Family(P),
    Qualifier(P),
    Value(P),
    ColumnRange(String, Span),
    ValueRange(Span),
    TimestampRange(TimeRange),
    RowOffset(usize),
    RowLimit(usize),
    ColumnLimit(usize),
}

/// A cell that came through a filter. It has its position and that of its
/// column in the row, so that filters compare the columns of a row only once.
#[derive(Clone)]
pub struct Passed<'a> {
    pub cell: &'a Cell,
    /// Empty after stripValueTransformer.
    pub value: &'a [u8],
    at: usize,
    column: usize,
}

/// Applies filters to the rows of one request.
#[derive(Default)]
pub struct Evaluation {
    work: u64,
}

impl Evaluation {
    /// The cells of a row that a filter passes.
    pub fn row<'a, P: Pattern>(
        &mut self,
        filter: Option<&Filter<P>>,
        key: &[u8],
        cells: &'a [Cell],
    ) -> Result<Vec<Passed<'a>>> {
        let mut column = 0;
        let row = cells
            .iter()
            .enumerate()
            .map(|(at, cell)| {
                if at == 0 || !cell.same_column(&cells[at - 1]) {
                    column = at;
                }
                Passed {
                    cell,
                    value: &cell.value,
                    at,
                    column,
                }
            })
            .collect();
        match filter {
            Some(filter) => self.apply(filter, key, row),
            None => Ok(row),
        }
    }

    fn spend(&mut self, steps: u64) -> Result<()> {
        self.work = self.work.saturating_add(steps);
        if self.work > MAX_WORK {
            return Err(exhausted(
                "The filter does more work than the simulator allows in one request. Read fewer rows or use a simpler filter.",
            ));
        }
        Ok(())
    }

    fn matches(&mut self, pattern: &impl Pattern, text: &[u8]) -> Result<bool> {
        self.spend(pattern.cost().saturating_mul(text.len() as u64 + 1))?;
        Ok(pattern.matches(text))
    }

    fn within(&mut self, span: &Span, text: &[u8]) -> Result<bool> {
        let ends = span.low.len() + span.high.as_ref().map_or(0, Vec::len);
        self.spend(text.len().min(ends) as u64)?;
        Ok(span.holds(text))
    }

    fn apply<'a, P: Pattern>(
        &mut self,
        filter: &Filter<P>,
        key: &[u8],
        mut cells: Vec<Passed<'a>>,
    ) -> Result<Vec<Passed<'a>>> {
        self.spend(64 * (cells.len() as u64 + 1))?;
        // The cells for which a check is true.
        let mut pass = |check: &mut dyn FnMut(&mut Self, &Passed<'a>) -> Result<bool>| {
            let mut kept = Vec::new();
            for cell in core::mem::take(&mut cells) {
                if check(self, &cell)? {
                    kept.push(cell);
                }
            }
            Ok(kept)
        };
        match filter {
            Filter::PassAll => Ok(cells),
            Filter::BlockAll => Ok(Vec::new()),
            Filter::Chain(filters) => filters
                .iter()
                .try_fold(cells, |cells, filter| self.apply(filter, key, cells)),
            Filter::Interleave(filters) => {
                let mut pooled = Vec::new();
                for filter in filters {
                    let some = self.apply(filter, key, cells.clone())?;
                    if pooled.len() + some.len() > MAX_POOLED {
                        return Err(exhausted(format!(
                            "The filter makes more than {MAX_POOLED} cells of one row."
                        )));
                    }
                    pooled.extend(some);
                }
                pooled.sort_by_key(|cell| cell.at);
                Ok(pooled)
            }
            Filter::Condition {
                predicate,
                matched,
                unmatched,
            } => {
                let found = !self.apply(predicate, key, cells.clone())?.is_empty();
                match if found { matched } else { unmatched } {
                    Some(branch) => self.apply(branch, key, cells),
                    None => Ok(Vec::new()),
                }
            }
            Filter::StripValue => {
                for cell in &mut cells {
                    cell.value = &[];
                }
                Ok(cells)
            }
            Filter::RowKey(pattern) => {
                if !self.matches(pattern, key)? {
                    cells.clear();
                }
                Ok(cells)
            }
            Filter::Family(p) => pass(&mut |work, c| work.matches(p, c.cell.family.as_bytes())),
            Filter::Qualifier(p) => pass(&mut |work, c| work.matches(p, &c.cell.qualifier)),
            Filter::Value(p) => pass(&mut |work, c| work.matches(p, c.value)),
            Filter::ColumnRange(family, span) => pass(&mut |work, c| {
                Ok(*c.cell.family == **family && work.within(span, &c.cell.qualifier)?)
            }),
            Filter::ValueRange(span) => pass(&mut |work, c| work.within(span, c.value)),
            Filter::TimestampRange(times) => pass(&mut |_, c| Ok(times.holds(c.cell.stamp))),
            Filter::RowOffset(count) => Ok(cells.into_iter().skip(*count).collect()),
            Filter::RowLimit(count) => {
                cells.truncate(*count);
                Ok(cells)
            }
            Filter::ColumnLimit(count) => {
                let (mut column, mut newer) = (None, 0);
                pass(&mut |_, c| {
                    let again = column.replace(c.column) == Some(c.column);
                    newer = if again { newer + 1 } else { 0 };
                    Ok(newer < *count)
                })
            }
        }
    }
}
