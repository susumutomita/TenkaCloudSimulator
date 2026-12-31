//! Workload review operations. The catalog projects summaries to the official output shapes.
use super::super::{ANSWERS, REVIEW, REVIEWS, REVISE};
use super::{
    Answer, Context, Fault, Result, Review, Snapshot, Workload, encode, lenses, one, paginate,
    reviews,
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::Deserialize;
use serde_json::{Value, json};
use std::collections::BTreeMap;

#[path = "../../../rules/src/aws/wellarchitected/answer.rs"]
mod answer;

#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Edit {
    selected_choices: Option<Vec<String>>,
    is_applicable: Option<bool>,
    reason: Option<String>,
    notes: Option<String>,
}

impl Review {
    fn summary(&self) -> Result<Value> {
        let mut total = BTreeMap::new();
        let mut pillars = Vec::new();
        for pillar in &self.lens.pillars {
            let mut counts = BTreeMap::new();
            for q in &pillar.questions {
                let risk = lenses::risk(q, self.answers.get(&q.id))?;
                *counts.entry(risk).or_insert(0usize) += 1;
                *total.entry(risk).or_insert(0usize) += 1;
            }
            pillars.push(json!({
                "PillarId":pillar.id,"PillarName":pillar.name,"RiskCounts":counts
            }));
        }
        Ok(json!({
            "LensAlias":self.arn,"LensArn":self.arn,"LensVersion":self.version,
            "LensName":self.lens.name,"LensStatus":"CURRENT","UpdatedAt":self.updated,
            "RiskCounts":total,"PillarReviewSummaries":pillars
        }))
    }

    fn edit(&mut self, id: &str, input: &Value) -> Result<()> {
        let question = self
            .lens
            .pillars
            .iter()
            .flat_map(|p| &p.questions)
            .find(|q| q.id == id)
            .ok_or(Fault::Missing)?;
        if input.get("ChoiceUpdates").is_some() {
            return Err(Fault::Invalid);
        }
        let edit: Edit = serde_json::from_value(input.clone()).map_err(|_| Fault::Invalid)?;
        let a = self.answers.entry(id.to_owned()).or_insert_with(|| Answer {
            selected: None,
            notes: String::new(),
            applicable: true,
            reason: String::new(),
        });
        let current = answer::State {
            selected: a.selected.take(),
            applicable: a.applicable,
            reason: std::mem::take(&mut a.reason),
        };
        let next = current
            .revise(
                question.choices.iter().map(|c| c.id.as_str()),
                edit.selected_choices,
                edit.is_applicable,
                edit.reason,
            )
            .ok_or(Fault::Invalid)?;
        a.selected = next.selected;
        a.applicable = next.applicable;
        a.reason = next.reason;
        if let Some(notes) = edit.notes {
            a.notes = notes;
        }
        Ok(())
    }

    fn persist(&self, tx: &Transaction<'_>, ctx: &Context<'_>, w: &mut Workload) -> Result<()> {
        let raw = encode(&self.answers)?;
        if raw.len() > 64 * 1024 {
            return Err(Fault::Limit);
        }
        one(tx.execute(
            "UPDATE aws_wa_reviews SET answers=?,updated=? WHERE workload=? AND lens=?",
            params![raw, ctx.now_rfc3339, w.arn, self.arn],
        )?)?;
        lenses::refresh(tx, ctx, w)?;
        // Verify after the workload write, which may itself trigger changes to reviews.
        let saved: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM aws_wa_reviews
             WHERE workload=? AND lens=? AND answers=? AND updated=?)",
            params![w.arn, self.arn, raw, ctx.now_rfc3339],
            |row| row.get(0),
        )?;
        if !saved {
            return Err(Fault::Storage);
        }
        Ok(())
    }
}

pub(in super::super) fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    w: &mut Workload,
    op: &str,
    id: &str,
    input: &Value,
) -> Result<Value> {
    if op == REVISE && input.get("MilestoneNumber").is_some() {
        return Err(Fault::Invalid);
    }
    let mut out = json!({"WorkloadId":id});
    let mut candidates = if let Some(number) = input.get("MilestoneNumber") {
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
    if op == REVIEWS {
        let items = candidates
            .iter()
            .map(Review::summary)
            .collect::<Result<_>>()?;
        let page = paginate(ctx, op, input, items, &mut out)?;
        out["LensReviewSummaries"] = Value::Array(page);
        return Ok(out);
    }
    let alias = input["LensAlias"].as_str().ok_or(Fault::Invalid)?;
    let review = candidates
        .iter_mut()
        .find(|r| r.arn == alias)
        .ok_or(Fault::Missing)?;
    if op == REVIEW {
        out["LensReview"] = review.summary()?;
        return Ok(out);
    }
    out["LensAlias"] = json!(alias);
    out["LensArn"] = json!(alias);
    if op == ANSWERS {
        if input.get("QuestionPriority").is_some() {
            return Err(Fault::Invalid);
        }
        let filter = input["PillarId"].as_str().unwrap_or_default();
        let mut items = Vec::new();
        for pillar in &review.lens.pillars {
            if filter.is_empty() || pillar.id == filter {
                for question in &pillar.questions {
                    items.push(review.answer(&question.id)?);
                }
            }
        }
        let page = paginate(ctx, op, input, items, &mut out)?;
        out["AnswerSummaries"] = Value::Array(page);
    } else {
        let question = input["QuestionId"].as_str().ok_or(Fault::Invalid)?;
        if op == REVISE {
            review.edit(question, input)?;
            review.persist(tx, ctx, w)?;
        }
        out["Answer"] = review.answer(question)?;
    }
    Ok(out)
}
