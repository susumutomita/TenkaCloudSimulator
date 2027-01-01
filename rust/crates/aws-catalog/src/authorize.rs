//! Per-request catalog IAM checks. Callers resolve rows and execute service
//! preflight before invoking the corresponding checks, in Go request order.
use crate::{
    attach::Hook,
    dispatch::{Context, Fields},
    raw::{Fault, Raw},
    references::ref_values,
    store::Row,
    value::Failure,
};
use std::collections::BTreeMap;

mod compound;
mod roles;
#[cfg(all(test, feature = "all-services"))]
mod tests;

/// A policy backend returns the IAM decision verbatim. A backend failure
/// differs from a deny and must not manufacture a decision header.
pub trait Policy {
    fn decide(&mut self, principal: &str, action: &str, resource: &str) -> Result<String, Failure>;
    fn tagged(
        &mut self,
        principal: &str,
        action: &str,
        resource: &str,
        _tags: &BTreeMap<String, String>,
    ) -> Result<String, Failure> {
        self.decide(principal, action, resource)
    }
    /// Evaluate different action/resource pairs on a single policy revision.
    /// Independent calls to decide cannot provide this guarantee.
    fn snapshot_actions(
        &mut self,
        _principal: &str,
        _checks: &[(&str, &str)],
    ) -> Result<Vec<String>, Failure> {
        Err(internal())
    }
    /// All resources must be evaluated against the same policy snapshot.
    /// An implementation without that guarantee cannot perform this check.
    fn snapshot(
        &mut self,
        _principal: &str,
        _action: &str,
        _resources: &[&str],
    ) -> Result<Vec<String>, Failure> {
        Err(internal())
    }
}

pub struct Checks<'a> {
    call: &'a Context<'a>,
    input: &'a Fields,
    account: &'a str,
    policy: &'a mut dyn Policy,
    /// Last checked decision for X-Simulator-IAM-Decision, including denies.
    pub decision: Option<String>,
    /// Results of advisory NotePassRoles only.
    pub passed: BTreeMap<String, bool>,
}

pub fn internal() -> Failure {
    Fault {
        kind: "internal".into(),
        message: "Simulator catalog state operation failed.".into(),
    }
    .into()
}

