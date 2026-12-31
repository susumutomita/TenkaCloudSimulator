//! Ordinary single-account budgets after official shape validation and
//! timestamp conversion. The caller supplies one immutable policy snapshot,
//! an owner sequence captured before UpdateBudget and a transaction which
//! must roll back on every error. Runtime rules require the full evaluator.
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[derive(Debug, PartialEq)]
pub enum Fault {
    Invalid,
    Denied,
    Missing,
    Duplicate,
    Limit,
    Storage,
    Unsupported,
    Unavailable,
}
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
impl From<serde_json::Error> for Fault {
    fn from(_: serde_json::Error) -> Self {
        Self::Storage
    }
}
pub type Result<T> = std::result::Result<T, Fault>;
pub type Policy<'a> = dyn Fn(&str, &str) -> bool + 'a;
pub fn require(allow: &Policy<'_>, action: &str, arn: &str) -> Result<()> {
    if !allow(action, arn) {
        return Err(Fault::Denied);
    }
    Ok(())
}
pub const SERVICE: &str = "Amazon Simple Storage Service";
pub const USAGE: &str = "LocalS3CurrentBytes";

/// Native current object bytes, excluding only the exact version owned by CUR.
pub fn measure(tx: &Transaction<'_>) -> Result<Vec<(String, String, i64)>> {
    let cur:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='aws_cur_artifacts')",[],|r|r.get(0))?;
    let mut sql="SELECT b.name,b.region,sum(length(o.data)) FROM buckets b JOIN objects o ON o.bucket=b.name WHERE b.name<>''".to_owned();
    if cur {
        sql.push_str(" AND NOT EXISTS (SELECT 1 FROM aws_cur_artifacts a WHERE a.bucket=o.bucket AND a.key=o.key
         AND a.version_seq=(SELECT max(v.seq) FROM aws_s3_versions v WHERE v.bucket=o.bucket AND v.key=o.key))")
    }
    sql.push_str(" GROUP BY b.name,b.region ORDER BY b.region,b.name");
    let mut stmt = tx.prepare(&sql)?;
    Ok(stmt
        .query_map([], |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)))?
        .collect::<rusqlite::Result<_>>()?)
}

fn eligible(doc: &Value) -> bool {
    doc["BudgetType"] == "USAGE"
        && doc["TimeUnit"] == "MONTHLY"
        && doc["BudgetLimit"]["Unit"] == "Bytes"
        && [
            "PlannedBudgetLimits",
            "CostTypes",
            "Metrics",
            "FilterExpression",
            "AutoAdjustData",
            "BillingViewArn",
        ]
        .iter()
        .all(|k| doc.get(k).is_none())
        && doc.get("CostFilters").is_none_or(|f| {
            f.as_object().is_some_and(|m| {
                m.iter().all(|(k, v)| match k.as_str() {
                    "Service" => *v == json!([SERVICE]),
                    "UsageType" => *v == json!([USAGE]),
                    "Region" => v.as_array().is_some_and(|a| !a.is_empty()),
                    _ => false,
                })
            })
        })
}
fn definition(doc: &Value) -> Result<()> {
    if [
        "CalculatedSpend",
        "HealthStatus",
        "AutoAdjustData",
        "FilterExpression",
        "BillingViewArn",
        "LastUpdatedTime",
    ]
    .iter()
    .any(|k| doc.get(k).is_some())
    {
        return Err(Fault::Invalid);
    }
    let fixed = doc.get("BudgetLimit").is_some();
    let planned = doc.get("PlannedBudgetLimits").is_some();
    if fixed && planned
        || (!fixed && !planned && matches!(doc["BudgetType"].as_str(), Some("USAGE" | "COST")))
    {
        return Err(Fault::Invalid);
    }
    Ok(())
}
fn evaluate(
    tx: &Transaction<'_>,
    doc: &mut Value,
    now: &str,
    allow: &Policy<'_>,
) -> Result<Option<i64>> {
    doc.as_object_mut()
        .ok_or(Fault::Storage)?
        .remove("CalculatedSpend");
    if !eligible(doc) {
        return Ok(None);
    }
    let instant = OffsetDateTime::parse(now, &Rfc3339).map_err(|_| Fault::Storage)?;
    for field in ["Start", "End"] {
        if let Some(s) = doc["TimePeriod"].get(field) {
            let bound = OffsetDateTime::parse(s.as_str().ok_or(Fault::Invalid)?, &Rfc3339)
                .map_err(|_| Fault::Invalid)?;
            if (field == "Start") == (instant < bound) {
                return Err(Fault::Invalid);
            }
        }
    }
    let amount = doc["BudgetLimit"]["Amount"]
        .as_str()
        .ok_or(Fault::Invalid)?;
    if amount.len() > 32
        || amount
            .split_once(['e', 'E'])
            .is_some_and(|(_, exp)| !exp.parse::<i32>().is_ok_and(|n| (-300..=300).contains(&n)))
        || !amount.parse::<f64>().is_ok_and(|n| n.is_finite() && n > 0.)
    {
        return Err(Fault::Invalid);
    }
    require(allow, "s3:ListAllMyBuckets", "*")?;
    let regions = doc["CostFilters"]["Region"].as_array();
    let mut total = 0i64;
    for (bucket, region, bytes) in measure(tx)? {
        if regions.is_some_and(|items| !items.iter().any(|v| v == &region)) {
            continue;
        }
        require(allow, "s3:ListBucket", &format!("arn:aws:s3:::{bucket}"))?;
        total = total.checked_add(bytes).ok_or(Fault::Storage)?;
    }
    doc["CalculatedSpend"] = json!({"ActualSpend":{"Amount":total.to_string(),"Unit":"Bytes"}});
    Ok(Some(total))
}
pub struct Context<'a> {
    pub account: &'a str,
    pub now: &'a str,
    pub selected: Option<i64>,
}

