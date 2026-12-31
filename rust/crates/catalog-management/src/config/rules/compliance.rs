//! Config compliance operations after shared shape validation.
use super::super::{capture, queries::Page};
use super::{Context, Fault, Result, Rule, evaluate_rules, rules};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeSet;
const START: &str = "StartConfigRulesEvaluation";
const STATUS: &str = "DescribeConfigRuleEvaluationStatus";
const SUMMARY: &str = "DescribeComplianceByConfigRule";
const RULE: &str = "GetComplianceDetailsByConfigRule";
const RESOURCE: &str = "GetComplianceDetailsByResource";

pub(super) fn strings<'a>(input: &'a Value, key: &str) -> Result<Vec<&'a str>> {
    let Some(values) = input.get(key) else {
        return Ok(vec![]);
    };
    values
        .as_array()
        .ok_or(Fault::Invalid)?
        .iter()
        .map(|v| v.as_str().ok_or(Fault::Invalid))
        .collect()
}
fn seconds(ms: i64) -> f64 {
    ms as f64 / 1000.0
}

fn status(tx: &Transaction<'_>, rule: &Rule) -> Result<Value> {
    let (activated, invoked, started): (i64, Option<i64>, bool) = tx.query_row(
        "SELECT activated_ms,invoked_ms,started FROM aws_config_rule_status WHERE rule_arn=?",
        [&rule.arn],
        |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
    )?;
    let mut item = json!({"ConfigRuleName":rule.name,"ConfigRuleArn":rule.arn,"ConfigRuleId":rule.id,
        "FirstActivatedTime":seconds(activated),"FirstEvaluationStarted":started});
    if let Some(time) = invoked {
        item["LastSuccessfulInvocationTime"] = json!(seconds(time));
        item["LastSuccessfulEvaluationTime"] = json!(seconds(time));
    }
    Ok(item)
}
fn summary(tx: &Transaction<'_>, rule: &Rule) -> Result<Value> {
    let (total,failed,passed):(i64,i64,i64)=tx.query_row("SELECT count(*),count(*) FILTER(WHERE compliance='NON_COMPLIANT'),count(*) FILTER(WHERE compliance='COMPLIANT') FROM aws_config_evaluations WHERE rule_arn=?",[&rule.arn],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?)))?;
    if failed + passed != total {
        return Err(Fault::Storage);
    }
    let verdict = if total == 0 {
        json!({"ComplianceType":"INSUFFICIENT_DATA"})
    } else if failed > 0 {
        json!({"ComplianceType":"NON_COMPLIANT","ComplianceContributorCount":{"CappedCount":failed.min(25),"CapExceeded":failed>25}})
    } else {
        json!({"ComplianceType":"COMPLIANT"})
    };
    Ok(json!({"ConfigRuleName":rule.name,"Compliance":verdict}))
}
fn details(
    tx: &Transaction<'_>,
    region: &str,
    arn: Option<&str>,
    resource: Option<(&str, &str)>,
    filter: &[&str],
    page: &Page,
) -> Result<Value> {
    let columns="SELECT e.id,c.name,e.resource_type,e.resource_id,e.compliance,e.ordering_ms,e.recorded_ms
    FROM aws_config_evaluations e JOIN aws_catalog_resources c ON c.arn=e.rule_arn WHERE e.region=?";
    let mut query;
    let mut rows = if let Some(arn) = arn {
        query = tx.prepare(&format!(
            "{columns} AND e.rule_arn=? AND e.id>? ORDER BY e.id"
        ))?;
        query.query(params![region, arn, page.after])?
    } else {
        let (ty, id) = resource.ok_or(Fault::Invalid)?;
        query = tx.prepare(&format!(
            "{columns} AND e.resource_type=? AND e.resource_id=? ORDER BY c.seq"
        ))?;
        query.query(params![region, ty, id])?
    };
    let mut values = Vec::new();
    while let Some(r) = rows.next()? {
        let compliance: String = r.get(4)?;
        if !filter.is_empty() && !filter.contains(&compliance.as_str()) {
            continue;
        }
        let time = seconds(r.get(6)?);
        let item = json!({"ComplianceType":compliance,"ResultRecordedTime":time,"ConfigRuleInvokedTime":time,
        "EvaluationResultIdentifier":{"OrderingTimestamp":seconds(r.get(5)?),"EvaluationResultQualifier":{
        "ConfigRuleName":r.get::<_,String>(1)?,"ResourceType":r.get::<_,String>(2)?,"ResourceId":r.get::<_,String>(3)?,"EvaluationMode":"DETECTIVE"}}});
        values.push((r.get(0)?, item));
        if values.len() > page.limit {
            break;
        }
    }
    Ok(page.render("EvaluationResults", values))
}

