//! The history of deployments. It has its own budget of bytes and gives way
//! to newer history, so finished work never blocks a write. A record belongs
//! to the ID of its resource group in lower case and is deleted with it.
use super::{Result, internal, refuse, store};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::Value;

/// The newest deployments of a resource group that are kept.
const KEPT: i64 = 50;
/// The bytes of all deployments.
const BYTES: i64 = 8 << 20;
const HISTORY: &str = "deployments";

/// One kind of document about a deployment, with the limit of its text.
pub(super) struct Records {
    pub kind: &'static str,
    limit: usize,
}

pub(super) const DEPLOYMENTS: Records = Records {
    kind: "deployment",
    limit: 640 << 10,
};
pub(super) const TEMPLATES: Records = Records {
    kind: "deployment template",
    limit: 1 << 20,
};
pub(super) const OPERATIONS: Records = Records {
    kind: "deployment operations",
    limit: 640 << 10,
};

fn read(text: &str) -> Result<Value> {
    serde_json::from_str(text)
        .ok()
        .filter(Value::is_object)
        .ok_or_else(internal)
}

impl Records {
    pub fn find(&self, tx: &Transaction<'_>, key: &str) -> Result<Option<Value>> {
        tx.query_row(
            "SELECT document FROM azure_arm_records WHERE kind=? AND key=?",
            [self.kind, key],
            |row| row.get::<_, String>(0),
        )
        .optional()?
        .map(|text| read(&text))
        .transpose()
    }

    /// The records of a scope after a position, oldest first.
    pub fn after(
        &self,
        tx: &Transaction<'_>,
        scope: &str,
        position: i64,
    ) -> Result<Vec<(i64, Value)>> {
        tx.prepare_cached(
            "SELECT seq, document FROM azure_arm_records
             WHERE kind=? AND scope=? AND seq>? ORDER BY seq",
        )?
        .query_map(params![self.kind, scope, position], |row| {
            Ok((row.get(0)?, row.get::<_, String>(1)?))
        })?
        .map(|found| {
            let (seq, text) = found?;
            Ok((seq, read(&text)?))
        })
        .collect()
    }

    /// Create or replace a record, which becomes the newest. The oldest give
    /// way beyond the number for the scope and beyond the bytes, but never
    /// the one just saved.
    pub fn save(
        &self,
        tx: &Transaction<'_>,
        key: &str,
        scope: &str,
        document: &Value,
    ) -> Result<()> {
        let text = store::written(document, false);
        if text.len() > self.limit {
            return Err(refuse(format!(
                "The {} exceeds the simulator's {} KiB limit.",
                self.kind,
                self.limit >> 10
            )));
        }
        tx.execute(
            "INSERT INTO azure_arm_records VALUES(?,?,?,?,?,?)
             ON CONFLICT(kind, key) DO UPDATE SET document=excluded.document, seq=excluded.seq",
            params![self.kind, key, scope, text, store::next_seq(tx)?, HISTORY],
        )?;
        tx.execute(
            "DELETE FROM azure_arm_records WHERE history=? AND key<>? AND key IN
             (SELECT key FROM azure_arm_records WHERE kind=? AND scope=?
              ORDER BY seq DESC LIMIT -1 OFFSET ?)",
            params![HISTORY, key, self.kind, scope, KEPT],
        )?;
        tx.execute(
            "DELETE FROM azure_arm_records WHERE history=?3 AND key<>?1 AND key IN
             (SELECT key FROM
              (SELECT key, sum(length(CAST(document AS BLOB))) OVER
                (ORDER BY key=?1 DESC, seq DESC ROWS UNBOUNDED PRECEDING) AS total
               FROM azure_arm_records WHERE history=?3)
              WHERE total > ?2)",
            params![key, BYTES, HISTORY],
        )?;
        Ok(())
    }
}

/// Delete all records of a deployment.
pub(super) fn remove(tx: &Transaction<'_>, key: &str) -> Result<()> {
    tx.execute(
        "DELETE FROM azure_arm_records WHERE history=? AND key=?",
        [HISTORY, key],
    )?;
    Ok(())
}
