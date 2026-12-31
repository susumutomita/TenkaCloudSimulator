//! Provisioned Redshift configuration over Query. No listeners or credentials.
use crate::{
    dispatch::{Context, Fields},
    project::{Hooks, View},
    raw::{Fault, Raw},
    store::Row,
    value::Failure,
};
use std::collections::BTreeSet;
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

mod cluster;
use tenka_sim_rules::aws::redshift_data as data;
pub(crate) mod serverless;
#[cfg(test)]
mod tests;

type Checked = Result<(), Failure>;
const PARAM: &str = "ParameterGroupName";
const SUBNET: &str = "ClusterSubnetGroupName";
const ID: &str = "ClusterIdentifier";

type Check = fn(&mut Fields) -> Checked;
pub(crate) const CHECKS: &[(&str, Check)] = &[
    ("redshift.CreateClusterParameterGroup.check", parameters),
    ("redshift.DescribeClusterParameterGroups.check", |v| {
        describe(v, PARAM)
    }),
    ("redshift.DeleteClusterParameterGroup.check", |v| {
        lower(v, PARAM);
        Ok(())
    }),
    ("redshift.CreateClusterSubnetGroup.check", |v| {
        subnets(v, true)
    }),
    ("redshift.DescribeClusterSubnetGroups.check", |v| {
        describe(v, SUBNET)
    }),
    ("redshift.ModifyClusterSubnetGroup.check", |v| {
        subnets(v, false)
    }),
    ("redshift.DeleteClusterSubnetGroup.check", |v| {
        lower(v, SUBNET);
        Ok(())
    }),
    ("redshift.CreateCluster.check", |v| {
        cluster::configure(v, true)
    }),
    ("redshift.DescribeClusters.check", |v| describe(v, ID)),
    ("redshift.ModifyCluster.check", |v| {
        cluster::configure(v, false)
    }),
    ("redshift.DeleteCluster.check", cluster::delete),
    ("redshift.CreateTags.check", |v| tags(v)),
    ("redshift.DescribeTags.check", |v| describe_tags(v)),
];