pub fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    op: &str,
    input: &Value,
    allow: &Policy<'_>,
) -> Result<Value> {
    if input["AccountId"] != ctx.account {
        return Err(Fault::Invalid);
    }
    let prefix = format!("arn:aws:budgets::{}:budget/", ctx.account);
    let create = op == "CreateBudget";
    let supplied = match op {
        "CreateBudget" => &input["Budget"],
        "UpdateBudget" => &input["NewBudget"],
        "DescribeBudget" | "DeleteBudget" => input,
        "DescribeBudgets" => {
            require(allow, "budgets:ViewBudget", &format!("{prefix}*"))?;
            if input.get("NextToken").is_some() || input.get("MaxResults").is_some() {
                return Err(Fault::Unsupported);
            }
            let mut stmt = tx.prepare(
                "SELECT document FROM aws_catalog_resources WHERE service='budgets'
           AND region='aws-global' AND kind='budget' AND parent='' ORDER BY seq",
            )?;
            let mut budgets = Vec::new();
            for doc in stmt.query_map([], |r| r.get::<_, String>(0))? {
                budgets.push(serde_json::from_str::<Value>(&doc?)?)
            }
            return Ok(json!({"Budgets":budgets}));
        }
        _ => return Err(Fault::Unsupported),
    };
    let name = supplied["BudgetName"]
        .as_str()
        .filter(|n| !n.is_empty())
        .ok_or(Fault::Invalid)?;
    let arn = format!("{prefix}{name}");
    if create || op == "UpdateBudget" {
        definition(supplied)?
    }
    require(
        allow,
        if op == "DescribeBudget" {
            "budgets:ViewBudget"
        } else {
            "budgets:ModifyBudget"
        },
        &arn,
    )?;
    if input.get("NotificationsWithSubscribers").is_some() {
        return Err(Fault::Unsupported);
    }
    let mut tags = BTreeMap::new();
    if let Some(items) = input.get("ResourceTags") {
        for item in items.as_array().ok_or(Fault::Invalid)? {
            tags.insert(
                item["Key"].as_str().ok_or(Fault::Invalid)?,
                item["Value"].as_str().ok_or(Fault::Invalid)?,
            );
        }
        if !tags.is_empty() {
            require(allow, "budgets:TagResource", &arn)?
        }
        if tags.len() > 50 {
            return Err(Fault::Limit);
        }
    }
    let existing: Option<(i64, i64, String)> = tx
        .query_row(
            "SELECT seq,generation,document FROM aws_catalog_resources WHERE service='budgets'
           AND region='aws-global' AND kind='budget' AND arn=?",
            [&arn],
            |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?)),
        )
        .optional()?;
    let (seq, generation, mut doc) = if create {
        if existing.is_some() {
            return Err(Fault::Duplicate);
        }
        if tx.query_row(
            "SELECT count(*) FROM aws_catalog_resources WHERE service='budgets' AND kind='budget'",
            [],
            |r| r.get::<_, i64>(0),
        )? >= 100
        {
            return Err(Fault::Limit);
        }
        let seq = tx.query_row(
            "SELECT next FROM aws_catalog_sequence WHERE id=1",
            [],
            |r| r.get::<_, i64>(0),
        )?;
        (seq, 0, supplied.clone())
    } else {
        let (seq, generation, raw) = existing.ok_or(Fault::Missing)?;
        let mut doc: Value = serde_json::from_str(&raw)?;
        if doc["BudgetName"] != name {
            return Err(Fault::Storage);
        }
        if op == "DescribeBudget" {
            return Ok(json!({"Budget":doc}));
        }
        if op == "DeleteBudget" {
            if tx.execute(
                "DELETE FROM aws_catalog_resources WHERE arn=? AND seq=? AND generation=?",
                params![arn, seq, generation],
            )? != 1
            {
                return Err(Fault::Storage);
            }
            return Ok(json!({}));
        }
        if ctx.selected != Some(seq) {
            return Err(Fault::Missing);
        }
        if let Some((owner, raw)) = tx
            .query_row(
                "SELECT budget_seq,document FROM aws_budget_runtime WHERE budget_arn=?",
                [&arn],
                |r| Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?)),
            )
            .optional()?
        {
            let state: Value = serde_json::from_str(&raw)?;
            if seq != owner || !state.is_object() {
                return Err(Fault::Storage);
            }
            if ["Actions", "Notifications", "Notices"]
                .iter()
                .any(|k| !state[k].is_null())
                || state["NextEvent"] != 0
            {
                return Err(Fault::Unsupported);
            }
        }
        let fields = doc.as_object_mut().ok_or(Fault::Storage)?;
        if supplied.get("BudgetLimit").is_some() {
            fields.remove("PlannedBudgetLimits");
        }
        if supplied.get("PlannedBudgetLimits").is_some() {
            fields.remove("BudgetLimit");
        }
        fields.extend(supplied.as_object().ok_or(Fault::Invalid)?.clone());
        (seq, generation, doc)
    };
    doc["LastUpdatedTime"] = json!(ctx.now);
    let bytes = evaluate(tx, &mut doc, ctx.now, allow)?;
    let text = serde_json::to_string(&doc)?;
    if text.len() > 65536 {
        return Err(Fault::Limit);
    }
    if create {
        let next = seq.checked_add(1).ok_or(Fault::Storage)?;
        let generation = if bytes.is_some() { 2 } else { 1 };
        if tx.execute(
            "UPDATE aws_catalog_sequence SET next=? WHERE id=1 AND next=?",
            params![next,seq],
        )? != 1 || tx.execute(
            "INSERT INTO aws_catalog_resources VALUES('budgets','aws-global','budget','',?,?,?,?,?,?,?)",
            params![name,name,arn,text,serde_json::to_string(&tags)?,seq,generation],
        )? != 1 {return Err(Fault::Storage)}
    } else if tx.execute(
        "UPDATE aws_catalog_resources SET document=?,generation=generation+1
         WHERE arn=? AND seq=? AND generation=?",
        params![text, arn, seq, generation],
    )? != 1
    {
        return Err(Fault::Storage);
    }
    if let Some(n) = bytes {
        let period = ctx.now.get(..7).ok_or(Fault::Storage)?;
        let state = format!(
            r#"{{"Notifications":null,"Actions":null,"Notices":null,"NextEvent":0,"Period":"{period}","Bytes":{n}}}"#
        );
        if tx.execute(
            "INSERT INTO aws_budget_runtime VALUES(?,?,?)
             ON CONFLICT(budget_arn) DO UPDATE SET document=excluded.document
             WHERE budget_seq=excluded.budget_seq",
            params![arn, seq, state],
        )? != 1
        {
            return Err(Fault::Storage);
        }
    }
    let size:i64=tx.query_row(
        "SELECT (SELECT coalesce(sum(length(document)+length(tags)),0) FROM aws_catalog_resources)
         + (SELECT coalesce(sum(length(CAST(description AS BLOB))+200),0) FROM aws_ec2_prefix_list_entries)",
        [],|r|r.get(0),
    )?;
    if size > 32 << 20 {
        return Err(Fault::Limit);
    }
    Ok(json!({}))
}
