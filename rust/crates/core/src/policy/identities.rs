use super::{ADMINISTRATOR, Decision, Error, Policy, PolicyContext, Result};
use rusqlite::{Connection, OptionalExtension, TransactionBehavior};
use tenka_sim_rules::policy as rules;

impl From<rules::SaveError> for Error {
    fn from(reason: rules::SaveError) -> Self {
        match reason {
            rules::SaveError::Reserved => {
                Error::Invalid("the simulator administrator is reserved".into())
            }
            rules::SaveError::ServiceUnavailable => Error::ServiceUnavailable,
            rules::SaveError::PreconditionFailed => Error::PreconditionFailed,
        }
    }
}

pub struct Identities<'a> {
    db: &'a mut Connection,
}

/// Hold the policy revision, not the connection, over a multi-resource check.
pub struct Snapshot {
    admin: bool,
    policy: Option<Policy>,
}

impl Snapshot {
    pub fn decision_known(
        &self,
        action: &str,
        resource: &str,
        values: &PolicyContext,
        absent: &[&str],
    ) -> Decision {
        rules::decision(
            self.admin,
            self.policy.as_deref(),
            action,
            resource,
            Some((values, absent)),
        )
    }

    pub fn policy(&self) -> Option<&Policy> {
        self.policy.as_ref()
    }
    pub fn decision(&self, action: &str, resource: &str) -> Decision {
        rules::decision(self.admin, self.policy.as_deref(), action, resource, None)
    }
}

impl<'a> Identities<'a> {
    pub fn new(db: &'a mut Connection) -> Self {
        Self { db }
    }

    pub fn set(&mut self, name: &str, policy: &Policy) -> Result<()> {
        self.save(name, policy, false)
    }
    pub fn create(&mut self, name: &str, policy: &Policy) -> Result<()> {
        self.save(name, policy, true)
    }

    fn save(&mut self, name: &str, policy: &Policy, create: bool) -> Result<()> {
        rules::writable(name)?;
        let tx = self
            .db
            .transaction_with_behavior(TransactionBehavior::Immediate)?;
        let count: i64 =
            tx.query_row("SELECT count(*) FROM identity_policies", [], |r| r.get(0))?;
        if rules::requires_existing(count) {
            let exists = tx
                .prepare("SELECT 1 FROM identity_policies WHERE name=?")?
                .exists([name])?;
            rules::existing_at_capacity(exists)?;
        }
        let sql = if create {
            "INSERT INTO identity_policies(name,document) VALUES(?,?) ON CONFLICT(name) DO NOTHING"
        } else {
            "INSERT INTO identity_policies(name,document) VALUES(?,?) ON CONFLICT(name) DO UPDATE SET document=excluded.document"
        };
        let changed = tx.execute(sql, [name, &policy.document()?])?;
        rules::saved(create, changed)?;
        tx.commit()?;
        Ok(())
    }

    pub fn delete(&self, name: &str) -> Result<()> {
        self.db
            .execute("DELETE FROM identity_policies WHERE name=?", [name])?;
        Ok(())
    }
    pub fn names(&self) -> Result<Vec<String>> {
        let mut names = vec![ADMINISTRATOR.to_owned()];
        let mut query = self
            .db
            .prepare("SELECT name FROM identity_policies ORDER BY name")?;
        for name in query.query_map([], |r| r.get::<_, String>(0))? {
            names.push(name?);
        }
        Ok(names)
    }
    pub fn policy(&self, name: &str) -> Result<Option<Policy>> {
        Self::read_policy(self.db, name)
    }
    fn read_policy(db: &Connection, name: &str) -> Result<Option<Policy>> {
        let doc = db
            .query_row(
                "SELECT document FROM identity_policies WHERE name=?",
                [name],
                |r| r.get::<_, String>(0),
            )
            .optional()?;
        doc.map(|data| Policy::parse_role(data.as_bytes()))
            .transpose()
    }
    pub fn snapshot(&self, name: &str) -> Result<Snapshot> {
        Self::snapshot_in(self.db, name)
    }
    /// Read policy inside the operation's existing SQLite transaction.
    pub fn snapshot_in(db: &Connection, name: &str) -> Result<Snapshot> {
        let admin = rules::is_administrator(name);
        let policy = if admin {
            None
        } else {
            Self::read_policy(db, name)?
        };
        Ok(Snapshot { admin, policy })
    }
    pub fn decision(&self, name: &str, action: &str, resource: &str) -> Result<Decision> {
        Ok(self.snapshot(name)?.decision(action, resource))
    }
    pub fn decision_known(
        &self,
        name: &str,
        action: &str,
        resource: &str,
        values: &PolicyContext,
        absent: &[&str],
    ) -> Result<Decision> {
        let snapshot = self.snapshot(name)?;
        Ok(rules::decision(
            snapshot.admin,
            snapshot.policy.as_deref(),
            action,
            resource,
            Some((values, absent)),
        ))
    }
}
