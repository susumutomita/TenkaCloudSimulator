//! Config rule definitions. The caller validates the official input shape,
//! supplies the trusted partition, and rolls back the transaction on error.
use super::super::{capture, queries::Page};
use super::{Context, Fault, RequiredTags, Result, Rule, Tags, evaluate, go_json, rules};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeSet;

// Scope validation accepts all Go REQUIRED_TAGS types, even when the
// recorder has no local resources for a given type.
const TYPES: [&str; 30] = [
    "AWS::ACM::Certificate",
    "AWS::AutoScaling::AutoScalingGroup",
    "AWS::CloudFormation::Stack",
    "AWS::CodeBuild::Project",
    "AWS::DynamoDB::Table",
    "AWS::EC2::CustomerGateway",
    "AWS::EC2::Instance",
    "AWS::EC2::InternetGateway",
    "AWS::EC2::NetworkAcl",
    "AWS::EC2::NetworkInterface",
    "AWS::EC2::RouteTable",
    "AWS::EC2::SecurityGroup",
    "AWS::EC2::Subnet",
    "AWS::EC2::Volume",
    "AWS::EC2::VPC",
    "AWS::EC2::VPNConnection",
    "AWS::EC2::VPNGateway",
    "AWS::ElasticLoadBalancing::LoadBalancer",
    "AWS::ElasticLoadBalancingV2::LoadBalancer",
    "AWS::RDS::DBInstance",
    "AWS::RDS::DBSecurityGroup",
    "AWS::RDS::DBSnapshot",
    "AWS::RDS::DBSubnetGroup",
    "AWS::RDS::EventSubscription",
    "AWS::Redshift::Cluster",
    "AWS::Redshift::ClusterParameterGroup",
    "AWS::Redshift::ClusterSecurityGroup",
    "AWS::Redshift::ClusterSnapshot",
    "AWS::Redshift::ClusterSubnetGroup",
    "AWS::S3::Bucket",
];
fn document(v: &Value) -> Result<Value> {
    let source = &v["Source"];
    if source["Owner"] != "AWS"
        || source["SourceIdentifier"] != "REQUIRED_TAGS"
        || source
            .get("SourceDetails")
            .is_some_and(|a| a.as_array().is_none_or(|a| !a.is_empty()))
        || source.get("CustomPolicyDetails").is_some()
        || v.get("MaximumExecutionFrequency").is_some()
        || v.get("CreatedBy").is_some()
    {
        return Err(Fault::Unsupported);
    }
    if v.get("ConfigRuleState").is_some_and(|s| s != "ACTIVE") {
        return Err(Fault::Invalid);
    }
    if let Some(modes) = v.get("EvaluationModes") {
        let list = modes.as_array().ok_or(Fault::Invalid)?;
        if list.iter().any(|m| m["Mode"] != "DETECTIVE") {
            return Err(Fault::Unsupported);
        }
        if list.len() != 1 {
            return Err(Fault::Invalid);
        }
    }
    let mut doc = json!({"Source":{"Owner":"AWS","SourceIdentifier":"REQUIRED_TAGS"},
        "InputParameters":v["InputParameters"],"ConfigRuleState":"ACTIVE",
        "EvaluationModes":[{"Mode":"DETECTIVE"}]});
    if let Some(desc) = v.get("Description") {
        doc["Description"] = desc.clone()
    }
    if let Some(scope) = v.get("Scope") {
        let fields = scope.as_object().ok_or(Fault::Invalid)?;
        let mut seen = BTreeSet::new();
        if let Some(types) = scope.get("ComplianceResourceTypes") {
            for ty in types.as_array().ok_or(Fault::Invalid)? {
                let ty = ty.as_str().ok_or(Fault::Invalid)?;
                if !TYPES.contains(&ty) || !seen.insert(ty) {
                    return Err(Fault::Invalid);
                }
            }
        }
        if fields.contains_key("ComplianceResourceId") && seen.len() != 1 {
            return Err(Fault::Invalid);
        }
        if fields.contains_key("TagKey") && !seen.is_empty() {
            return Err(Fault::Unsupported);
        }
        if !fields.is_empty() {
            doc["Scope"] = scope.clone()
        }
    }
    RequiredTags::parse(&doc.to_string()).map_err(|_| Fault::Invalid)?;
    Ok(doc)
}
pub(in super::super) fn tags(input: &Value) -> Result<Tags> {
    let mut tags = Tags::new();
    if let Some(values) = input.get("Tags") {
        for tag in values.as_array().ok_or(Fault::Invalid)? {
            let key = tag["Key"].as_str().ok_or(Fault::Invalid)?;
            let val = tag
                .get("Value")
                .map_or(Ok(""), |v| v.as_str().ok_or(Fault::Invalid))?;
            tags.insert(key.to_owned(), val.to_owned());
        }
    }
    Ok(tags)
}
fn identify<'a>(all: &'a [Rule], v: &Value) -> Result<Option<&'a Rule>> {
    let mut existing: Option<&Rule> = None;
    let mut named = false;
    for field in ["ConfigRuleName", "ConfigRuleArn", "ConfigRuleId"] {
        let Some(value) = v.get(field) else { continue };
        let value = value
            .as_str()
            .filter(|s| !s.is_empty())
            .ok_or(Fault::Invalid)?;
        if field == "ConfigRuleName" {
            named = true;
            existing = all.iter().find(|r| r.name == value);
            continue;
        }
        let found = all
            .iter()
            .find(|r| {
                if field == "ConfigRuleArn" {
                    r.arn == value
                } else {
                    r.id == value
                }
            })
            .ok_or(Fault::Invalid)?;
        if (named && existing.is_none()) || existing.is_some_and(|r| r.arn != found.arn) {
            return Err(Fault::Invalid);
        }
        existing = Some(found);
    }
    if !named && existing.is_none() {
        return Err(Fault::Invalid);
    }
    Ok(existing)
}

