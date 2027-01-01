//! Byte-compatible catalog values: length-prefixed binary strings and
//! IEEE 754 scores in network byte order. RESP formatting is separate.
use super::Error;
use std::collections::BTreeMap;

#[derive(Clone, Debug, Default, PartialEq)]
pub struct Value {
    pub kind: String,
    pub stored: bool,
    /// Unix milliseconds. Zero denotes a value without an expiry.
    pub expires: i64,
    pub text: Vec<u8>,
    pub list: Vec<Vec<u8>>,
    /// Sets use the field names only.
    pub hash: BTreeMap<Vec<u8>, Vec<u8>>,
    pub scores: BTreeMap<Vec<u8>, f64>,
}

fn add(out: &mut Vec<u8>, item: &[u8]) {
    let mut len = item.len();
    while len >= 128 {
        out.push(len as u8 | 0x80);
        len >>= 7;
    }
    out.push(len as u8);
    out.extend_from_slice(item);
}

fn next(data: &mut &[u8]) -> Result<Vec<u8>, Error> {
    let mut len = 0u64;
    for index in 0..10 {
        let (&byte, rest) = data.split_first().ok_or(Error::Stored)?;
        *data = rest;
        if index == 9 && byte > 1 {
            return Err(Error::Stored);
        }
        len |= u64::from(byte & 127) << (7 * index);
        if byte < 128 {
            let n = usize::try_from(len).map_err(|_| Error::Stored)?;
            let (item, tail) = data.split_at_checked(n).ok_or(Error::Stored)?;
            *data = tail;
            return Ok(item.to_vec());
        }
    }
    Err(Error::Stored)
}

impl Value {
    pub fn empty(&self) -> bool {
        self.kind != "string"
            && self.list.is_empty()
            && self.hash.is_empty()
            && self.scores.is_empty()
    }
    pub fn encode(&self) -> Vec<u8> {
        if self.kind == "string" {
            return self.text.clone();
        }
        let mut out = Vec::new();
        for item in &self.list {
            add(&mut out, item);
        }
        for (field, value) in &self.hash {
            add(&mut out, field);
            if self.kind == "hash" {
                add(&mut out, value);
            }
        }
        for (member, score) in &self.scores {
            add(&mut out, member);
            out.extend_from_slice(&score.to_be_bytes());
        }
        out
    }

    pub fn decode(kind: &str, mut data: &[u8]) -> Result<Self, Error> {
        let mut value = Self {
            kind: kind.into(),
            stored: true,
            ..Self::default()
        };
        if kind == "string" {
            value.text = data.to_vec();
            return Ok(value);
        }
        while !data.is_empty() {
            let item = next(&mut data)?;
            match kind {
                "list" => value.list.push(item),
                "set" => {
                    value.hash.insert(item, Vec::new());
                }
                "hash" => {
                    value.hash.insert(item, next(&mut data)?);
                }
                "zset" => {
                    let (score, tail) = data.split_first_chunk::<8>().ok_or(Error::Stored)?;
                    data = tail;
                    value.scores.insert(item, f64::from_be_bytes(*score));
                }
                _ => return Err(Error::Stored),
            }
        }
        Ok(value)
    }
}
