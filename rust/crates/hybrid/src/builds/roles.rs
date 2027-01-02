//! The service roles that the emulator keeps. Every look reads them again, so a
//! change counts from the next step of a build.
use super::{
    Delegated,
    documents::{Statements, allows, plain},
};
use crate::{
    clock::Ctx,
    form::Form,
    stacks::{at, iam_form, text_at, xml},
};
use roxmltree::Node;
use rusqlite::Transaction;
use std::time::Duration;
use tenka_sim_aws_catalog::{attach::Allows, value::Failure};
use tenka_sim_catalog_compute::codebuild::ports::{Caller, Roles};
use tenka_sim_core::policy::Policy;

const PREFIX: &str = "arn:aws:iam::000000000000:role/";
const POLICY: &str = "arn:aws:iam::000000000000:policy/";
const SERVICE: &str = "codebuild.amazonaws.com";
const WAIT: Duration = Duration::from_secs(2);
/// The policies of one kind that a role can have.
const MOST: usize = 20;

fn valid_name(name: &str) -> bool {
    (1..=64).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

/// A Boolean of an answer, if it has this one.
fn flag(node: Node<'_, '_>, path: &str) -> Option<bool> {
    match text_at(node, path).trim() {
        "true" | "TRUE" | "True" | "1" | "t" | "T" => Some(true),
        "false" | "FALSE" | "False" | "0" | "f" | "F" => Some(false),
        _ => None,
    }
}

/// A usable role. Without a policy it may do nothing.
pub struct Role(pub Option<Policy>);

impl Role {
    pub fn allows(&self, action: &str, resource: &str) -> bool {
        self.0
            .as_ref()
            .is_some_and(|policy| allows(policy, action, resource))
    }
}

/// The questions about one role within one time limit.
struct Questions<'a> {
    from: &'a Delegated,
    ctx: Ctx,
    region: &'a str,
}

impl Questions<'_> {
    fn ask<T>(
        &self,
        action: &str,
        fields: &[(&str, &str)],
        read: impl FnOnce(Node<'_, '_>) -> Option<T>,
    ) -> Option<T> {
        let mut form: Form = iam_form(action);
        for (name, value) in fields {
            form.set(*name, *value);
        }
        let data = self.from.iam(&self.ctx, self.region, &form)?;
        xml(&data, read).ok()?
    }

    /// The names at `path` of a list that fits in one page.
    fn names(&self, action: &str, role: &str, path: &str) -> Option<Vec<String>> {
        self.ask(action, &[("RoleName", role)], |root| {
            let result = at(root, &format!("{action}Result")).pop()?;
            let (list, field) = path.split_once('|').unwrap_or((path, ""));
            let names: Vec<_> = at(result, list)
                .into_iter()
                .map(|member| match field {
                    "" => member.text().unwrap_or_default().to_owned(),
                    field => text_at(member, field),
                })
                .collect();
            (flag(result, "IsTruncated") == Some(false) && names.len() <= MOST).then_some(names)
        })
    }

    fn managed(&self, statements: &mut Statements, arn: &str) -> Option<()> {
        if !arn.starts_with(POLICY) || arn.len() > 2048 {
            return None;
        }
        let version = self.ask("GetPolicy", &[("PolicyArn", arn)], |root| {
            let policy = at(root, "GetPolicyResult>Policy").pop()?;
            let version = text_at(policy, "DefaultVersionId");
            (text_at(policy, "Arn") == arn && !version.is_empty()).then_some(version)
        })?;
        let fields = [("PolicyArn", arn), ("VersionId", version.as_str())];
        let document = self.ask("GetPolicyVersion", &fields, |root| {
            let found = at(root, "GetPolicyVersionResult>PolicyVersion").pop()?;
            (flag(found, "IsDefaultVersion") == Some(true)
                && text_at(found, "VersionId") == version)
                .then(|| text_at(found, "Document"))
        })?;
        statements.add(&document).then_some(())
    }

    /// None if the role does not exist, does not trust CodeBuild, or has a policy that
    /// this simulator cannot evaluate as a whole.
    fn role(&self, name: &str) -> Option<Role> {
        let trust = self.ask("GetRole", &[("RoleName", name)], |root| {
            let role = at(root, "GetRoleResult>Role").pop()?;
            (text_at(role, "Arn").strip_prefix(PREFIX) == Some(name)
                && at(role, "PermissionsBoundary").is_empty())
            .then(|| text_at(role, "AssumeRolePolicyDocument"))
        })?;
        if !(self.from.natives.trusts)(&plain(&trust)?, SERVICE) {
            return None;
        }
        let inline = self.names("ListRolePolicies", name, "PolicyNames>member")?;
        let attached = self.names(
            "ListAttachedRolePolicies",
            name,
            "AttachedPolicies>member|PolicyArn",
        )?;
        let mut statements = Statements::default();
        for policy in &inline {
            if policy.is_empty() {
                return None;
            }
            let fields = [("RoleName", name), ("PolicyName", policy.as_str())];
            let document = self.ask("GetRolePolicy", &fields, |root| {
                let found = at(root, "GetRolePolicyResult").pop()?;
                (text_at(found, "RoleName") == name && text_at(found, "PolicyName") == *policy)
                    .then(|| text_at(found, "PolicyDocument"))
            })?;
            if !statements.add(&document) {
                return None;
            }
        }
        for arn in &attached {
            self.managed(&mut statements, arn)?;
        }
        Some(Role(statements.policy()))
    }
}

impl Delegated {
    /// The role with this ARN, for a request that the operator signed.
    pub fn role(&self, region: &str, role: &str) -> Option<Role> {
        let name = role.strip_prefix(PREFIX).unwrap_or(role);
        let questions = Questions {
            from: self,
            ctx: self.ctx(WAIT),
            region,
        };
        valid_name(name).then(|| questions.role(name))?
    }
}

impl Roles for Delegated {
    fn policy(
        &self,
        caller: Caller<'_>,
        _: &Transaction<'_>,
        role: &str,
    ) -> Result<Option<Allows>, Failure> {
        if !(self.natives.operator)(caller.extensions, caller.region) {
            return Ok(None);
        }
        let role = self.role(caller.region, role);
        Ok(role.map(|role| -> Allows {
            Box::new(move |action, resource| role.allows(action, resource))
        }))
    }
}
