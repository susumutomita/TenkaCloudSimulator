//! Legacy control API writes share the native IAM role ownership transaction.
use rusqlite::{Connection, TransactionBehavior};
use std::fmt;
use tenka_sim_core::policy::{self, Policy};
use tenka_sim_rules::{
    identity::{self, Conflict, Mutation},
    policy::{SaveError, saved},
};

#[derive(Debug)]
pub enum Error {
    Conflict(&'static str),
    PreconditionFailed,
    ServiceUnavailable,
    Internal(policy::Error),
}

impl From<Conflict> for Error {
    fn from(reason: Conflict) -> Self {
        Self::Conflict(match reason {
            Conflict::Reserved => "The simulator administrator is reserved.",
            Conflict::NativeRole => {
                "This identity name belongs to native IAM. Use the IAM role API to manage it."
            }
        })
    }
}

impl From<SaveError> for Error {
    fn from(reason: SaveError) -> Self {
        match reason {
            SaveError::Reserved => Conflict::Reserved.into(),
            SaveError::PreconditionFailed => Self::PreconditionFailed,
            SaveError::ServiceUnavailable => Self::ServiceUnavailable,
        }
    }
}

impl From<rusqlite::Error> for Error {
    fn from(e: rusqlite::Error) -> Self {
        Self::Internal(e.into())
    }
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Conflict(message) => f.write_str(message),
            Self::PreconditionFailed => policy::Error::PreconditionFailed.fmt(f),
            Self::ServiceUnavailable => policy::Error::ServiceUnavailable.fmt(f),
            Self::Internal(e) => e.fmt(f),
        }
    }
}
impl std::error::Error for Error {}

