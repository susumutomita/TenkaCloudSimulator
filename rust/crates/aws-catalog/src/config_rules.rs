//! Detective REQUIRED_TAGS for rules already persisted by the catalog.
//! The caller owns the transaction, including rollback of any failed pass.
use super::{Context, Fault, Result, hex};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
#[path = "config_compliance.rs"]
mod compliance;
#[path = "config_definitions.rs"]
pub mod definitions;
pub use compliance::execute;

struct Rule {
    seq: i64,
    generation: i64,
    name: String,
    arn: String,
    id: String,
    document: String,
}
fn rules(tx: &Transaction<'_>, region: &str) -> Result<Vec<Rule>> {
    let mut q=tx.prepare("SELECT seq,name,arn,id,document,generation FROM aws_catalog_resources WHERE service='config' AND region=? AND kind='configRule' AND parent='' ORDER BY seq")?;
    Ok(q.query_map([region], |r| {
        Ok(Rule {
            seq: r.get(0)?,
            generation: r.get(5)?,
            name: r.get(1)?,
            arn: r.get(2)?,
            id: r.get(3)?,
            document: r.get(4)?,
        })
    })?
    .collect::<rusqlite::Result<_>>()?)
}
type Tags = BTreeMap<String, String>;
struct Item {
    ty: String,
    id: String,
    state: i64,
    capture: i64,
    tags: Tags,
}
fn live(tx: &Transaction<'_>, region: &str) -> Result<Vec<Item>> {
    let mut q=tx.prepare("SELECT r.resource_type,r.resource_id,i.state_id,i.capture_ms,i.tags FROM aws_config_resources r
    JOIN aws_config_items i ON i.state_id=r.latest_state WHERE r.region=? AND r.deleted_ms IS NULL ORDER BY r.rowid")?;
    let mut rows = q.query([region])?;
    let mut items = Vec::new();
    while let Some(r) = rows.next()? {
        items.push(Item {
            ty: r.get(0)?,
            id: r.get(1)?,
            state: r.get(2)?,
            capture: r.get(3)?,
            tags: serde_json::from_str(&r.get::<_, String>(4)?)?,
        });
    }
    Ok(items)
}
struct RequiredTags {
    required: Vec<(String, Option<String>)>,
    scope: Value,
    revision: String,
}
// Invalid stored scope must not silently widen a rule to every resource.
fn validate_scope(scope: &Value) -> Result<()> {
    let fields = scope.as_object().ok_or(Fault::Storage)?;
    let mut count = 0;
    for (key, v) in fields {
        match key.as_str() {
            "ComplianceResourceTypes" => {
                let types = v.as_array().ok_or(Fault::Storage)?;
                if types.iter().any(|t| !t.is_string()) {
                    return Err(Fault::Storage);
                }
                count = types.len();
            }
            "TagKey" | "ComplianceResourceId" if v.as_str().is_some_and(|s| !s.is_empty()) => (),
            "TagValue" if v.is_string() => (),
            _ => return Err(Fault::Storage),
        }
    }
    let tagged = fields.contains_key("TagKey");
    if fields.contains_key("TagValue") && !tagged
        || tagged && count > 0
        || fields.contains_key("ComplianceResourceId") && count != 1
    {
        return Err(Fault::Storage);
    }
    Ok(())
}

impl RequiredTags {
    fn parse(text: &str) -> Result<Self> {
        let d: Value = serde_json::from_str(text)?;
        if d["Source"] != json!({"Owner":"AWS","SourceIdentifier":"REQUIRED_TAGS"})
            || d["EvaluationModes"] != json!([{"Mode":"DETECTIVE"}])
            || d["ConfigRuleState"] != "ACTIVE"
        {
            return Err(Fault::Unsupported);
        }
        let mut p: Tags =
            serde_json::from_str(d["InputParameters"].as_str().ok_or(Fault::Storage)?)?;
        let mut required = Vec::new();
        for i in 1..=6 {
            let v = p.remove(&format!("tag{i}Value"));
            match p.remove(&format!("tag{i}Key")) {
                Some(k) if !k.is_empty() => required.push((k, v)),
                None if i > 1 && v.is_none() => (),
                _ => return Err(Fault::Storage),
            }
        }
        if !p.is_empty() {
            return Err(Fault::Storage);
        }
        let scope = d["Scope"].clone();
        if d.get("Scope").is_some() {
            validate_scope(&scope)?;
        }
        // Match Go encoding/json HTML escaping for the persisted revision.
        let data = go_json(&json!([scope, d["InputParameters"]]))?;
        Ok(Self {
            scope,
            required,
            revision: hex(&Sha256::digest(data)),
        })
    }
    fn applies(&self, item: &Item) -> bool {
        // Intersection of recorded catalog kinds and REQUIRED_TAGS types.
        if !matches!(
            item.ty.as_str(),
            "AWS::ACM::Certificate"
                | "AWS::CodeBuild::Project"
                | "AWS::RDS::DBSubnetGroup"
                | "AWS::Redshift::ClusterParameterGroup"
                | "AWS::Redshift::ClusterSubnetGroup"
        ) {
            return false;
        }
        let s = &self.scope;
        if s["ComplianceResourceTypes"]
            .as_array()
            .is_some_and(|types| !types.is_empty() && !types.iter().any(|t| t == &item.ty))
            || s["ComplianceResourceId"]
                .as_str()
                .is_some_and(|id| !id.is_empty() && id != item.id)
        {
            return false;
        }
        if let Some(k) = s["TagKey"].as_str().filter(|k| !k.is_empty()) {
            return item
                .tags
                .get(k)
                .is_some_and(|v| s["TagValue"].as_str().is_none_or(|wanted| wanted == v));
        }
        true
    }
    fn verdict(&self, tags: &Tags) -> &'static str {
        if self.required.iter().all(|(k, values)| {
            tags.get(k).is_some_and(|v| {
                values
                    .as_ref()
                    .is_none_or(|list| list.split(',').any(|x| x == v))
            })
        }) {
            "COMPLIANT"
        } else {
            "NON_COMPLIANT"
        }
    }
}
pub fn evaluate(tx: &Transaction<'_>, ctx: &Context<'_>) -> Result<()> {
    evaluate_rules(tx, ctx, &rules(tx, ctx.region)?)
}
fn evaluate_rules(tx: &Transaction<'_>, ctx: &Context<'_>, rules: &[Rule]) -> Result<()> {
    if rules.is_empty() {
        return Ok(());
    }
    let items = live(tx, ctx.region)?;
    let mut prior=tx.prepare("SELECT resource_type,resource_id,state_id,revision FROM aws_config_evaluations WHERE rule_arn=?")?;
    let mut save=tx.prepare("INSERT INTO aws_config_evaluations(rule_arn,region,resource_type,resource_id,compliance,state_id,revision,ordering_ms,recorded_ms)
    VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(rule_arn,resource_type,resource_id) DO UPDATE SET compliance=excluded.compliance,
    state_id=excluded.state_id,revision=excluded.revision,ordering_ms=excluded.ordering_ms,recorded_ms=excluded.recorded_ms")?;
    for rule in rules {
        let spec = RequiredTags::parse(&rule.document)?;
        let mut current: BTreeMap<(String, String), (i64, String)> = prior
            .query_map([&rule.arn], |r| {
                Ok(((r.get(0)?, r.get(1)?), (r.get(2)?, r.get(3)?)))
            })?
            .collect::<rusqlite::Result<_>>()?;
        let mut invoked = false;
        for item in &items {
            if !spec.applies(item) {
                continue;
            }
            if current
                .remove(&(item.ty.clone(), item.id.clone()))
                .is_some_and(|(state, revision)| state == item.state && revision == spec.revision)
            {
                continue;
            }
            if save.execute(params![
                rule.arn,
                ctx.region,
                item.ty,
                item.id,
                spec.verdict(&item.tags),
                item.state,
                spec.revision,
                item.capture,
                ctx.now_ms
            ])? != 1
            {
                return Err(Fault::Storage);
            }
            invoked = true;
        }
        for (ty, id) in current.into_keys() {
            if tx.execute("DELETE FROM aws_config_evaluations WHERE rule_arn=? AND resource_type=? AND resource_id=?",params![rule.arn,ty,id])? != 1 {return Err(Fault::Storage)}
        }
        if tx.execute("UPDATE aws_config_rule_status SET started=1,invoked_ms=CASE WHEN ? THEN ? ELSE invoked_ms END WHERE rule_arn=?",params![invoked,ctx.now_ms,rule.arn])?!=1{return Err(Fault::Storage)}
    }
    Ok(())
}

pub(super) fn go_json(value: &Value) -> Result<String> {
    Ok(serde_json::to_string(value)?
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029"))
}
