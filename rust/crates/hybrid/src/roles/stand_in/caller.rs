//! What a session of a role may do, as its policies say it.
use crate::{
    clock::Ctx,
    emulator::Emulator,
    grants::Grant,
    ports::Principal,
    roles::{
        calls::{session_arn, session_parts},
        conditions::statement::Statement,
        context::{PRINCIPAL_TAG, account},
        read::{self, Policy, Role},
    },
    say,
};
use anyhow::Result;

pub struct Caller {
    pub principal: Principal,
    pub role: Role,
    pub policies: Vec<Policy>,
    /// Without what a permissions boundary allows, because that is no permission.
    pub statements: Vec<Statement>,
}

impl Caller {
    pub fn account(&self) -> &str {
        account(&self.principal.arn)
    }

    /// The ARN of this session as one of the role with a name.
    pub fn session_of(&self, role: &str) -> String {
        session_arn(self.account(), role, &self.principal.session)
    }

    /// Nothing if no other role can stand in for this one.
    pub fn read(
        emulator: &Emulator,
        ctx: &Ctx,
        region: &str,
        grant: &Grant,
        forwarded: bool,
    ) -> Result<Option<Self>> {
        let Some((id, session)) = session_parts(&grant.session) else {
            return Ok(None);
        };
        let arn = emulator.role_with_id(ctx, region, id)?;
        let principal = Principal {
            arn: arn.clone(),
            id: id.into(),
            session: session.into(),
            forwarded,
            ..Principal::default()
        };
        let role = read::role(emulator, ctx, region, &principal)?;
        let policies = read::policies(emulator, ctx, region, role.name(), &role.boundaries)?;
        let mut statements = Vec::new();
        for policy in &policies {
            for statement in Statement::read(&policy.document)? {
                if let Some(key) = statement.keys.iter().find(|key| names_caller(key)) {
                    // The emulator would compare the value of the other role.
                    say(format_args!(
                        "a policy of {arn} has a condition on {key}, which another role cannot have. The AWS Emulator evaluates the conditions of this role alone"
                    ));
                    return Ok(None);
                }
                if !policy.limits || !statement.allow {
                    statements.push(statement);
                }
            }
        }
        Ok(Some(Self {
            principal,
            role,
            policies,
            statements,
        }))
    }
}

/// A condition key that differs between two roles with the same policies and tags, or
/// between a request and the one that Tenka sends instead. Only AWS can set a tag that
/// starts with aws:.
fn names_caller(key: &str) -> bool {
    key.strip_prefix(PRINCIPAL_TAG)
        .is_some_and(|tag| tag.starts_with("aws:"))
        || [
            "aws:principalarn",
            "aws:userid",
            "aws:sourceidentity",
            "aws:tokenissuetime",
            "sts:rolesessionname",
            "cloudformation:changesetname",
            "cloudformation:templateurl",
        ]
        .contains(&key)
}