pub fn mutate(
    db: &mut Connection,
    name: &str,
    policy: Option<&Policy>,
    create: bool,
) -> Result<(), Error> {
    identity::check_name(name)?;
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    // The name is NOCASE. Retired roles still own it, even without a policy.
    let owned = tx
        .prepare("SELECT 1 FROM aws_iam_roles WHERE name=?")?
        .exists([name])?;
    let mutation = identity::mutation(owned, policy, create)?;
    match mutation {
        Mutation::Delete => {
            tx.execute("DELETE FROM identity_policies WHERE name=?", [name])?;
        }
        Mutation::Create(p) | Mutation::Upsert(p) => {
            let (count, exists) = tx.query_row(
                "SELECT count(*),count(CASE WHEN name=? THEN 1 END) FROM identity_policies",
                [name],
                |row| Ok((row.get(0)?, row.get(1)?)),
            )?;
            identity::capacity(count, exists)?;
            let create_only = matches!(mutation, Mutation::Create(_));
            let sql = if create_only {
                "INSERT INTO identity_policies(name,document) VALUES(?,?) ON CONFLICT(name) DO NOTHING"
            } else {
                "INSERT INTO identity_policies(name,document) VALUES(?,?) ON CONFLICT(name) DO UPDATE SET document=excluded.document"
            };
            let document = p.document().map_err(Error::Internal)?;
            let changed = tx.execute(sql, [name, &document])?;
            saved(create_only, changed)?;
        }
    }
    tx.commit()?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn database() -> Connection {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch(
            "CREATE TABLE aws_iam_roles(name TEXT PRIMARY KEY COLLATE NOCASE, deleted INTEGER NOT NULL);
             CREATE TABLE identity_policies(name TEXT PRIMARY KEY, document TEXT NOT NULL);"
        ).unwrap();
        db
    }

    fn read_policy() -> Policy {
        Policy::parse(br#"{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::bucket/*"}]}"#).unwrap()
    }

    fn documents(db: &Connection) -> Vec<String> {
        db.prepare("SELECT document FROM identity_policies ORDER BY name")
            .unwrap()
            .query_map([], |row| row.get(0))
            .unwrap()
            .collect::<Result<_, _>>()
            .unwrap()
    }

    #[test]
    fn active_and_retired_roles_block_case_aliases_and_deletes() {
        let mut db = database();
        db.execute_batch(
            "INSERT INTO aws_iam_roles VALUES('Active',0),('Retired',1);
             INSERT INTO identity_policies VALUES('Active','native');",
        )
        .unwrap();
        let p = read_policy();
        for name in ["Active", "ACTIVE", "retired", "Retired", "Simulator-Admin"] {
            for (policy, create) in [(None, false), (Some(&p), true), (Some(&p), false)] {
                assert!(matches!(
                    mutate(&mut db, name, policy, create),
                    Err(Error::Conflict(_))
                ));
                assert!(db.is_autocommit());
                assert_eq!(documents(&db), ["native"]);
            }
        }
    }

    #[test]
    fn create_only_preserves_existing_document_and_delete_is_idempotent() {
        let mut db = database();
        let p = read_policy();
        db.execute(
            "INSERT INTO identity_policies VALUES('legacy','original')",
            [],
        )
        .unwrap();
        assert!(matches!(
            mutate(&mut db, "legacy", Some(&p), true),
            Err(Error::PreconditionFailed)
        ));
        assert_eq!(documents(&db), ["original"]);
        mutate(&mut db, "legacy", Some(&p), false).unwrap();
        assert_eq!(documents(&db), [p.document().unwrap()]);
        mutate(&mut db, "legacy", None, false).unwrap();
        mutate(&mut db, "legacy", None, false).unwrap();
        assert!(documents(&db).is_empty());
        mutate(&mut db, "legacy", Some(&p), true).unwrap();
        mutate(&mut db, "LEGACY", Some(&p), true).unwrap();
        assert_eq!(documents(&db).len(), 2);
    }

    #[test]
    fn at_capacity_only_new_names_are_refused() {
        let mut db = database();
        db.execute_batch(
            "WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1000)
             INSERT INTO identity_policies SELECT 'legacy-'||i, 'original' FROM n;",
        )
        .unwrap();
        let p = read_policy();
        for create in [false, true] {
            assert!(matches!(
                mutate(&mut db, "overflow", Some(&p), create),
                Err(Error::ServiceUnavailable)
            ));
        }
        assert!(matches!(
            mutate(&mut db, "legacy-1", Some(&p), true),
            Err(Error::PreconditionFailed)
        ));
        mutate(&mut db, "legacy-1", Some(&p), false).unwrap();
        mutate(&mut db, "legacy-1", None, false).unwrap();
        mutate(&mut db, "overflow", Some(&p), true).unwrap();
        assert_eq!(documents(&db).len(), 1000);
    }

    #[test]
    fn missing_ownership_table_fails_closed() {
        let mut db = database();
        db.execute_batch(
            "INSERT INTO identity_policies VALUES('legacy','original');
             DROP TABLE aws_iam_roles;",
        )
        .unwrap();
        let p = read_policy();
        for policy in [None, Some(&p)] {
            assert!(matches!(
                mutate(&mut db, "legacy", policy, false),
                Err(Error::Internal(_))
            ));
            assert!(db.is_autocommit());
            assert_eq!(documents(&db), ["original"]);
        }
    }

    #[test]
    fn failed_statement_rolls_back_every_change() {
        let mut db = database();
        db.execute_batch(
            "INSERT INTO identity_policies VALUES('legacy','original');
             CREATE TRIGGER fail AFTER UPDATE ON identity_policies BEGIN
               INSERT INTO identity_policies VALUES('side-effect','trigger');
               SELECT RAISE(FAIL,'injected failure');
             END;",
        )
        .unwrap();
        assert!(matches!(
            mutate(&mut db, "legacy", Some(&read_policy()), false),
            Err(Error::Internal(_))
        ));
        assert!(db.is_autocommit());
        assert_eq!(documents(&db), ["original"]);
    }
}
