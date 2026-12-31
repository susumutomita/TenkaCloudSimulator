use super::{CREATE, Context, Fault, LIST, Result, Workload, encode, fingerprint, hex, one};
use hmac::{Hmac, KeyInit, Mac};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use sha2::Sha256;

// A lens is stored as the original import JSON. Milestones use the
// canonical Go struct field order regardless of whitespace or key order.
use serde::{Deserialize, Serialize};
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Lens {
    schema_version: String,
    name: String,
    description: String,
    pillars: Vec<Pillar>,
}
#[derive(Serialize, Deserialize)]
struct Pillar {
    id: String,
    name: String,
    questions: Vec<Question>,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Question {
    id: String,
    title: String,
    description: String,
    choices: Vec<Choice>,
    risk_rules: Vec<RiskRule>,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Choice {
    id: String,
    title: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    improvement_plan: Option<Plan>,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Plan {
    display_text: String,
}
#[derive(Serialize, Deserialize)]
struct RiskRule {
    condition: String,
    risk: String,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Answer {
    selected: Option<Vec<String>>,
    notes: String,
    applicable: bool,
    reason: String,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Review {
    #[serde(rename = "ARN")]
    arn: String,
    version: String,
    updated: String,
    lens: Lens,
    answers: std::collections::BTreeMap<String, Answer>,
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Snapshot {
    workload: Value,
    reviews: Vec<Review>,
}

#[path = "wellarchitected_lenses.rs"]
pub(super) mod lenses;
fn reviews(tx: &Transaction<'_>, w: &Workload) -> Result<Vec<Review>> {
    let mut q = tx.prepare(
        "SELECT r.lens,l.version,l.spec,r.answers,r.updated FROM aws_wa_reviews r
        JOIN aws_wa_lenses l ON l.arn=r.lens WHERE r.workload=? ORDER BY r.lens",
    )?;
    let mut rows = q.query([&w.arn])?;
    let mut reviews = Vec::new();
    while let Some(r) = rows.next()? {
        let arn: String = r.get(0)?;
        let version: String = r.get(1)?;
        let spec: String = r.get(2)?;
        let answers: String = r.get(3)?;
        let updated: String = r.get(4)?;
        if version.is_empty() {
            return Err(Fault::Storage);
        }
        reviews.push(Review {
            arn,
            version,
            updated,
            lens: serde_json::from_str(&spec)?,
            answers: serde_json::from_str(&answers)?,
        });
    }
    Ok(reviews)
}
fn snapshot(tx: &Transaction<'_>, w: &Workload) -> Result<String> {
    let reviews = reviews(tx, w)?;
    if reviews.is_empty() {
        return Err(Fault::Conflict);
    }
    let text = encode(&Snapshot {
        workload: w.view()?,
        reviews,
    })?;
    if text.len() > 512 * 1024 {
        return Err(Fault::Limit);
    }
    Ok(text)
}
pub(super) fn create(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    input: &Value,
    id: &str,
    arn: String,
) -> Result<Value> {
    let name = input["MilestoneName"]
        .as_str()
        .filter(|s| (3..=100).contains(&s.chars().count()))
        .ok_or(Fault::Invalid)?;
    let token = input["ClientRequestToken"]
        .as_str()
        .filter(|s| (1..=2048).contains(&s.chars().count()))
        .ok_or(Fault::Invalid)?;
    let hash = fingerprint(&json!({"WorkloadId":id,"MilestoneName":name}))?;
    let cutoff = ctx.now_seconds.saturating_sub(86400);
    let saved:Option<(String,String)>=tx.query_row("SELECT fingerprint,result FROM aws_wa_tokens WHERE region=? AND operation=? AND token=? AND created>?",
      params![ctx.region,CREATE,token,cutoff],|r|Ok((r.get(0)?,r.get(1)?))).optional()?;
    if let Some((prior, result)) = saved {
        if prior != hash {
            return Err(Fault::Conflict);
        }
        return Ok(serde_json::from_str(&result)?);
    }
    let w = Workload::load(tx, ctx.region, id, arn)?;
    let data = snapshot(tx, &w)?;
    let (last,dup):(i64,i64)=tx.query_row("SELECT coalesce(max(number),0),count(CASE WHEN name=? THEN 1 END) FROM aws_wa_milestones WHERE workload=?",params![name,w.arn],|r|Ok((r.get(0)?,r.get(1)?)))?;
    if dup != 0 {
        return Err(Fault::Conflict);
    }
    if last >= 100 {
        return Err(Fault::Limit);
    }
    let number = last + 1;
    let row = params![w.arn, number, name, ctx.now_rfc3339, data];
    one(tx.execute(
        "INSERT INTO aws_wa_milestones(workload,number,name,recorded,snapshot) VALUES(?,?,?,?,?)",
        row,
    )?)?;
    let out = json!({"WorkloadId":id,"MilestoneNumber":number});
    tx.execute("DELETE FROM aws_wa_tokens WHERE created<=?", [cutoff])?;
    let n: i64 = tx.query_row("SELECT count(*) FROM aws_wa_tokens", [], |r| r.get(0))?;
    if n >= 10000 {
        return Err(Fault::Limit);
    }
    let result = encode(&out)?;
    let replay = params![ctx.region, CREATE, token, hash, result, ctx.now_seconds];
    one(tx.execute("INSERT INTO aws_wa_tokens(region,operation,token,fingerprint,result,created) VALUES(?,?,?,?,?,?)",replay)?)?;
    budget(tx)?;
    let stored:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_wa_milestones WHERE workload=? AND number=? AND name=? AND recorded=? AND snapshot=?)",row,|r|r.get(0))?;
    let replayable:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_wa_tokens WHERE region=? AND operation=? AND token=? AND fingerprint=? AND result=? AND created=?)",replay,|r|r.get(0))?;
    if !stored || !replayable {
        return Err(Fault::Storage);
    }
    Ok(out)
}
pub(super) fn get(tx: &Transaction<'_>, arn: &str, id: &str, input: &Value) -> Result<Value> {
    let n = input["MilestoneNumber"]
        .as_i64()
        .filter(|n| (1..=100).contains(n))
        .ok_or(Fault::Invalid)?;
    let (name,at,raw):(String,String,String)=tx.query_row("SELECT name,recorded,json_extract(snapshot,'$.Workload') FROM aws_wa_milestones WHERE workload=? AND number=?",params![arn,n],|r|Ok((r.get(0)?,r.get(1)?,r.get(2)?))).optional()?.ok_or(Fault::Missing)?;
    let doc: Value = serde_json::from_str(&raw)?;
    Ok(
        json!({"WorkloadId":id,"Milestone":{"MilestoneNumber":n,"MilestoneName":name,"RecordedAt":at,"Workload":doc}}),
    )
}

fn page_mac(ctx: &Context<'_>, sum: &str, n: usize) -> Result<Hmac<Sha256>> {
    let mut mac = Hmac::<Sha256>::new_from_slice(ctx.page_key).map_err(|_| Fault::Storage)?;
    mac.update(format!("wellarchitected:{sum}:{n}").as_bytes());
    Ok(mac)
}
fn offset(ctx: &Context<'_>, sum: &str, count: usize, token: &Value) -> Result<usize> {
    let (index, tag) = token
        .as_str()
        .and_then(|s| s.split_once('.'))
        .ok_or(Fault::Invalid)?;
    let n = index.parse::<usize>().map_err(|_| Fault::Invalid)?;
    if n == 0
        || n >= count
        || index != n.to_string()
        || tag.len() != 32
        || !tag
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
    {
        return Err(Fault::Invalid);
    }
    let mut bytes = [0u8; 16];
    for (i, b) in bytes.iter_mut().enumerate() {
        *b = u8::from_str_radix(&tag[i * 2..i * 2 + 2], 16).map_err(|_| Fault::Invalid)?;
    }
    page_mac(ctx, sum, n)?
        .verify_truncated_left(&bytes)
        .map_err(|_| Fault::Invalid)?;
    Ok(n)
}
pub(super) fn list(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    arn: &str,
    id: &str,
    input: &Value,
) -> Result<Value> {
    let limit = input.get("MaxResults").map_or(Ok(50), |v| {
        v.as_u64()
            .filter(|n| (1..=50).contains(n))
            .ok_or(Fault::Invalid)
    })? as usize;
    let mut q=tx.prepare("SELECT number,name,recorded,json_extract(snapshot,'$.Workload') FROM aws_wa_milestones WHERE workload=? ORDER BY number")?;
    let mut rows = q.query([arn])?;
    let mut items = Vec::new();
    while let Some(r) = rows.next()? {
        let doc: Value = serde_json::from_str(&r.get::<_, String>(3)?)?;
        items.push(json!({"MilestoneNumber":r.get::<_,i64>(0)?,"MilestoneName":r.get::<_,String>(1)?,"RecordedAt":r.get::<_,String>(2)?,"WorkloadSummary":doc}));
    }
    let sum = fingerprint(
        &json!({"rows":items,"input":fingerprint(&json!({"WorkloadId":id}))?,"op":LIST,"region":ctx.region,"principal":ctx.principal}),
    )?;
    let start = input
        .get("NextToken")
        .map_or(Ok(0), |v| offset(ctx, &sum, items.len(), v))?;
    let end = (start + limit).min(items.len());
    let mut out = json!({"WorkloadId":id});
    if end < items.len() {
        let tag = page_mac(ctx, &sum, end)?.finalize().into_bytes();
        out["NextToken"] = json!(format!("{end}.{}", hex(&tag[..16])));
    }
    let mut page = items.drain(start..end).collect::<Vec<_>>();
    for v in &mut page {
        let doc = v["WorkloadSummary"].as_object_mut().ok_or(Fault::Storage)?;
        doc.retain(|k, _| {
            matches!(
                k.as_str(),
                "ImprovementStatus"
                    | "Lenses"
                    | "Owner"
                    | "PrioritizedRiskCounts"
                    | "Profiles"
                    | "RiskCounts"
                    | "UpdatedAt"
                    | "WorkloadArn"
                    | "WorkloadId"
                    | "WorkloadName"
            )
        });
    }
    out["MilestoneSummaries"] = Value::Array(page);
    Ok(out)
}

fn budget(tx: &Transaction<'_>) -> Result<()> {
    let size:i64=tx.query_row("SELECT (SELECT coalesce(sum(length(CAST(spec AS BLOB))+length(CAST(tags AS BLOB))),0) FROM aws_wa_lenses)
        +(SELECT coalesce(sum(length(CAST(answers AS BLOB))),0) FROM aws_wa_reviews)
        +(SELECT coalesce(sum(length(CAST(answers AS BLOB))),0) FROM aws_wa_detached_reviews)
        +(SELECT coalesce(sum(length(CAST(snapshot AS BLOB))),0) FROM aws_wa_milestones)",[],|r|r.get(0))?;
    if size > 16 * 1024 * 1024 {
        return Err(Fault::Limit);
    }
    Ok(())
}

impl Review {
    fn answer(&self, id: &str) -> Result<Value> {
        let (pillar, question) = self
            .lens
            .pillars
            .iter()
            .find_map(|p| p.questions.iter().find(|q| q.id == id).map(|q| (p, q)))
            .ok_or(Fault::Missing)?;
        let state = self.answers.get(id);
        let risk = lenses::risk(question, state)?;
        let choices: Vec<_> = question
            .choices
            .iter()
            .map(|choice| {
                let mut item = json!({"ChoiceId":choice.id,"Title":choice.title});
                if let Some(plan) = &choice.improvement_plan {
                    item["ImprovementPlan"] = json!({"DisplayText":plan.display_text});
                }
                item
            })
            .collect();
        let selected = state
            .and_then(|a| a.selected.as_deref())
            .unwrap_or_default();
        let mut answer = json!({
            "QuestionId":id,"PillarId":pillar.id,"QuestionTitle":question.title,
            "QuestionDescription":question.description,"Choices":choices,
            "SelectedChoices":selected,"IsApplicable":state.is_none_or(|a|a.applicable),"Risk":risk
        });
        if let Some(a) = state {
            if !a.notes.is_empty() {
                answer["Notes"] = json!(a.notes)
            }
            if !a.reason.is_empty() {
                answer["Reason"] = json!(a.reason)
            }
        }
        Ok(answer)
    }
}

// A historical read must use the saved lens definition as well as the
// saved selections, even after the live review or lens has been removed.
pub(super) fn answer(tx: &Transaction<'_>, w: &Workload, id: &str, input: &Value) -> Result<Value> {
    let alias = input["LensAlias"].as_str().ok_or(Fault::Invalid)?;
    let question = input["QuestionId"].as_str().ok_or(Fault::Invalid)?;
    let mut out = json!({"WorkloadId":id,"LensAlias":alias,"LensArn":alias});
    let candidates = if let Some(number) = input.get("MilestoneNumber") {
        let n = number
            .as_i64()
            .filter(|n| (1..=100).contains(n))
            .ok_or(Fault::Invalid)?;
        let raw: String = tx
            .query_row(
                "SELECT snapshot FROM aws_wa_milestones WHERE workload=? AND number=?",
                params![w.arn, n],
                |r| r.get(0),
            )
            .optional()?
            .ok_or(Fault::Missing)?;
        out["MilestoneNumber"] = json!(n);
        serde_json::from_str::<Snapshot>(&raw)?.reviews
    } else {
        reviews(tx, w)?
    };
    let review = candidates
        .iter()
        .find(|r| r.arn == alias)
        .ok_or(Fault::Missing)?;
    out["Answer"] = review.answer(question)?;
    Ok(out)
}