fn start(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    all: &[Rule],
    selected: &[&Rule],
) -> Result<Value> {
    let last: Option<i64> = tx.query_row(
        "SELECT max(started_ms) FROM aws_config_reevaluations WHERE region=?",
        [ctx.region],
        |r| r.get(0),
    )?;
    if last.is_some_and(|t| ctx.now_ms.saturating_sub(t) < 60000) {
        return Err(Fault::LimitExceeded);
    }
    if tx.execute("INSERT INTO aws_config_reevaluations(region,started_ms) VALUES(?,?) ON CONFLICT(region) DO UPDATE SET started_ms=excluded.started_ms",params![ctx.region,ctx.now_ms])? != 1 {return Err(Fault::Storage)}
    for rule in selected {
        let expected: i64 = tx.query_row(
            "SELECT count(*) FROM aws_config_evaluations WHERE rule_arn=?",
            [&rule.arn],
            |r| r.get(0),
        )?;
        if tx.execute(
            "UPDATE aws_config_evaluations SET revision='' WHERE rule_arn=?",
            [&rule.arn],
        )? as i64
            != expected
        {
            return Err(Fault::Storage);
        }
    }
    // Explicit re-evaluation uses the last recorded state without a capture.
    evaluate_rules(tx, ctx, all)?;
    Ok(json!({}))
}

/// Supply partition from the trusted request context, never the JSON payload.
pub fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    partition: &str,
    op: &str,
    input: &Value,
    allow: impl Fn(&str, &str) -> bool,
) -> Result<Value> {
    if !matches!(op, START | RULE | RESOURCE | STATUS | SUMMARY) {
        return Err(Fault::Unsupported);
    }
    let check = |arn: &str| {
        if allow(&format!("config:{op}"), arn) {
            Ok(())
        } else {
            Err(Fault::Denied)
        }
    };
    let scoped = matches!(op, START | RULE);
    if !scoped {
        check("*")?
    }
    let all = rules(tx, ctx.region)?;
    let mut names = if op == RULE {
        vec![input["ConfigRuleName"].as_str().ok_or(Fault::Invalid)?]
    } else {
        strings(input, "ConfigRuleNames")?
    };
    let wildcard = format!(
        "arn:{partition}:config:{}:{}:config-rule/*",
        ctx.region, ctx.account
    );
    if scoped && names.is_empty() {
        check(&wildcard)?;
        return Err(Fault::Invalid);
    }
    let mut seen = BTreeSet::new();
    for name in &names {
        if !seen.insert(*name) {
            continue;
        }
        let found = all.iter().find(|r| r.name == *name);
        if scoped {
            check(found.map_or(&wildcard, |r| &r.arn))?
        }
        found.ok_or(Fault::NoSuchRule)?;
    }
    let selected: Vec<_> = all
        .iter()
        .filter(|r| seen.is_empty() || seen.contains(r.name.as_str()))
        .collect();
    if op == START {
        return start(tx, ctx, &all, &selected);
    }
    let mut filter = strings(input, "ComplianceTypes")?;
    filter.sort_unstable();
    filter.dedup();
    if op != SUMMARY && filter.contains(&"INSUFFICIENT_DATA") {
        return Err(Fault::Invalid);
    }
    names.sort_unstable();
    let scope = names.join("\0");
    let mut resource = None;
    let mut arn = None;
    let (scope, default, size) = match op {
        RULE => {
            let rule = selected.first().ok_or(Fault::NoSuchRule)?;
            arn = Some(rule.arn.as_str());
            (format!("{}\x01{}", rule.arn, filter.join(",")), 10, "Limit")
        }
        RESOURCE => {
            if input.get("ResourceEvaluationId").is_some() {
                return Err(Fault::Unsupported);
            }
            resource = Some((
                input["ResourceType"].as_str().ok_or(Fault::Invalid)?,
                input["ResourceId"].as_str().ok_or(Fault::Invalid)?,
            ));
            if input.get("NextToken").is_some() {
                return Err(Fault::InvalidToken);
            }
            (scope, usize::MAX, "")
        }
        SUMMARY => (format!("{scope}\x01{}", filter.join(",")), 25, ""),
        _ => (scope, 50, "Limit"),
    };
    let page = Page::parse(input, op, ctx, scope, default, "NextToken", size)?;
    capture(tx, ctx)?;
    evaluate_rules(tx, ctx, &all)?;
    if matches!(op, RULE | RESOURCE) {
        return details(tx, ctx.region, arn, resource, &filter, &page);
    }
    let mut values = Vec::new();
    for rule in selected.into_iter().filter(|r| r.seq > page.after) {
        let item = if op == STATUS {
            status(tx, rule)?
        } else {
            summary(tx, rule)?
        };
        if filter.is_empty()
            || filter
                .iter()
                .any(|v| item["Compliance"]["ComplianceType"] == *v)
        {
            values.push((rule.seq, item));
            if values.len() > page.limit {
                break;
            }
        }
    }
    Ok(page.render(
        if op == STATUS {
            "ConfigRulesEvaluationStatus"
        } else {
            "ComplianceByConfigRules"
        },
        values,
    ))
}
