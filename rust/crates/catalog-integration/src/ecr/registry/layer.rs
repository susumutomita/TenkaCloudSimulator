//! Read a layer part by part. It holds no transaction, so other requests go
//! on between two parts.
use super::{Result, State, lock};
use rusqlite::{OptionalExtension, params};
use sha2::{Digest, Sha256};
use std::fmt::Write;
use tenka_sim_aws_catalog::store::Error;

pub struct Layer {
    state: State,
    blob: i64,
    at: i64,
    end: i64,
}

impl Layer {
    pub(super) fn new(state: State, blob: i64, at: i64, end: i64) -> Self {
        Self {
            state,
            blob,
            at,
            end,
        }
    }

    /// The bytes that are still to come.
    pub fn left(&self) -> u64 {
        u64::try_from(self.end - self.at).unwrap_or_default()
    }

    fn read(&mut self) -> Result<Vec<u8>> {
        let missing = Error::Invalid("a part of the layer is missing");
        let (start, mut part): (i64, Vec<u8>) = lock(&self.state)?
            .query_row(
                "SELECT start, data FROM aws_ecr_parts WHERE blob=? AND start<=? ORDER BY start DESC LIMIT 1",
                params![self.blob, self.at],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .optional()?
            .ok_or(Error::Invalid("the layer was deleted"))?;
        let skipped = usize::try_from(self.at - start).unwrap_or(usize::MAX);
        if skipped >= part.len() {
            return Err(missing.into());
        }
        part.drain(..skipped);
        part.truncate(usize::try_from(self.end - self.at).unwrap_or(usize::MAX));
        self.at += part.len() as i64;
        Ok(part)
    }

    pub(super) fn digest(mut self) -> Result<String> {
        let mut sum = Sha256::new();
        while self.at < self.end {
            sum.update(self.read()?);
        }
        Ok(text(&sum.finalize()))
    }
}

/// An error ends the answer before its declared length, so the client knows
/// that it does not have the whole layer.
pub struct Broken;
impl Iterator for Layer {
    type Item = std::result::Result<Vec<u8>, Broken>;
    fn next(&mut self) -> Option<Self::Item> {
        if self.at >= self.end {
            return None;
        }
        let part = self.read().map_err(|_| Broken);
        if part.is_err() {
            self.at = self.end;
        }
        Some(part)
    }
}

fn text(sum: &[u8]) -> String {
    sum.iter().fold("sha256:".to_owned(), |mut text, byte| {
        let _ = write!(text, "{byte:02x}");
        text
    })
}

pub(super) fn digest(bytes: &[u8]) -> String {
    text(&Sha256::digest(bytes))
}
