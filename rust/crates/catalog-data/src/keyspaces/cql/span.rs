//! The part of a table that a statement names.
use super::{
    plan::Plan,
    statement::Term,
    table::{Column, Table},
    value::Env,
    wire::Refusal,
};

const MAX_PARTITION_KEY: usize = 2048;
const MAX_CLUSTERING: usize = 850;

/// One partition, and its clustering columns from `low` to before `high`.
#[derive(Debug, Default)]
pub struct Span {
    /// None for the whole table.
    pub partition: Option<Vec<u8>>,
    pub low: Vec<u8>,
    /// None when nothing ends the span.
    pub high: Option<Vec<u8>>,
    /// The values of the primary key, as far as it is named.
    pub values: Vec<Vec<u8>>,
}
impl Span {
    pub fn partition(&self) -> &[u8] {
        self.partition.as_deref().unwrap_or_default()
    }
}

/// The first key behind all keys that start with `key`. A part of a key starts
/// with 1, so there is one. Behind the empty key there is none.
pub fn after(key: &[u8]) -> Option<Vec<u8>> {
    let end = key.iter().rposition(|byte| *byte != 0xff)?;
    let mut key = key[..=end].to_vec();
    key[end] += 1;
    Some(key)
}

/// Bytes of the values of the partition key and of the clustering columns.
#[derive(Clone, Copy, Default)]
struct Sizes {
    partition: usize,
    clustering: usize,
}
impl Sizes {
    /// Evaluate a value of the key. Its size is checked before anything is made
    /// from it.
    fn value(
        &mut self,
        table: &Table,
        column: &Column,
        term: &Term,
        env: &Env<'_>,
    ) -> Result<Vec<u8>, Refusal> {
        let value = column.of.value(term, env)?.ok_or_else(|| {
            Refusal::invalid(format!(
                "Invalid null value for the key column {}",
                column.name
            ))
        })?;
        if column.key.is_some_and(|key| key < table.partition) {
            self.partition += value.len();
        } else {
            self.clustering += value.len();
        }
        if self.partition > MAX_PARTITION_KEY || self.clustering > MAX_CLUSTERING {
            return Err(Refusal::invalid(format!(
                "A partition key has at most {MAX_PARTITION_KEY} bytes and the clustering columns have at most {MAX_CLUSTERING}."
            )));
        }
        Ok(value)
    }
}

impl Plan<'_> {
    pub fn span(&self, env: &Env<'_>) -> Result<Span, Refusal> {
        if self.key.is_empty() {
            return Ok(Span::default());
        }
        let mut span = Span::default();
        let mut partition = Vec::new();
        let mut sizes = Sizes::default();
        for (place, (term, column)) in self.key.iter().zip(&self.table.columns).enumerate() {
            let value = sizes.value(&self.table, column, term, env)?;
            let part = column.place(&value);
            if place < self.table.partition {
                partition.extend_from_slice(&part);
            } else {
                span.low.extend_from_slice(&part);
            }
            span.values.push(value);
        }
        if sizes.partition == 0 {
            return Err(Refusal::invalid("Key may not be empty"));
        }
        span.partition = Some(partition);
        let before = span.low.clone();
        span.high = after(&before);
        for relation in self.ranged.iter().flatten() {
            let Some(column) = self.table.columns.get(self.key.len()) else {
                continue;
            };
            let mut sizes = sizes; // one range may have two ends
            let value = sizes.value(&self.table, column, &relation.term, env)?;
            let mut edge = Some([before.as_slice(), &column.place(&value)].concat());
            let upper = column.upper(relation.operator);
            if upper == relation.operator.closed() {
                edge = edge.as_deref().and_then(after);
            }
            if upper {
                span.high = edge;
            } else {
                span.low = edge.unwrap_or_default();
            }
        }
        Ok(span)
    }
}
