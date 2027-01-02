//! Native internet gateway control plane, corresponding to ec2_internet_gateways.go.
//! All checks and changes use the caller's transaction.
use super::{
    Failure, Result, RoutePages, input,
    store::{self, Declarations, NATIVE, Network},
    tags,
    xml::escape,
};
use rusqlite::Transaction;
use std::collections::{BTreeMap, BTreeSet};
use std::fmt::Write;
use tenka_sim_core::{
    Host, id,
    policy::{Decision, Snapshot},
};

mod attachment;
pub(super) mod cloudformation;
pub(crate) use cloudformation::{compile_network, stack_permissions};
mod inventory;
mod page;
mod query;
pub(super) use attachment::{
    pair,
    routes::{destination_allowed, route_id},
};
pub(super) use inventory::{
    LINK, graph, link as valid_link, native_routes, valid, validate_native,
};
pub(super) use query::parse;
pub(super) const KIND: &str = "AWS::EC2::InternetGateway";
const OWNER: &str = "000000000000";

#[derive(Debug)]
pub(super) enum Query {
    Create(BTreeMap<String, String>),
    Describe {
        ids: BTreeSet<String>,
        size: Option<usize>,
        token: Option<String>,
    },
    Delete(String),
    Attachment {
        gateway: String,
        vpc: String,
        attach: bool,
        dry_run: bool,
    },
}

fn internal() -> Failure {
    Failure {
        message: "Local internet gateway configuration could not be read or changed.".into(),
        ..Failure::internal()
    }
}
fn missing() -> Failure {
    Failure::invalid(
        "InvalidInternetGatewayID.NotFound",
        "No internet gateway with that ID exists in this region.",
    )
}

struct Gateway {
    managed_by: &'static str,
    id: String,
    vpc: Option<String>,
    tags: BTreeMap<String, String>,
}
impl Gateway {
    fn xml(&self, out: &mut String) {
        let _ = write!(
            out,
            "<internetGatewayId>{}</internetGatewayId><ownerId>{OWNER}</ownerId><attachmentSet>",
            self.id
        );
        if let Some(vpc) = &self.vpc {
            let _ = write!(
                out,
                "<item><vpcId>{vpc}</vpcId><state>available</state></item>"
            );
        }
        out.push_str("</attachmentSet><tagSet>");
        for (key, value) in &self.tags {
            let _ = write!(
                out,
                "<item><key>{}</key><value>{}</value></item>",
                escape(key),
                escape(value)
            );
        }
        let _ = write!(
            out,
            "</tagSet><simulatorManagedBy>{}</simulatorManagedBy>",
            self.managed_by
        );
    }
}

impl Query {
    pub(super) fn execute(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
        pages: RoutePages<'_>,
    ) -> Result<String> {
        self.run(tx, host, region, policy, pages)
            .map_err(|e| if e.status == 500 { internal() } else { e })
    }
    fn run(
        self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
        pages: RoutePages<'_>,
    ) -> Result<String> {
        let check = |action: &str, target: Option<(&str, &str)>, issued: bool| {
            let arn = target.map_or_else(
                || "*".into(),
                |(kind, id)| format!("arn:aws:ec2:{region}:{OWNER}:{kind}/{id}"),
            );
            if policy.decision(action, &arn) == Decision::Allowed {
                return Ok(());
            }
            let msg = if issued {
                "You are not authorized to create this internet gateway.".into()
            } else {
                format!("You are not authorized to perform {action} on {arn}.")
            };
            Err(Failure::denied("UnauthorizedOperation", &msg))
        };
        match self {
            Self::Create(tags) => {
                let authorize = |id: &str| -> Result<()> {
                    check(
                        "ec2:CreateInternetGateway",
                        Some(("internet-gateway", id)),
                        id != "*",
                    )?;
                    if !tags.is_empty() {
                        check("ec2:CreateTags", Some(("internet-gateway", id)), id != "*")?;
                    }
                    Ok(())
                };
                authorize("*")?;
                let id = format!(
                    "igw-{}",
                    &id::random_hex::<9>(host).map_err(|_| internal())?[..17]
                );
                authorize(&id)?;
                let gateway = inventory::create(tx, region, id, tags)?;
                let mut out = String::from("<internetGateway>");
                gateway.xml(&mut out);
                out.push_str("</internetGateway>");
                Ok(out)
            }
            Self::Attachment {
                gateway,
                vpc,
                attach,
                dry_run,
            } => {
                let action = if attach {
                    "ec2:AttachInternetGateway"
                } else {
                    "ec2:DetachInternetGateway"
                };
                check(action, Some(("internet-gateway", &gateway)), false)?;
                check(action, Some(("vpc", &vpc)), false)?;
                if dry_run {
                    return Err(Failure::invalid(
                        "DryRunOperation",
                        "The caller has both local permissions; no attachment was changed.",
                    ));
                }
                attachment::change(tx, region, &gateway, &vpc, attach)?;
                Ok("<return>true</return>".into())
            }
            Self::Delete(id) => {
                check(
                    "ec2:DeleteInternetGateway",
                    Some(("internet-gateway", &id)),
                    false,
                )?;
                inventory::delete(tx, region, &id)?;
                Ok("<return>true</return>".into())
            }
            Self::Describe { ids, size, token } => {
                check("ec2:DescribeInternetGateways", None, false)?;
                if (size.is_some() || token.is_some()) && pages.actor.iter().any(|s| s.is_empty()) {
                    return Err(Failure::denied(
                        "UnauthorizedOperation",
                        "A verified local actor is required for an internet gateway page.",
                    ));
                }
                let mut all = inventory::read(tx, region)?;
                if !ids.is_empty() {
                    all.retain(|r| ids.contains(&r.id));
                    if all.len() != ids.len() {
                        return Err(missing());
                    }
                }
                let (rows, next) = page::select(&all, size, token.as_deref(), host, region, pages)?;
                let mut out = String::from("<internetGatewaySet>");
                for row in rows {
                    out.push_str("<item>");
                    row.xml(&mut out);
                    out.push_str("</item>");
                }
                out.push_str("</internetGatewaySet>");
                if let Some(next) = next {
                    let _ = write!(out, "<nextToken>{next}</nextToken>");
                }
                Ok(out)
            }
        }
    }
}