pub(in super::super) fn one(n: usize) -> Result<()> {
    if n != 1 {
        return Err(Fault::Storage);
    }
    Ok(())
}
pub(in super::super) fn next_seq(tx: &Transaction<'_>) -> Result<i64> {
    let seq: i64 = tx.query_row(
        "SELECT next FROM aws_catalog_sequence WHERE id=1",
        [],
        |r| r.get(0),
    )?;
    one(tx.execute(
        "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
        params![seq.checked_add(1).ok_or(Fault::Storage)?, seq],
    )?)?;
    Ok(seq)
}
fn create(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    doc: &Value,
    text: &str,
    tags: &Tags,
) -> Result<()> {
    let seq = next_seq(tx)?;
    let arn = doc["ConfigRuleArn"].as_str().ok_or(Fault::Storage)?;
    one(tx.execute("INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
      VALUES('config',?,'configRule','',?,?,?,?,?,?,1)",
      params![ctx.region,doc["ConfigRuleId"].as_str(),doc["ConfigRuleName"].as_str(),arn,text,go_json(&json!(tags))?,seq])?)?;
    one(tx.execute(
        "INSERT INTO aws_config_rule_status(rule_arn,activated_ms,started) VALUES(?,?,0)",
        params![arn, ctx.now_ms],
    )?)
}
fn put(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    prefix: &str,
    input: &Value,
    allow: impl Fn(&str, &str) -> bool,
) -> Result<Value> {
    let v = &input["ConfigRule"];
    let mut doc = document(v)?;
    let all = rules(tx, ctx.region)?;
    let existing = identify(&all, v).map_err(|e| {
        if allow("config:PutConfigRule", &format!("{prefix}*")) {
            e
        } else {
            Fault::Denied
        }
    })?;
    let (name, id, arn, labels) = if let Some(r) = existing {
        (r.name.as_str(), r.id.clone(), r.arn.clone(), Tags::new())
    } else {
        let bytes: Vec<u8> = tx.query_row("SELECT randomblob(6)", [], |r| r.get(0))?;
        let suffix: String = bytes
            .iter()
            .map(|b| b"0123456789abcdefghijklmnopqrstuvwxyz"[(b % 36) as usize] as char)
            .collect();
        let id = format!("config-rule-{suffix}");
        (
            v["ConfigRuleName"].as_str().ok_or(Fault::Invalid)?,
            id.clone(),
            format!("{prefix}{id}"),
            tags(input)?,
        )
    };
    if !allow("config:PutConfigRule", &arn)
        || !labels.is_empty() && !allow("config:TagResource", &arn)
    {
        return Err(Fault::Denied);
    }
    let recorder:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='config' AND region=? AND kind='configurationRecorder' AND parent='')",[ctx.region],|r|r.get(0))?;
    if !recorder {
        return Err(Fault::NoRecorder);
    }
    doc["ConfigRuleName"] = json!(name);
    doc["ConfigRuleId"] = json!(id);
    doc["ConfigRuleArn"] = json!(arn);
    let text = go_json(&doc)?;
    if text.len() > 64 * 1024 {
        return Err(Fault::MetadataLimit);
    }
    if let Some(rule) = existing {
        one(tx.execute("UPDATE aws_catalog_resources SET document=?,generation=generation+1 WHERE service='config' AND arn=? AND seq=? AND generation=?",params![text,rule.arn,rule.seq,rule.generation])?)?;
    } else {
        if all.len() >= 1000 {
            return Err(Fault::RuleQuota);
        }
        create(tx, ctx, &doc, &text, &labels)?;
    }
    check_capacity(tx)?;
    capture(tx, ctx)?;
    evaluate(tx, ctx)?;
    Ok(json!({}))
}
pub(in super::super) fn check_capacity(tx: &Transaction<'_>) -> Result<()> {
    let total:i64=tx.query_row("SELECT (SELECT coalesce(sum(length(document)+length(tags)),0) FROM aws_catalog_resources)
        + (SELECT coalesce(sum(length(CAST(description AS BLOB))+200),0) FROM aws_ec2_prefix_list_entries)",[],|r|r.get(0))?;
    if total > 32 * 1024 * 1024 {
        return Err(Fault::MetadataLimit);
    }
    Ok(())
}
fn describe(tx: &Transaction<'_>, ctx: &Context<'_>, input: &Value) -> Result<Value> {
    let mut names = super::compliance::strings(input, "ConfigRuleNames")?;
    names.sort_unstable();
    let mode = input["Filters"]["EvaluationMode"].as_str().unwrap_or("");
    let scope = format!("{}\x01{mode}", names.join("\0"));
    let page = Page::parse(
        input,
        "DescribeConfigRules",
        ctx,
        scope,
        25,
        "NextToken",
        "",
    )?;
    let all = rules(tx, ctx.region)?;
    if names.iter().any(|n| !all.iter().any(|r| r.name == *n)) {
        return Err(Fault::NoSuchRule);
    }
    let mut values = Vec::new();
    for r in all {
        if mode != "PROACTIVE"
            && r.seq > page.after
            && (names.is_empty() || names.contains(&r.name.as_str()))
        {
            values.push((r.seq, serde_json::from_str(&r.document)?));
            if values.len() > page.limit {
                break;
            }
        }
    }
    Ok(page.render("ConfigRules", values))
}
pub fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    partition: &str,
    op: &str,
    input: &Value,
    allow: impl Fn(&str, &str) -> bool,
) -> Result<Value> {
    let prefix = format!(
        "arn:{partition}:config:{}:{}:config-rule/",
        ctx.region, ctx.account
    );
    match op {
        "PutConfigRule" => put(tx, ctx, &prefix, input, allow),
        "DescribeConfigRules" => {
            if !allow("config:DescribeConfigRules", "*") {
                return Err(Fault::Denied);
            }
            describe(tx, ctx, input)
        }
        "DeleteConfigRule" => {
            let name = input["ConfigRuleName"].as_str().ok_or(Fault::Invalid)?;
            let all = rules(tx, ctx.region)?;
            let found = all.iter().find(|r| r.name == name);
            let wildcard = format!("{prefix}*");
            if !allow(
                "config:DeleteConfigRule",
                found.map_or(&wildcard, |r| &r.arn),
            ) {
                return Err(Fault::Denied);
            }
            let r = found.ok_or(Fault::NoSuchRule)?;
            // Status and evaluations use ON DELETE CASCADE.
            let fk: bool = tx.query_row("PRAGMA foreign_keys", [], |r| r.get(0))?;
            if !fk {
                return Err(Fault::Storage);
            }
            one(tx.execute("DELETE FROM aws_catalog_resources WHERE service='config' AND arn=? AND seq=? AND generation=?",params![r.arn,r.seq,r.generation])?)?;
            Ok(json!({}))
        }
        _ => Err(Fault::Unsupported),
    }
}
