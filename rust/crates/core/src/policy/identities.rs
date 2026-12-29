use super::{ADMINISTRATOR, Decision, Error, Policy, PolicyContext, Result};
use rusqlite::{Connection, OptionalExtension, TransactionBehavior};

pub struct Identities<'a> {
    db: &'a mut Connection,
}

/// Hold the policy revision, not the connection, over a multi-resource check.
pub struct Snapshot {
    admin: bool,
    policy: Option<Policy>,
}

impl Snapshot {
    pub fn decision(&self, action: &str, resource: &str) -> Decision {
        if self.admin {
            return Decision::Allowed;
        }
        self.policy
            .as_ref()
            .map_or(Decision::ImplicitDeny, |p| p.evaluate(action, resource))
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
        if name == ADMINISTRATOR {
            return Err(Error::Invalid(
                "the simulator administrator is reserved".into(),
            ));
        }
        let tx = self
            .db
            .transaction_with_behavior(TransactionBehavior::Immediate)?;
        let count: i64 =
            tx.query_row("SELECT count(*) FROM identity_policies", [], |r| r.get(0))?;
        if count >= 1000
            && !tx
                .prepare("SELECT 1 FROM identity_policies WHERE name=?")?
                .exists([name])?
        {
            return Err(Error::ServiceUnavailable);
        }
        let sql = if create {
            "INSERT INTO identity_policies(name,document) VALUES(?,?) ON CONFLICT(name) DO NOTHING"
        } else {
            "INSERT INTO identity_policies(name,document) VALUES(?,?) ON CONFLICT(name) DO UPDATE SET document=excluded.document"
        };
        if tx.execute(sql, [name, &policy.document()?])? == 0 && create {
            return Err(Error::PreconditionFailed);
        }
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
        let doc = self
            .db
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
        let admin = name == ADMINISTRATOR;
        let policy = if admin { None } else { self.policy(name)? };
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
        if name == ADMINISTRATOR {
            return Ok(Decision::Allowed);
        }
        Ok(self.policy(name)?.map_or(Decision::ImplicitDeny, |p| {
            p.evaluate_known(action, resource, values, absent)
        }))
    }
}