pub(crate) fn apply(site: &str, fields: &mut Fields) -> Checked {
    let (_, run) = CHECKS
        .iter()
        .find(|(id, _)| *id == site)
        .ok_or_else(crate::authorize::internal)?;
    run(fields)
}
fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}
fn failure(code: &str, message: &str) -> Failure {
    Failure {
        code: Some(code.into()),
        ..invalid(message)
    }
}
fn string(s: &str) -> Raw {
    Raw::String(s.into())
}
fn text(x: Option<&Raw>) -> &str {
    match x {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}
fn number(v: &Fields, k: &str) -> Option<i64> {
    match v.get(k) {
        Some(Raw::Number(n)) => n.parse().ok(),
        _ => None,
    }
}
fn lower(v: &mut Fields, k: &str) {
    if let Some(Raw::String(s)) = v.get_mut(k) {
        // Go strings.ToLower applies simple case mapping.
        *s = s
            .chars()
            .map(|c| c.to_lowercase().next().unwrap_or(c))
            .collect();
    }
}
fn describe(v: &mut Fields, key: &str) -> Checked {
    lower(v, key);
    if number(v, "MaxRecords").is_some_and(|n| !(20..=100).contains(&n)) {
        return Err(invalid("MaxRecords must be from 20 to 100."));
    }
    Ok(())
}
fn tags(v: &Fields) -> Checked {
    let Some(Raw::Array(items)) = v.get("Tags") else {
        return Ok(());
    };
    if items.len() > 50 {
        return Err(failure(
            "TagLimitExceededFault",
            "A resource holds at most 50 tags.",
        ));
    }
    for item in items {
        let Raw::Object(tag) = item else {
            return Err(crate::authorize::internal());
        };
        let key = text(tag.get("Key"));
        if key.is_empty() || key.get(..4).is_some_and(|p| p.eq_ignore_ascii_case("aws:")) {
            return Err(failure(
                "InvalidTagFault",
                "Tag keys are required and must not start with aws:.",
            ));
        }
    }
    Ok(())
}
fn describe_tags(v: &Fields) -> Checked {
    if !text(v.get("ResourceName")).starts_with("arn:") {
        return Err(invalid(
            "DescribeTags requires one ResourceName ARN in the simulator.",
        ));
    }
    for k in ["ResourceType", "MaxRecords", "Marker"] {
        if v.contains_key(k) {
            return Err(invalid(format!("{k} cannot be used with ResourceName.")));
        }
    }
    Ok(())
}
fn simple(s: &str, len: usize) -> bool {
    (1..=len).contains(&s.len()) && s.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'-')
}
fn name(s: &str, len: usize) -> bool {
    simple(s, len)
        && s.as_bytes()[0].is_ascii_alphabetic()
        && !s.ends_with('-')
        && !s.contains("--")
}
fn parameters(v: &mut Fields) -> Checked {
    if !name(text(v.get(PARAM)), 255) {
        return Err(invalid(
            "Names are 1 to 255 letters, digits or hyphens, start with a letter and contain no trailing or consecutive hyphens.",
        ));
    }
    lower(v, PARAM);
    tags(v)
}
fn network(s: &str, prefix: &str) -> bool {
    s.strip_prefix(prefix).is_some_and(|x| {
        matches!(x.len(), 8 | 17)
            && x.bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
    })
}
fn subnets(v: &mut Fields, create: bool) -> Checked {
    if create {
        let s = text(v.get(SUBNET));
        if !simple(s, 255) {
            return Err(invalid(
                "Subnet group names are 1 to 255 letters, digits or hyphens.",
            ));
        }
        if s.eq_ignore_ascii_case("default") {
            return Err(invalid("The subnet group name must not be Default."));
        }
    }
    lower(v, SUBNET);
    let mut seen = BTreeSet::new();
    let mut items = vec![];
    if let Some(Raw::Array(ids)) = v.get("SubnetIds") {
        for id in ids {
            let s = text(Some(id));
            if !network(s, "subnet-") {
                return Err(failure(
                    "InvalidSubnet",
                    "Subnet IDs look like subnet-0123456789abcdef0.",
                ));
            }
            if !seen.insert(s) {
                return Err(invalid(format!("Subnet {s} is listed twice.")));
            }
            items.push(Raw::Object(Fields::from([(
                "SubnetIdentifier".into(),
                id.clone(),
            )])));
        }
    }
    if items.is_empty() {
        return Err(invalid("Specify at least one subnet ID."));
    }
    if items.len() > 20 {
        return Err(failure(
            "ClusterSubnetQuotaExceededFault",
            "A subnet group holds at most 20 subnets.",
        ));
    }
    v.remove("SubnetIds");
    v.insert("Subnets".into(), Raw::Array(items));
    if create {
        tags(v)?;
    }
    Ok(())
}

// Only the projected status changes. The durable creation time survives restarts.
pub(crate) struct ClusterView(pub OffsetDateTime);
impl ClusterView {
    fn status(&self, doc: &mut Fields) {
        if text(doc.get("ClusterStatus")) == "creating"
            && let Ok(created) = OffsetDateTime::parse(text(doc.get("ClusterCreateTime")), &Rfc3339)
            && self.0 - created >= Duration::SECOND
        {
            doc.insert("ClusterStatus".into(), string("available"));
        }
    }
}
impl Hooks for ClusterView {
    fn decorate(
        &mut self,
        view: View,
        _: &Context<'_>,
        _: &serde_json::Value,
        _: &Row,
        _: &str,
        doc: &mut Fields,
    ) -> Checked {
        if view != View::RedshiftCluster {
            return Err(crate::authorize::internal());
        }
        self.status(doc);
        Ok(())
    }
}
