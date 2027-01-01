//! Tenka does some work in the name of a role of the emulator, which never sees the
//! request. IAM's policy simulation then decides whether the role may do it. The
//! simulation knows nothing about the request but what the caller states. It takes
//! any other condition key for one that the request does not have, so most statements
//! with that key do not apply, even if they deny the action. That is right only for
//! a key that the request really does not have.
use super::{
    context::{self, Entries, absent, caller_context},
    policy::applicable_statements,
    read::{self, RoleRefusal, ask, full, iam, list, repeated},
};
use crate::{
    clock::{self, Ctx},
    emulator::Emulator,
    ports::{Policies, Principal, Undetermined},
};
use anyhow::{Context, Result, bail};
use std::{collections::BTreeMap, sync::Arc};

/// A batch that keeps one answer of the emulator small.
pub const SIMULATED_RESOURCES: usize = 50;

pub struct RolePolicies(pub Arc<Emulator>);

impl RolePolicies {
    /// The condition keys of a direct HTTPS request.
    fn request_context(
        &self,
        ctx: &Ctx,
        region: &str,
        principal: &Principal,
        action: &str,
        resources: &[String],
    ) -> Result<Entries> {
        let (emulator, arn) = (&*self.0, &principal.arn);
        let role = read::role(emulator, ctx, region, principal)?;
        // The conditions of the statements that cannot apply have no part in the
        // decision.
        let keys = || {
            let all = read::policies(emulator, ctx, region, role.name(), &role.boundaries)?;
            let documents = all
                .iter()
                .filter_map(|policy| {
                    applicable_statements(&policy.document, action, resources).transpose()
                })
                .collect::<Result<Vec<_>>>()?;
            read::condition_keys(emulator, ctx, region, &documents)
        };
        let keys = keys().with_context(|| format!("cannot read the condition keys of {arn}"))?;
        let mut entries = caller_context(region, principal, &role, clock::now());
        if action.starts_with("s3:") {
            let account = entries["aws:resourceaccount"].clone();
            entries.insert("s3:resourceaccount".into(), account);
        }
        for key in keys {
            let lower = key.to_lowercase();
            // A policy variable can state a default after its key.
            let known = lower.split(',').next().unwrap_or_default();
            if !entries.contains_key(known) && !absent(known, action) {
                return Err(RoleRefusal {
                    reason: format!("the policies of {arn} depend on {key}, which {Undetermined}"),
                    cause: Some(Undetermined),
                }
                .into());
            }
        }
        Ok(entries)
    }
}

impl Policies for RolePolicies {
    fn refusal(
        &self,
        ctx: &Ctx,
        region: &str,
        principal: &Principal,
        action: &str,
        resources: &[String],
    ) -> Result<Option<String>> {
        if resources.is_empty() {
            return Ok(None); // Without a request, no condition matters.
        }
        let arn = &principal.arn;
        let entries = self.request_context(ctx, region, principal, action, resources)?;
        for batch in resources.chunks(SIMULATED_RESOURCES) {
            let mut form = ask(
                "SimulatePrincipalPolicy",
                &[("PolicySourceArn", arn), ("ActionNames.member.1", action)],
            );
            for (i, resource) in batch.iter().enumerate() {
                form.set(format!("ResourceArns.member.{}", i + 1), resource);
            }
            context::state(&mut form, &entries);
            let decisions: BTreeMap<String, String> = iam(&self.0, ctx, region, &form, |root| {
                let results = list(root, "SimulatePrincipalPolicyResult>EvaluationResults")?;
                let mut decisions = BTreeMap::new();
                for result in results {
                    repeated(result, "EvalActionName", &form, "ActionNames.member.1")?;
                    for resource in list(result, "ResourceSpecificResults")? {
                        decisions.insert(
                            full(resource, "EvalResourceName")?,
                            full(resource, "EvalResourceDecision")?,
                        );
                    }
                }
                Some(decisions)
            })
            .with_context(|| format!("cannot check the permissions of {arn}"))?;
            for resource in batch {
                match decisions.get(resource).map(String::as_str) {
                    Some("allowed") => {}
                    Some(_) => return Ok(Some(resource.clone())),
                    None => {
                        bail!("the AWS Emulator did not decide whether {arn} may use {resource}")
                    }
                }
            }
        }
        // The simulation finds a role by its name, so it can have used a new one.
        read::role(&self.0, ctx, region, principal)?;
        Ok(None)
    }

    fn principal(&self, ctx: &Ctx, region: &str, arn: &str, session: &str) -> Result<Principal> {
        let asked = Principal {
            arn: arn.into(),
            session: session.into(),
            ..Principal::default()
        };
        let role = read::role(&self.0, ctx, region, &asked)?;
        Ok(Principal {
            id: role.id,
            ..asked
        })
    }
}