impl<'a> Checks<'a> {
    pub fn new(
        call: &'a Context<'a>,
        input: &'a Fields,
        account: &'a str,
        policy: &'a mut dyn Policy,
    ) -> Self {
        Self {
            call,
            input,
            account,
            policy,
            decision: None,
            passed: BTreeMap::new(),
        }
    }
    fn unsupported(&self) -> Failure {
        Fault {
            kind: "unimplemented".into(),
            message: format!(
                "The simulator does not implement {} {}.",
                self.call.service.definition().title,
                self.call.name
            ),
        }
        .into()
    }
    fn model(&self) -> &'a str {
        &self.call.service.definition().model
    }
    fn action_name(&self) -> &'a str {
        self.call.spec["Action"]
            .as_str()
            .filter(|s| !s.is_empty())
            .unwrap_or(self.call.name)
    }
    pub(crate) fn operation(&self) -> String {
        format!(
            "{}:{}",
            self.call.service.definition().iam_prefix,
            self.action_name()
        )
    }

    pub fn input(&self) -> &Fields {
        self.input
    }

    pub fn region(&self) -> &str {
        &self.call.region
    }

    pub fn account(&self) -> &str {
        self.account
    }

    /// The decision alone, for a workflow that records a denial as its result.
    pub fn decide(&mut self, action: &str, resource: &str) -> Result<String, Failure> {
        self.policy.decide(self.call.principal, action, resource)
    }

    pub fn action(&mut self, action: &str, resource: &str) -> Result<(), Failure> {
        let decision = self.policy.decide(self.call.principal, action, resource)?;
        self.check(decision)
    }
    /// What the policy of the caller says about another service. It neither
    /// refuses the request nor becomes its reported decision.
    pub fn evaluate(&mut self, action: &str, resource: &str) -> Result<String, Failure> {
        self.policy.decide(self.call.principal, action, resource)
    }
    pub fn tagged(
        &mut self,
        action: &str,
        resource: &str,
        tags: &BTreeMap<String, String>,
    ) -> Result<(), Failure> {
        let decision = self
            .policy
            .tagged(self.call.principal, action, resource, tags)?;
        self.check(decision)
    }
    fn check(&mut self, decision: String) -> Result<(), Failure> {
        let allowed = decision == "allowed";
        self.decision = Some(decision.clone());
        if allowed {
            Ok(())
        } else {
            Err(Fault {
                kind: "denied".into(),
                message: format!("IAM evaluation: {decision}"),
            }
            .into())
        }
    }

    pub fn target(
        &mut self,
        resource: &str,
        parent: Option<&Row>,
        ancestor: Option<&Row>,
    ) -> Result<(), Failure> {
        if self.model() == "pcs"
            && let Some(result) = self.pcs(resource, parent)
        {
            return result;
        }
        let selected = if self.call.spec["AuthorizeParent"] == true {
            parent
                .map(|row| row.arn.as_str())
                .filter(|arn| !arn.is_empty())
                .ok_or_else(internal)?
        } else {
            resource
        };
        if self.call.spec["AuthorizeChain"] == true {
            self.chain(selected, parent, ancestor)
        } else {
            self.authorize(selected)
        }
    }

    pub fn chain(
        &mut self,
        resource: &str,
        parent: Option<&Row>,
        ancestor: Option<&Row>,
    ) -> Result<(), Failure> {
        let targets = [
            ancestor.map(|r| r.arn.as_str()).unwrap_or_default(),
            parent.map(|r| r.arn.as_str()).unwrap_or_default(),
            resource,
        ];
        for (i, arn) in targets.iter().enumerate() {
            if !arn.is_empty() && !targets[..i].contains(arn) {
                self.authorize(arn)?;
            }
        }
        Ok(())
    }

    pub fn authorize(&mut self, resource: &str) -> Result<(), Failure> {
        let op = (self.model(), self.call.name);
        if op.0 == "account" && self.call.spec["Resource"] == "alternateContact" {
            return self.alternate_contact(resource);
        }
        let resource = match op {
            ("resource-groups", "CreateGroup" | "ListGroups")
            | ("wellarchitected", "CreateWorkload")
            | ("entityresolution", "CreateSchemaMapping" | "CreateMatchingWorkflow") => "*",
            _ => resource,
        };
        let template = matches!(
            op,
            (
                "fis",
                "CreateExperimentTemplate" | "UpdateExperimentTemplate"
            )
        );
        if template {
            self.fis_actions()?;
        }
        if matches!(op, ("rtbfabric", "CreateLink" | "ListLinks"))
            && crate::table::rtb::handles(self.call.service, self.call.spec)
        {
            return self.action(&self.operation(), "*");
        }
        match self.call.service.attached(self.call.spec, "AuthorizeEach") {
            Some(Hook::Targets(targets)) => {
                for target in targets(self) {
                    self.action(&self.operation(), &target)?;
                }
                return Ok(());
            }
            _ => {
                if let Some(Hook::Target(target)) = self
                    .call
                    .service
                    .attached(self.call.spec, "AuthorizeResource")
                {
                    let target = target(self, resource);
                    return self.action(&self.operation(), &target);
                }
            }
        }
        // Operation-specific target resolvers must run before checking the action.
        // Never substitute the storage identity for the missing callback.
        if self.call.spec.get("AuthorizeEach").is_some()
            || self.call.spec.get("AuthorizeResource").is_some()
        {
            return Err(self.unsupported());
        }
        if op.0 == "lexv2-models" {
            return self.lex(resource);
        }
        self.action(&self.operation(), resource)?;
        let role = self.text("roleArn").unwrap_or_default();
        if matches!(
            op,
            (
                "entityresolution",
                "CreateMatchingWorkflow" | "UpdateMatchingWorkflow"
            )
        ) || (template && !role.is_empty())
        {
            self.action("iam:PassRole", role)?;
        }
        Ok(())
    }
}
