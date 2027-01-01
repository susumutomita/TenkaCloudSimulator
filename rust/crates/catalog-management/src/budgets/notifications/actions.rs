//! Manual review only. IAM generation resolution is a read-only provider dependency.
use super::{
    Fault, Identity, Policy, Result, Targets, pages, require, rule, subscribers, threshold,
};
use rusqlite::Transaction;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) fn handles(op: &str) -> bool {
    matches!(
        op,
        "CreateBudgetAction"
            | "DescribeBudgetAction"
            | "UpdateBudgetAction"
            | "DeleteBudgetAction"
            | "DescribeBudgetActionsForBudget"
            | "DescribeBudgetActionHistories"
    )
}
pub(super) fn authorize(
    tx: &Transaction<'_>,
    op: &str,
    arn: &str,
    input: &Value,
    allow: &Policy<'_>,
) -> Result<String> {
    let id = match op {
        "CreateBudgetAction" => {
            let raw: String =
                tx.query_row("SELECT lower(hex(randomblob(16)))", [], |r| r.get(0))?;
            let nibble = usize::from_str_radix(&raw[16..17], 16).map_err(|_| Fault::Storage)?;
            let variant = b"89ab"[nibble & 3] as char;
            format!(
                "{}-{}-4{}-{variant}{}-{}",
                &raw[..8],
                &raw[8..12],
                &raw[13..16],
                &raw[17..20],
                &raw[20..]
            )
        }
        "DescribeBudgetActionsForBudget" => String::new(),
        _ => text(&input["ActionId"])?.to_owned(),
    };
    let target = if id.is_empty() {
        arn.to_owned()
    } else {
        format!("{arn}/action/{id}")
    };
    require(allow, &format!("budgets:{op}"), &target)?;
    Ok(id)
}
fn text(v: &Value) -> Result<&str> {
    v.as_str().filter(|s| !s.is_empty()).ok_or(Fault::Invalid)
}
fn identity(d: &Value, targets: &Targets<'_>) -> Result<Identity> {
    let def = &d["Definition"];
    let iam = &def["IamActionDefinition"];
    if d["ApprovalModel"] != "MANUAL"
        || d["NotificationType"] != "ACTUAL"
        || d["ActionType"] != "APPLY_IAM_POLICY"
        || def.as_object().is_none_or(|m| m.len() != 1)
        || iam["Roles"].as_array().is_none_or(|v| v.len() != 1)
        || ["Users", "Groups"].iter().any(|k| {
            iam.get(k)
                .is_some_and(|v| v.as_array().is_none_or(|a| !a.is_empty()))
        })
    {
        return Err(Fault::Invalid);
    }
    targets(
        text(&d["ExecutionRoleArn"])?,
        text(&iam["Roles"][0])?,
        text(&iam["PolicyArn"])?,
    )
}
fn threshold_rule(d: &Value) -> Result<Value> {
    let t = &d["ActionThreshold"];
    rule(
        &json!({"NotificationType":d["NotificationType"],"ThresholdType":t["ActionThresholdType"],"Threshold":t["ActionThresholdValue"],"ComparisonOperator":"GREATER_THAN"}),
    )
}
fn instant(now: &str) -> Result<OffsetDateTime> {
    OffsetDateTime::parse(now, &Rfc3339)
        .map(|v| v.to_offset(time::UtcOffset::UTC))
        .map_err(|_| Fault::Invalid)
}
type Event = (Value, Vec<Value>, Option<String>);
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Action {
    pub(super) detail: Value,
    identity: Identity,
    history: Vec<Value>,
    triggered_period: String,
}
impl Action {
    fn record(&mut self, event: &str, message: &str, now: &str) -> Result<()> {
        let ms = instant(now)?.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
        let timestamp = if ms % 1000 == 0 {
            json!(ms / 1000)
        } else {
            json!(ms as f64 / 1000.)
        };
        self.history.push(json!({"Timestamp":timestamp,"EventType":event,"Status":self.detail["Status"],"ActionHistoryDetails":{"Message":message,"Action":self.detail}}));
        if self.history.len() > 100 {
            self.history.remove(0);
        }
        Ok(())
    }
    pub(super) fn refresh(
        &mut self,
        period: &str,
        bytes: i64,
        limit: &str,
        now: &str,
        targets: &Targets<'_>,
    ) -> Result<Option<Event>> {
        if self.detail["Status"] == "PENDING" && self.triggered_period != period {
            self.detail["Status"] = json!("STANDBY");
            self.record("SYSTEM", "The previous local budget period ended.", now)?;
        }
        if self.detail["Status"] != "STANDBY" || self.triggered_period == period {
            return Ok(None);
        }
        let rule = threshold_rule(&self.detail)?;
        if !threshold::crossed(bytes, limit, &rule)? {
            return Ok(None);
        }
        if identity(&self.detail, targets)? != self.identity {
            return Err(Fault::Invalid);
        }
        let subs = subscribers(&self.detail["Subscribers"])?;
        self.detail["Status"] = json!("PENDING");
        self.triggered_period = period.to_owned();
        self.record(
            "SYSTEM",
            "Actual local S3 usage exceeded the proposal threshold. Manual review is pending.",
            now,
        )?;
        Ok(Some((
            rule,
            subs,
            Some(text(&self.detail["ActionId"])?.to_owned()),
        )))
    }
}
pub(super) struct Request<'a> {
    pub arn: &'a str,
    pub seq: i64,
    pub id: &'a str,
    pub now: &'a str,
    pub allow: &'a Policy<'a>,
    pub targets: &'a Targets<'a>,
}
impl Request<'_> {
    fn validate(&self, d: &Value) -> Result<Identity> {
        threshold_rule(d)?;
        subscribers(&d["Subscribers"])?;
        require(self.allow, "iam:PassRole", text(&d["ExecutionRoleArn"])?)?;
        identity(d, self.targets)
    }
    pub(super) fn change(&self, list: &mut Vec<Action>, op: &str, input: &Value) -> Result<Value> {
        let mut out = json!({"AccountId":input["AccountId"],"BudgetName":input["BudgetName"]});
        if op == "DescribeBudgetActionsForBudget" {
            let items = list.iter().map(|a| a.detail.clone()).collect::<Vec<_>>();
            return pages::entries(input, op, self.arn, self.seq, "actions", "Actions", &items);
        }
        if op == "CreateBudgetAction" {
            if list.len() >= 10 {
                return Err(Fault::Limit);
            }
            if input["ResourceTags"]
                .as_array()
                .is_some_and(|tags| !tags.is_empty())
            {
                return Err(Fault::Invalid);
            }
            let mut detail = input.clone();
            let fields = detail.as_object_mut().ok_or(Fault::Invalid)?;
            fields.remove("AccountId");
            fields.remove("ResourceTags");
            detail["Status"] = json!("STANDBY");
            detail["ActionId"] = json!(self.id);
            let identity = self.validate(&detail)?;
            let mut a = Action {
                detail,
                identity,
                history: Vec::new(),
                triggered_period: String::new(),
            };
            a.record(
                "CREATE_ACTION",
                "A local manual proposal was created.",
                self.now,
            )?;
            list.push(a);
            out["ActionId"] = json!(self.id);
            return Ok(out);
        }
        let i = list
            .iter()
            .position(|a| a.detail["ActionId"] == self.id)
            .ok_or(Fault::Missing)?;
        match op {
            "DescribeBudgetAction" => out["Action"] = list[i].detail.clone(),
            "DeleteBudgetAction" => out["Action"] = list.remove(i).detail,
            "UpdateBudgetAction" => {
                let a = &mut list[i];
                let mut d = a.detail.clone();
                for key in [
                    "NotificationType",
                    "ActionThreshold",
                    "Definition",
                    "ExecutionRoleArn",
                    "ApprovalModel",
                    "Subscribers",
                ] {
                    if let Some(v) = input.get(key) {
                        d[key] = v.clone()
                    }
                }
                if self.validate(&d)? != a.identity {
                    return Err(Fault::Invalid);
                }
                out["OldAction"] = std::mem::replace(&mut a.detail, d);
                a.record(
                    "UPDATE_ACTION",
                    "The manual proposal was updated.",
                    self.now,
                )?;
            }
            "DescribeBudgetActionHistories" => {
                let bound = |k: &str| {
                    input["TimePeriod"]
                        .get(k)
                        .map(|v| instant(text(v)?))
                        .transpose()
                };
                let (start, end) = (bound("Start")?, bound("End")?);
                if matches!((start,end),(Some(l),Some(r)) if l>=r) {
                    return Err(Fault::Invalid);
                }
                let mut items = Vec::new();
                for entry in list[i].history.iter().rev() {
                    let ms = (entry["Timestamp"].as_f64().ok_or(Fault::Storage)? * 1000.) as i64;
                    let ns = i128::from(ms) * 1_000_000;
                    if start.is_none_or(|t| ns >= t.unix_timestamp_nanos())
                        && end.is_none_or(|t| ns < t.unix_timestamp_nanos())
                    {
                        items.push(entry.clone())
                    }
                }
                let group = format!("{}{}/{}", self.id, scope_time(start)?, scope_time(end)?);
                return pages::entries(
                    input,
                    op,
                    self.arn,
                    self.seq,
                    &group,
                    "ActionHistories",
                    &items,
                );
            }
            _ => return Err(Fault::Unsupported),
        }
        Ok(out)
    }
}
fn scope_time(t: Option<OffsetDateTime>) -> Result<String> {
    let Some(t) = t else {
        return Ok("0001-01-01 00:00:00 +0000 UTC".to_owned());
    };
    let s = t.format(&Rfc3339).map_err(|_| Fault::Invalid)?;
    Ok(format!(
        "{} +0000 UTC",
        s.trim_end_matches('Z').replace('T', " ")
    ))
}
