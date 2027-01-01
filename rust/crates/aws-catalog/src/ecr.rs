//! Repositories of Amazon ECR that a CloudFormation stack declares.
use crate::{
    Service, admit,
    declared::{Creation, Declared, plain},
    raw::{Fault, Raw},
    references,
    store::{self, Row, read, write},
    value::Failure,
};
use anyhow::{Result, anyhow};
use rusqlite::{Connection, Transaction};
use serde_json::Value;
use std::sync::OnceLock;
use time::OffsetDateTime;

const NOT_EMPTY: &str = "RepositoryNotEmptyException";

/// Refuses to delete a repository with images without force.
pub fn empty(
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
        return Err(Failure {
            fields: Default::default(),
            code: Some(NOT_EMPTY.into()),
            fault: Fault {
                kind: "conflict".into(),
                message: format!("The repository with name '{name}' in registry with id '{account}' cannot be deleted because it still contains images"),
            },
        }
        .into());
    }
    Ok(())
}

/// One validated CreateRepository request of a stack.
pub struct Repository(Declared);

impl Repository {
    /// Reads what a stack declares with the input shape of CreateRepository.
    pub fn prepare(
        region: &str,
        account: &str,
        input: &Value,
        now: OffsetDateTime,
    ) -> Result<Self> {
        static SERVICE: OnceLock<Result<Service, String>> = OnceLock::new();
        let service = SERVICE
            .get_or_init(|| crate::load("ecr").map_err(|e| e.to_string()))
            .as_ref()
            .map_err(|e| anyhow!("{e}"))?;
        let creation = Creation {
            service,
            operation: "CreateRepository",
            kind: "repository",
            region,
            account,
            now,
        };
        creation.read(input, |_| Ok(())).map(Self)
    }
    pub fn arn(&self) -> &str {
        &self.0.row.arn
    }
    pub fn name(&self) -> &str {
        &self.0.row.name
    }
    pub fn uri(&self) -> &str {
        match self.0.row.document.get("repositoryUri") {
            Some(Raw::String(uri)) => uri,
            _ => "",
        }
    }
    pub fn authorize<E>(
        &self,
        mut authorize: impl FnMut(&str, &str) -> Result<(), E>,
    ) -> Result<(), E> {
        authorize("ecr:CreateRepository", self.arn())?;
        if !self.0.row.tags.is_empty() {
            authorize("ecr:TagResource", self.arn())?;
        }
        Ok(())
    }
    /// Returns the place in the order of creation. It tells this repository from a
    /// later one with the same name.
    pub fn create(&self, tx: &Transaction<'_>) -> Result<i64> {
        let mut row = self.0.row.clone();
        admit::insert(tx, self.0.resource, &mut row, None).map_err(plain)?;
        Ok(row.seq)
    }
}

/// The repository that a stack created.
pub struct Deletion<'a> {
    pub region: &'a str,
    pub name: &'a str,
    pub account: &'a str,
    pub sequence: &'a str,
    pub empty_on_delete: bool,
}

pub enum Refusal {
    NotEmpty(String),
    Failed(anyhow::Error),
}

impl From<references::Error> for Refusal {
    fn from(error: references::Error) -> Self {
        match error {
            references::Error::Modeled(f) if f.code.as_deref() == Some(NOT_EMPTY) => {
                Self::NotEmpty(f.fault.message)
            }
            other => Self::Failed(plain(other)),
        }
    }
}

impl Deletion<'_> {
    fn target(&self, db: &Connection) -> Result<Option<Row>, Refusal> {
        let row = match read::find(db, "ecr", self.region, "repository", "", self.name) {
            // A call of the API already removed it.
            Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => return Ok(None),
            found => found.map_err(references::Error::Store)?,
        };
        // Who deletes a repository and creates one with the same name gets the same ARN.
        if row.seq.to_string() != self.sequence {
            return Err(Refusal::Failed(anyhow!(
                "the repository has been replaced outside the stack"
            )));
        }
        empty(db, &row.arn, self.name, self.account, self.empty_on_delete)?;
        Ok(Some(row))
    }
    /// Runs before a stack stops its virtual machine. Deleting asks the same again.
    pub fn check(&self, db: &Connection) -> Result<(), Refusal> {
        self.target(db).map(|_| ())
    }
    pub fn delete(&self, tx: &Transaction<'_>) -> Result<(), Refusal> {
        if let Some(row) = self.target(tx)? {
            write::delete_row(tx, &row).map_err(references::Error::Store)?;
        }
        Ok(())
    }
}
