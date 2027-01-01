//! The repository of a CloudFormation stack, and the images that keep a
//! repository from its deletion.
use crate::{
    Service, admit,
    attach::fault,
    raw::Raw,
    rds::clock,
    references,
    stack::{declare, error},
    store::{self, Row, read, write},
    value::Failure,
};
use anyhow::{Result, anyhow};
use rusqlite::{Connection, Transaction};
use serde_json::Value;
use std::sync::OnceLock;
use tenka_sim_rules::aws::ecr as rules;
use time::OffsetDateTime;
#[cfg(all(test, any(feature = "service-ecr", feature = "all-services")))]
mod tests;

pub const MODEL: &str = "ecr";
pub const KIND: &str = "repository";

/// Refuse to delete a repository with images without `force`.
pub fn check_contents(
    db: &Connection,
    arn: &str,
    name: &str,
    account: &str,
    force: bool,
) -> references::Result<()> {
    let populated: bool = db
        .query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_ecr_images WHERE repository=?)",
            [arn],
            |r| r.get(0),
        )
        .map_err(store::Error::from)?;
    if populated && !force {
        return Err(fault(
            "conflict",
            "RepositoryNotEmptyException",
            rules::not_empty(name, account),
        )
        .into());
    }
    Ok(())
}

/// One validated CreateRepository request of a stack.
pub struct Declared {
    resource: &'static Value,
    row: Row,
}

fn binding() -> Result<&'static Service> {
    static SERVICE: OnceLock<Result<Service, String>> = OnceLock::new();
    SERVICE
        .get_or_init(|| crate::load(MODEL).map_err(|e| e.to_string()))
        .as_ref()
        .map_err(|e| anyhow!("{e}"))
}

/// Read what a stack declares with the input shape and the checks of
/// CreateRepository.
pub fn prepare(
    region: &str,
    account: &str,
    input: &Value,
    now: OffsetDateTime,
) -> Result<Declared> {
    let scope = (region, account);
    let service = binding()?;
    let (resource, row) = declare(
        service,
        "CreateRepository",
        KIND,
        scope,
        input,
        clock(now),
        |_| Ok(()),
    )?;
    Ok(Declared { resource, row })
}

impl Declared {
    pub fn arn(&self) -> &str {
        &self.row.arn
    }
    pub fn name(&self) -> &str {
        &self.row.name
    }
    pub fn uri(&self) -> &str {
        match self.row.document.get("repositoryUri") {
            Some(Raw::String(uri)) => uri,
            _ => "",
        }
    }
    pub fn authorize<E>(
        &self,
        mut authorize: impl FnMut(&str, &str) -> Result<(), E>,
    ) -> Result<(), E> {
        authorize("ecr:CreateRepository", self.arn())?;
        if !self.row.tags.is_empty() {
            authorize("ecr:TagResource", self.arn())?;
        }
        Ok(())
    }
    /// Store the repository and give the sequence that tells it from a later
    /// one of the same name. The caller commits when the whole stack succeeds.
    pub fn create(&self, tx: &Transaction<'_>) -> Result<i64> {
        let mut row = self.row.clone();
        admit::admit(tx, self.resource, &mut row, None).map_err(error)?;
        write::insert_row(tx, &row)?;
        Ok(row.seq)
    }
}

/// The repository that a stack created, and how it ends.
pub struct Deletion<'a> {
    pub region: &'a str,
    pub account: &'a str,
    pub name: &'a str,
    pub sequence: &'a str,
    pub empty_on_delete: bool,
}

#[derive(Debug)]
pub enum Kept {
    Images(String),
    /// The ARN is used again if a caller deletes and recreates the same name.
    Replaced,
    Store,
}
impl From<references::Error> for Kept {
    fn from(error: references::Error) -> Self {
        match error {
            references::Error::Modeled(Failure { fault, code, .. })
                if code.as_deref() == Some("RepositoryNotEmptyException") =>
            {
                Self::Images(fault.message)
            }
            _ => Self::Store,
        }
    }
}

impl Deletion<'_> {
    /// None when an API call removed the repository already.
    fn target(&self, db: &Connection) -> std::result::Result<Option<Row>, Kept> {
        let row = match read::find(db, MODEL, self.region, KIND, "", self.name) {
            Ok(row) => row,
            Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => return Ok(None),
            Err(_) => return Err(Kept::Store),
        };
        if row.seq.to_string() != self.sequence {
            return Err(Kept::Replaced);
        }
        check_contents(db, &row.arn, self.name, self.account, self.empty_on_delete)?;
        Ok(Some(row))
    }
    /// For a stack that stops its virtual machine before it removes anything.
    pub fn check(&self, db: &Connection) -> std::result::Result<(), Kept> {
        self.target(db).map(|_| ())
    }
    /// Whether nothing of this name is left.
    pub fn gone(&self, db: &Connection) -> std::result::Result<bool, Kept> {
        Ok(self.target(db)?.is_none())
    }
    pub fn delete(&self, tx: &Transaction<'_>) -> std::result::Result<(), Kept> {
        match self.target(tx)? {
            Some(row) => write::delete_row(tx, &row).map_err(|_| Kept::Store),
            None => Ok(()),
        }
    }
}
