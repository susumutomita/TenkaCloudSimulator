//! Per-budget notification state. No transport is attached to local receipts.
use super::{Context, Fault, Policy, Result, eligible, encode, pages, require};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
#[path = "budget_actions.rs"]
mod actions;
#[path = "budget_threshold.rs"]
mod threshold;
use super::{Identity, Resolver};
type Targets<'a> = dyn Fn(&str, &str, &str) -> Result<Identity> + 'a;

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Notification {
    rule: Value,
    subscribers: Vec<Value>,
    alarm: bool,
    sent_period: String,
}
#[derive(Serialize, Deserialize)]
struct Notice {
    id: i64,
    period: String,
    at: String,
    bytes: i64,
    notification: Value,
    recipients: Vec<String>,
    #[serde(rename = "actionId", skip_serializing_if = "Option::is_none")]
    action_id: Option<String>,
}
#[derive(Default, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Runtime {
    notifications: Option<Vec<Notification>>,
    actions: Option<Vec<actions::Action>>,
    notices: Option<Vec<Notice>>,
    next_event: i64,
    period: String,
    bytes: i64,
}
fn rule(v: &Value) -> Result<Value> {
    let typ = v
        .get("ThresholdType")
        .map_or(Some("PERCENTAGE"), Value::as_str)
        .ok_or(Fault::Invalid)?;
    let n = v["Threshold"]
        .as_f64()
        .filter(|n| (0.0..=15_000_000_000_000.).contains(n))
        .ok_or(Fault::Invalid)?;
    if v["NotificationType"] != "ACTUAL"
        || !matches!(typ, "PERCENTAGE" | "ABSOLUTE_VALUE")
        || !matches!(
            v["ComparisonOperator"].as_str(),
            Some("GREATER_THAN" | "LESS_THAN" | "EQUAL_TO")
        )
    {
        return Err(Fault::Invalid);
    }
    let amount = if n.fract() == 0.0 {
        json!(n as u64)
    } else {
        json!(n)
    };
    let result = json!({"NotificationType":"ACTUAL","ThresholdType":typ,"Threshold":amount,"ComparisonOperator":v["ComparisonOperator"]});
    threshold::crossed(0, "1", &result)?;
    Ok(result)
}
fn subscriber(v: &Value) -> Result<Value> {
    let address = v["Address"].as_str().ok_or(Fault::Invalid)?;
    let (local, domain) = address.split_once('@').ok_or(Fault::Invalid)?;
    let atom = |s: &str| {
        !s.is_empty()
            && s.chars()
                .all(|c| c.is_alphanumeric() || "!#$%&'*+-/=?^_~{|}".contains(c) || c == '\u{60}')
    };
    if v["SubscriptionType"] != "EMAIL"
        || !domain.to_ascii_lowercase().ends_with(".test")
        || !local.split('.').all(atom)
        || !domain.split('.').all(atom)
    {
        return Err(Fault::Invalid);
    }
    Ok(json!({"Address":address,"SubscriptionType":"EMAIL"}))
}
fn index(list: &[Value], v: &Value) -> Option<usize> {
    let address = v["Address"].as_str()?.to_lowercase();
    list.iter().position(|s| {
        s["Address"]
            .as_str()
            .is_some_and(|a| a.to_lowercase() == address)
    })
}
fn subscribers(values: &Value) -> Result<Vec<Value>> {
    let mut subs = Vec::new();
    for value in values
        .as_array()
        .filter(|v| (1..=10).contains(&v.len()))
        .ok_or(Fault::Invalid)?
    {
        let s = subscriber(value)?;
        if index(&subs, &s).is_some() {
            return Err(Fault::Duplicate);
        }
        subs.push(s);
    }
    Ok(subs)
}
impl Runtime {
    pub(super) fn load(tx: &Transaction<'_>, arn: &str, seq: i64) -> Result<Self> {
        let row: Option<(i64, String)> = tx
            .query_row(
                "SELECT budget_seq,document FROM aws_budget_runtime WHERE budget_arn=?",
                [arn],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .optional()?;
        match row {
            None => Ok(Self::default()),
            Some((owner, raw)) if owner == seq => Ok(serde_json::from_str(&raw)?),
            _ => Err(Fault::Storage),
        }
    }
    pub(super) fn save(&self, tx: &Transaction<'_>, arn: &str, seq: i64) -> Result<()> {
        let text = encode(self)?;
        if text.len() > 1 << 20 {
            return Err(Fault::Limit);
        }
        if tx.execute("INSERT INTO aws_budget_runtime VALUES(?,?,?) ON CONFLICT(budget_arn) DO UPDATE SET document=excluded.document WHERE budget_seq=excluded.budget_seq",params![arn,seq,text])?!=1{return Err(Fault::Storage)}
        Ok(())
    }
    fn add(&mut self, input: &Value) -> Result<()> {
        let rule = rule(&input["Notification"])?;
        let subscribers = subscribers(&input["Subscribers"])?;
        let list = self.notifications.get_or_insert_with(Vec::new);
        if list.iter().any(|n| n.rule == rule) {
            return Err(Fault::Duplicate);
        }
        if list.len() >= 5 {
            return Err(Fault::Limit);
        }
        list.push(Notification {
            rule,
            subscribers,
            alarm: false,
            sent_period: String::new(),
        });
        Ok(())
    }
    pub(super) fn measure(
        &mut self,
        doc: &Value,
        bytes: Option<i64>,
        input: &Value,
        now: &str,
        targets: &Targets<'_>,
    ) -> Result<()> {
        let inline = match input.get("NotificationsWithSubscribers") {
            Some(v) => v.as_array().ok_or(Fault::Invalid)?.as_slice(),
            None => &[],
        };
        let Some(bytes) = bytes else {
            if !inline.is_empty()
                || self.notifications.as_ref().is_some_and(|a| !a.is_empty())
                || self.actions.as_ref().is_some_and(|a| !a.is_empty())
            {
                return Err(Fault::Invalid);
            }
            return Ok(());
        };
        self.bytes = bytes;
        self.period = now.get(..7).ok_or(Fault::Storage)?.to_owned();
        for cfg in inline {
            self.add(cfg)?
        }
        self.refresh(doc, now, targets)
    }
    fn refresh(&mut self, doc: &Value, now: &str, targets: &Targets<'_>) -> Result<()> {
        if !eligible(doc) || self.period.is_empty() {
            return Err(Fault::Invalid);
        }

        if now.get(..7) != Some(self.period.as_str()) {
            return Ok(());
        }
        let limit = doc["BudgetLimit"]["Amount"]
            .as_str()
            .ok_or(Fault::Storage)?;
        // Even absolute thresholds must refuse edits against damaged owner state.
        threshold::stored_limit(limit)?;
        let mut triggered = Vec::new();
        for n in self.notifications.iter_mut().flatten() {
            n.alarm = threshold::crossed(self.bytes, limit, &n.rule)?;
            if n.alarm && n.sent_period != self.period {
                triggered.push((n.rule.clone(), n.subscribers.clone(), None));
                n.sent_period = self.period.clone();
            }
        }
        for a in self.actions.iter_mut().flatten() {
            if let Some(event) = a.refresh(&self.period, self.bytes, limit, now, targets)? {
                triggered.push(event)
            }
        }
        for (notification, subs, action_id) in triggered {
            self.next_event = self.next_event.checked_add(1).ok_or(Fault::Storage)?;
            let recipients = subs
                .iter()
                .map(|s| {
                    s["Address"]
                        .as_str()
                        .map(str::to_owned)
                        .ok_or(Fault::Storage)
                })
                .collect::<Result<Vec<_>>>()?;
            let log = self.notices.get_or_insert_with(Vec::new);
            log.push(Notice {
                id: self.next_event,
                period: self.period.clone(),
                at: now.to_owned(),
                bytes: self.bytes,
                notification,
                recipients,
                action_id,
            });
            if log.len() > 100 {
                log.remove(0);
            }
        }
        Ok(())
    }
    fn change(&mut self, op: &str, input: &Value, arn: &str, seq: i64) -> Result<Value> {
        if op == "CreateNotification" {
            self.add(input)?;
            return Ok(json!({}));
        }
        let list = self.notifications.get_or_insert_with(Vec::new);
        if op == "DescribeNotificationsForBudget" {
            let items: Vec<_> = list
                .iter()
                .map(|n| {
                    let mut r = n.rule.clone();
                    r["NotificationState"] = json!(if n.alarm { "ALARM" } else { "OK" });
                    r
                })
                .collect();
            return pages::entries(input, op, arn, seq, "thresholds", "Notifications", &items);
        }
        let key = if op == "UpdateNotification" {
            "OldNotification"
        } else {
            "Notification"
        };
        let old = rule(&input[key])?;
        let i = list
            .iter()
            .position(|n| n.rule == old)
            .ok_or(Fault::Missing)?;
        match op {
            "DeleteNotification" => {
                list.remove(i);
            }
            "UpdateNotification" => {
                let new = rule(&input["NewNotification"])?;
                if new != old {
                    if list.iter().any(|n| n.rule == new) {
                        return Err(Fault::Duplicate);
                    }
                    list[i].rule = new;
                    list[i].sent_period.clear();
                }
            }
            "DescribeSubscribersForNotification" => {
                return pages::entries(
                    input,
                    op,
                    arn,
                    seq,
                    &pages::fingerprint(&old)?,
                    "Subscribers",
                    &list[i].subscribers,
                );
            }
            _ => change_subscriber(&mut list[i].subscribers, op, input)?,
        }
        Ok(json!({}))
    }
}
fn change_subscriber(list: &mut Vec<Value>, op: &str, input: &Value) -> Result<()> {
    let old = subscriber(
        &input[if op == "UpdateSubscriber" {
            "OldSubscriber"
        } else {
            "Subscriber"
        }],
    )?;
    let pos = index(list, &old);
    if op == "CreateSubscriber" {
        if pos.is_some() {
            return Err(Fault::Duplicate);
        }
        if list.len() >= 10 {
            return Err(Fault::Limit);
        }
        list.push(old);
    } else {
        let i = pos.ok_or(Fault::Missing)?;
        if op == "DeleteSubscriber" {
            if list.len() == 1 {
                return Err(Fault::Invalid);
            }
            list.remove(i);
        } else {
            let new = subscriber(&input["NewSubscriber"])?;
            if index(list, &new).is_some_and(|j| j != i) {
                return Err(Fault::Duplicate);
            }
            list[i] = new
        }
    }
    Ok(())
}
pub(super) fn handles(op: &str) -> bool {
    actions::handles(op)
        || matches!(
            op,
            "CreateNotification"
                | "DeleteNotification"
                | "UpdateNotification"
                | "DescribeNotificationsForBudget"
                | "CreateSubscriber"
                | "UpdateSubscriber"
                | "DeleteSubscriber"
                | "DescribeSubscribersForNotification"
        )
}
pub(super) fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    op: &str,
    input: &Value,
    allow: &Policy<'_>,
    resolve: &Resolver<'_>,
) -> Result<Value> {
    let name = input["BudgetName"].as_str().ok_or(Fault::Invalid)?;
    let arn = format!("arn:aws:budgets::{}:budget/{name}", ctx.account);
    let read = op.starts_with("Describe");
    let id = if actions::handles(op) {
        Some(actions::authorize(tx, op, &arn, input, allow)?)
    } else {
        require(
            allow,
            if read {
                "budgets:ViewBudget"
            } else {
                "budgets:ModifyBudget"
            },
            &arn,
        )?;
        None
    };
    let (seq,raw):(i64,String)=tx.query_row("SELECT seq,document FROM aws_catalog_resources WHERE service='budgets' AND region='aws-global' AND kind='budget' AND arn=?",[&arn],|r|Ok((r.get(0)?,r.get(1)?))).optional()?.ok_or(Fault::Missing)?;
    if Some(seq) != ctx.selected {
        return Err(Fault::Missing);
    }
    let mut state = Runtime::load(tx, &arn, seq)?;
    let targets = |a: &str, b: &str, c: &str| resolve(tx, a, b, c);
    let mut result = if let Some(id) = &id {
        let request = actions::Request {
            arn: &arn,
            seq,
            id,
            now: ctx.now,
            allow,
            targets: &targets,
        };
        request.change(state.actions.get_or_insert_with(Vec::new), op, input)?
    } else {
        state.change(op, input, &arn, seq)?
    };
    if !read {
        state.refresh(&serde_json::from_str(&raw)?, ctx.now, &targets)?;
        if op == "UpdateBudgetAction" {
            result["NewAction"] = state
                .actions
                .iter()
                .flatten()
                .find(|a| a.detail["ActionId"] == input["ActionId"])
                .ok_or(Fault::Storage)?
                .detail
                .clone();
        }
        state.save(tx, &arn, seq)?;
    }
    Ok(result)
}
