//! Public standard descriptions and local hub labels. No subscriptions are created here.
use rusqlite::OptionalExtension;
use serde_json::json;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, internal},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    store::page::{page_after, page_token},
    value::Canonical,
};

pub(super) const HOOKS: &[Attachment] = &[
    ("securityhub.DescribeStandards", Hook::Handle(read)),
    ("securityhub.ListTagsForResource", Hook::Handle(read)),
];

fn read(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let region = &q.call.region;
    let account = q.env.account;
    let hub = format!("arn:aws:securityhub:{region}:{account}:hub/default");
    let labels = q.call.name == "ListTagsForResource";
    let arn = if labels {
        attach::text(q.input, "ResourceArn")
    } else {
        &hub
    };
    q.auth.authorize(arn)?;
    let missing = || {
        attach::fault(
            "notfound",
            "ResourceNotFoundException",
            "ResourceArn does not name the enabled hub of this account and Region.",
        )
    };
    if arn != hub {
        return Err(missing().into());
    }
    let row =
        q.db.query_row(
            "SELECT tags,disabled_ms FROM aws_securityhub_hub WHERE region=?",
            [region],
            |r| Ok((r.get::<_, String>(0)?, r.get::<_, Option<i64>>(1)?)),
        )
        .optional()?;
    let enabled = if let Some((text, disabled)) = row {
        let tags =
            serde_json::from_str::<BTreeMap<String, String>>(&text).map_err(|_| internal())?;
        disabled.is_none().then_some(tags)
    } else {
        None
    };
    let Some(tags) = enabled else {
        if labels {
            return Err(missing().into());
        }
        return Err(attach::fault(
            "validation",
            "InvalidAccessException",
            format!("Account {account} is not subscribed to AWS Security Hub in {region}."),
        )
        .into());
    };
    if labels {
        return attach::reply(q, &json!({"Tags":tags}));
    }
    let items = standards(region);
    let start = match input.get("NextToken") {
        Some(Canonical::String(token)) => page_after(token, q.call.name, region, "")
            .ok_or_else(|| {
                attach::fault(
                    "validation",
                    "InvalidInputException",
                    "NextToken does not belong to this request.",
                )
            })?
            .min(items.len() as i64) as usize,
        _ => 0,
    };
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) => *n as usize,
        _ => items.len(),
    };
    let end = start.saturating_add(limit).min(items.len());
    let mut reply = json!({"Standards":&items[start..end]});
    if end < items.len() {
        reply["NextToken"] = json!(page_token(q.call.name, region, "", end as i64));
    }
    attach::reply(q, &reply)
}

// AWS CLI describe-standards example, in the order used by the Go catalog.
fn standards(region: &str) -> [serde_json::Value; 3] {
    [
        json!({
            "StandardsArn":format!("arn:aws:securityhub:{region}::standards/aws-foundational-security-best-practices/v/1.0.0"),
            "Name":"AWS Foundational Security Best Practices v1.0.0",
            "Description":"The AWS Foundational Security Best Practices standard is a set of automated security checks that detect when AWS accounts and deployed resources do not align to security best practices. The standard is defined by AWS security experts. This curated set of controls helps improve your security posture in AWS, and cover AWS's most popular and foundational services.",
            "EnabledByDefault":true
        }),
        json!({
            "StandardsArn":"arn:aws:securityhub:::ruleset/cis-aws-foundations-benchmark/v/1.2.0",
            "Name":"CIS AWS Foundations Benchmark v1.2.0",
            "Description":"The Center for Internet Security (CIS) AWS Foundations Benchmark v1.2.0 is a set of security configuration best practices for AWS. This Security Hub standard automatically checks for your compliance readiness against a subset of CIS requirements.",
            "EnabledByDefault":true
        }),
        json!({
            "StandardsArn":format!("arn:aws:securityhub:{region}::standards/pci-dss/v/3.2.1"),
            "Name":"PCI DSS v3.2.1",
            "Description":"The Payment Card Industry Data Security Standard (PCI DSS) v3.2.1 is an information security standard for entities that store, process, and/or transmit cardholder data. This Security Hub standard automatically checks for your compliance readiness against a subset of PCI DSS requirements.",
            "EnabledByDefault":false
        }),
    ]
}
