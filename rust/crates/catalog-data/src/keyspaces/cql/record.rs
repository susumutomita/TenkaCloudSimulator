//! A stored row: its keys, and the values of its other columns with the time
//! at which each of them ends.
use super::{table::Column, wire::Refusal};
use std::collections::BTreeMap;

/// Without an end a value stays.
fn live(expires: i64, now: i64) -> bool {
    expires == 0 || expires > now
}

#[derive(Debug, Default, PartialEq)]
pub struct Cell {
    /// Seconds since 1970 began, or 0 for never.
    pub expires: i64,
    pub value: Vec<u8>,
}

#[derive(Debug, Default, PartialEq)]
pub struct Record {
    /// An INSERT wrote the row, so it exists without a regular column.
    pub marked: bool,
    /// When the mark ends, or 0 for never.
    pub expires: i64,
    /// The values of the primary key.
    pub keys: Vec<Vec<u8>>,
    /// The other values by the stored position of their column.
    pub cells: BTreeMap<u64, Cell>,
}

/// A number in groups of seven bits, the lowest first.
fn write_number(out: &mut Vec<u8>, mut number: u64) {
    while number >= 0x80 {
        out.push(number as u8 | 0x80);
        number >>= 7;
    }
    out.push(number as u8);
}
fn read_number(data: &mut &[u8]) -> Option<u64> {
    let mut number = 0;
    for (place, byte) in data.iter().enumerate().take(10) {
        number |= u64::from(byte & 0x7f) << (7 * place);
        if byte & 0x80 == 0 {
            *data = &data[place + 1..];
            return (place < 9 || *byte < 2).then_some(number);
        }
    }
    None
}
fn write_value(out: &mut Vec<u8>, value: &[u8]) {
    write_number(out, value.len() as u64);
    out.extend_from_slice(value);
}
fn read_value<'d>(data: &mut &'d [u8]) -> Option<&'d [u8]> {
    let size = usize::try_from(read_number(data)?).ok()?;
    let (value, rest) = data.split_at_checked(size)?;
    *data = rest;
    Some(value)
}

impl Record {
    /// Remove what ended, and tell whether the row still exists.
    pub fn prune(&mut self, now: i64) -> bool {
        self.marked = self.marked && live(self.expires, now);
        self.cells.retain(|_, cell| live(cell.expires, now));
        self.marked || !self.cells.is_empty()
    }

    /// When the last part of the row ends. None for never.
    pub fn end(&self) -> Option<i64> {
        let mark = self.marked.then_some(self.expires);
        let ends = || {
            mark.into_iter()
                .chain(self.cells.values().map(|c| c.expires))
        };
        if ends().any(|end| end == 0) {
            return None;
        }
        ends().max()
    }

    pub fn value(&self, column: &Column) -> Option<&[u8]> {
        match column.key {
            Some(key) => self.keys.get(key).map(Vec::as_slice),
            None => self.cell(column).map(|cell| cell.value.as_slice()),
        }
    }
    pub fn cell(&self, column: &Column) -> Option<&Cell> {
        self.cells.get(&(column.index as u64))
    }

    pub fn encode(&self) -> Vec<u8> {
        let mut out = vec![u8::from(self.marked)];
        write_number(&mut out, self.expires as u64);
        for key in &self.keys {
            write_value(&mut out, key);
        }
        for (index, cell) in &self.cells {
            write_number(&mut out, *index);
            write_number(&mut out, cell.expires as u64);
            write_value(&mut out, &cell.value);
        }
        out
    }

    /// Read what `encode` wrote for a table with this number of key columns.
    pub fn decode(mut data: &[u8], keys: usize) -> Option<Self> {
        let data = &mut data;
        let mut record = Self {
            marked: read_number(data)? == 1,
            expires: read_number(data)? as i64,
            ..Self::default()
        };
        for _ in 0..keys {
            record.keys.push(read_value(data)?.to_vec());
        }
        while !data.is_empty() {
            let index = read_number(data)?;
            let expires = read_number(data)? as i64;
            let value = read_value(data)?.to_vec();
            record.cells.insert(index, Cell { expires, value });
        }
        Some(record)
    }
}

/// The last row of a page, from which the next page goes on.
#[derive(Debug, Default, PartialEq)]
pub struct Cursor {
    /// Rows that LIMIT still allows, or 0 without one.
    pub left: i64,
    pub partition: Vec<u8>,
    pub clustering: Vec<u8>,
}
impl Cursor {
    pub fn encode(&self) -> Vec<u8> {
        let mut out = Vec::new();
        write_number(&mut out, self.left as u64);
        write_value(&mut out, &self.partition);
        out.extend_from_slice(&self.clustering);
        out
    }
    pub fn decode(mut data: &[u8]) -> Result<Self, Refusal> {
        let data = &mut data;
        let read = |data: &mut &[u8]| {
            let left = i64::try_from(read_number(data)?).ok()?;
            let partition = read_value(data)?.to_vec();
            Some((left, partition))
        };
        let (left, partition) =
            read(data).ok_or_else(|| Refusal::invalid("Invalid value for the paging state"))?;
        Ok(Self {
            left,
            partition,
            clustering: data.to_vec(),
        })
    }
}
