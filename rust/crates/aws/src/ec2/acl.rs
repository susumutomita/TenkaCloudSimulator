//! Regional network ACL metadata. Rules describe saved configuration only.
//! The network row, association generation and receipts share the caller's transaction.
use super::{
    Failure, Result,
    store::{self, Declarations, NATIVE, Network, VPC, ownership::default_acl},
    subnet, tags,
    xml::escape,
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use std::{
    collections::{BTreeMap, BTreeSet},
    fmt::Write,
};
use tenka_sim_core::{
    Host,
    policy::{Decision, Snapshot},
};
mod association;
mod entry;
mod input;
mod lifecycle;
#[cfg(test)]
mod tests;
mod view;
use entry::Entry;
pub(super) use entry::{Rules, valid_rules};
pub(super) use input::parse;
pub(super) use lifecycle::{read, tag_target};
const KIND: &str = "AWS::EC2::NetworkAcl";
const CREATE: &str = "CreateNetworkAcl";
const DELETE: &str = "DeleteNetworkAcl";
const LIST: &str = "DescribeNetworkAcls";
const ADD: &str = "CreateNetworkAclEntry";
const CHANGE: &str = "ReplaceNetworkAclEntry";
const REMOVE: &str = "DeleteNetworkAclEntry";
const LINK: &str = "ReplaceNetworkAclAssociation";
type Fields = BTreeMap<String, Vec<String>>;
fn require(ok: bool) -> Result<()> {
    if ok { Ok(()) } else { Err(Failure::internal()) }
}
fn bad(msg: &str) -> Failure {
    Failure::invalid("InvalidParameterValue", msg)
}
fn unsupported(msg: &str) -> Failure {
    Failure::invalid("UnsupportedOperation", msg)
}
fn missing(msg: &str) -> Failure {
    Failure::invalid("MissingParameter", msg)
}
fn valid(id: &str, prefix: &str) -> bool {
    id.strip_prefix(prefix).is_some_and(|s| {
        (if prefix == "vpc-" {
            (8..=17).contains(&s.len())
        } else {
            matches!(s.len(), 8 | 17)
        }) && s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
    })
}
#[derive(Debug, Default)]
pub(super) struct Query {
    action: String,
    vpc: String,
    id: String,
    token: String,
    tags: BTreeMap<String, String>,
    ids: BTreeSet<String>,
    vpcs: BTreeSet<String>,
    subnet: String,
    association: String,
    entry: Entry,
}
struct Access<'a> {
    region: &'a str,
    policy: &'a Snapshot,
    admin: bool,
}
impl Access<'_> {
    fn grant(&self, action: &str, kind: &str, id: &str, allocated: bool) -> Result<()> {
        let arn = if kind.is_empty() {
            "*".into()
        } else {
            format!("arn:aws:ec2:{}:000000000000:{kind}/{id}", self.region)
        };
        let permission = format!("ec2:{action}");
        if self.policy.decision(&permission, &arn) == Decision::Allowed {
            return Ok(());
        }
        if action == LINK {
            return Err(association::denied());
        }
        let msg = if allocated {
            "You are not authorized to create this network ACL.".to_owned()
        } else {
            format!("You are not authorized to perform {permission} on {arn}.")
        };
        Err(Failure::denied("UnauthorizedOperation", &msg))
    }
    fn create(&self, id: &str, tagged: bool) -> Result<()> {
        self.grant(CREATE, "network-acl", id, id != "*")?;
        if tagged {
            self.grant("CreateTags", "network-acl", id, id != "*")?;
        }
        Ok(())
    }
}
impl Query {
    pub(super) fn apply(
        &self,
        tx: &Transaction<'_>,
        host: &dyn Host,
        region: &str,
        policy: &Snapshot,
        admin: bool,
    ) -> Result<String> {
        let auth = Access {
            region,
            policy,
            admin,
        };
        self.execute(tx, host, &auth).map_err(|mut e| {
            if e.status == 500 {
                e.message = if self.action == LINK {
                    "Local network ACL association could not be read or changed."
                } else {
                    "Local network ACL configuration could not be read or changed."
                }
                .into();
            }
            e
        })
    }
    fn execute(&self, tx: &Transaction<'_>, host: &dyn Host, auth: &Access<'_>) -> Result<String> {
        match self.action.as_str() {
            LINK => association::replace(tx, self, auth),
            LIST => {
                auth.grant(LIST, "", "", false)?;
                view::describe(tx, auth.region, self)
            }
            CREATE => {
                auth.grant(CREATE, "vpc", &self.vpc, false)?;
                auth.create("*", !self.tags.is_empty())?;
                let record = lifecycle::create(tx, host, self, auth)?;
                let mut xml = format!("<networkAcl>{record}</networkAcl>");
                if !self.token.is_empty() {
                    let _ = write!(xml, "<clientToken>{}</clientToken>", escape(&self.token));
                }
                Ok(xml)
            }
            _ => {
                auth.grant(&self.action, "network-acl", &self.id, false)?;
                lifecycle::change(tx, auth.region, self)?;
                Ok("<return>true</return>".into())
            }
        }
    }
}
