//! EC2 native security groups are detached configuration. No default group
//! or default egress rule is synthesized. The caller holds one transaction
//! through policy evaluation, group and name writes, and rule readback.
mod catalog;
mod discovery;
mod query;
pub(super) mod rules;
mod storage;
#[cfg(test)]
mod tests;
use super::{
    Failure, Result,
    store::{self, NATIVE, Network, VPC},
    xml::escape,
};
pub(super) use query::parse;
use rusqlite::{OptionalExtension, Transaction, params};
use std::{collections::BTreeMap, fmt::Write};
use tenka_sim_core::{
    Host, id,
    policy::{Decision, Snapshot},
};
const KIND: &str = "AWS::EC2::SecurityGroup";
const OWNER: &str = "000000000000";
const LIMIT: usize = 1000;
type Tags = BTreeMap<String, String>;
fn require(ok: bool) -> Result<()> {
    if ok { Ok(()) } else { Err(Failure::internal()) }
}
#[derive(Debug)]
pub(super) enum Query {
    Create {
        name: String,
        description: String,
        vpc: String,
        tags: Tags,
    },
    Delete(String),
    Describe {
        ids: Vec<String>,
        vpcs: Vec<String>,
    },
}
fn tags(out: &mut String, tags: Option<&Tags>) {
    out.push_str("<tagSet>");
    for (k, v) in tags.into_iter().flatten() {
        let _ = write!(
            out,
            "<item><key>{}</key><value>{}</value></item>",
            escape(k),
            escape(v)
        );
    }
    out.push_str("</tagSet>");
}

impl Query {
    pub(super) fn execute(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
    ) -> Result<String> {
        let describe = matches!(self, Self::Describe { .. });
        self.run(tx, host, region, policy).map_err(|mut f| {
            if f.status == 500 {
                f.message = if describe {
                    "Local discovery state is inconsistent or exceeds the 1000-resource bound."
                } else {
                    "Local security group configuration could not be read or changed."
                }
                .into();
            }
            f
        })
    }

    fn run(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
    ) -> Result<String> {
        let arn = |id: &str| format!("arn:aws:ec2:{region}:{OWNER}:security-group/{id}");
        let check = |action: &str, resource: &str, assigned: bool| {
            if policy.decision(action, resource) == Decision::Allowed {
                return Ok(());
            }
            let msg = if assigned {
                "You are not authorized to create this security group.".into()
            } else {
                format!("You are not authorized to perform {action} on {resource}.")
            };
            Err(Failure::denied("UnauthorizedOperation", &msg))
        };
        match self {
            Self::Create {
                name,
                description,
                vpc,
                tags: initial,
            } => {
                let create = "ec2:CreateSecurityGroup";
                check(
                    create,
                    &format!("arn:aws:ec2:{region}:{OWNER}:vpc/{vpc}"),
                    false,
                )?;
                let authorize = |id: &str| -> Result<()> {
                    check(create, &arn(id), id != "*")?;
                    if !initial.is_empty() {
                        check("ec2:CreateTags", &arn(id), id != "*")?;
                    }
                    Ok(())
                };
                authorize("*")?;
                let id = format!(
                    "sg-{}",
                    &id::random_hex::<9>(host).map_err(|_| Failure::internal())?[..17]
                );
                authorize(&id)?;
                let g = Network::security(id, region.to_owned(), vpc, description, initial);
                storage::create(tx, &g, &name)?;
                let mut out = format!(
                    "<groupId>{}</groupId><securityGroupArn>{}</securityGroupArn><return>true</return>",
                    g.id,
                    arn(&g.id)
                );
                tags(&mut out, g.tags.as_ref());
                Ok(out)
            }
            Self::Delete(id) => {
                check("ec2:DeleteSecurityGroup", &arn(&id), false)?;
                storage::delete(tx, region, &id)?;
                Ok(format!(
                    "<groupId>{id}</groupId><return>true</return><tagSet></tagSet>"
                ))
            }
            Self::Describe { ids, vpcs } => {
                check("ec2:DescribeSecurityGroups", "*", false)?;
                discovery::describe(tx, region, &ids, &vpcs)
            }
        }
    }
}

pub(super) fn read(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Network> {
    Ok(storage::load(tx, region, id)?.network)
}
