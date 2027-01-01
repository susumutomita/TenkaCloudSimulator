//! Move current answers independently of immutable milestone snapshots.
use super::{Answer, Context, Fault, Question, Result, Workload, budget, one, reviews};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::{BTreeMap, BTreeSet};

struct Transfer<'a> {
    lens: &'a str,
    answers: String,
    updated: String,
}
impl<'a> Transfer<'a> {
    fn apply(
        tx: &Transaction<'_>,
        ctx: &Context<'_>,
        workload: &str,
        lens: &'a str,
        detach: bool,
    ) -> Result<Self> {
        let key = params![workload, lens];
        let (answers, updated) = if detach {
            let pair: (String, String) = tx.query_row(
                "SELECT answers,updated FROM aws_wa_reviews WHERE workload=? AND lens=?",
                key,
                |r| Ok((r.get(0)?, r.get(1)?)),
            )?;
            one(tx.execute("INSERT INTO aws_wa_detached_reviews(workload,lens,answers,updated) VALUES(?,?,?,?)",params![workload,lens,pair.0,pair.1])?)?;
            one(tx.execute(
                "DELETE FROM aws_wa_reviews WHERE workload=? AND lens=?",
                key,
            )?)?;
            pair
        } else {
            let version: String = tx
                .query_row(
                    "SELECT version FROM aws_wa_lenses WHERE arn=? AND region=?",
                    params![lens, ctx.region],
                    |r| r.get(0),
                )
                .optional()?
                .ok_or(Fault::Missing)?;
            if version.is_empty() {
                return Err(Fault::Conflict);
            }
            let prior:Option<(String,String)>=tx.query_row("SELECT answers,updated FROM aws_wa_detached_reviews WHERE workload=? AND lens=?",key,|r|Ok((r.get(0)?,r.get(1)?))).optional()?;
            let pair = if let Some(saved) = prior {
                one(tx.execute(
                    "DELETE FROM aws_wa_detached_reviews WHERE workload=? AND lens=?",
                    key,
                )?)?;
                saved
            } else {
                ("{}".to_owned(), ctx.now_rfc3339.to_owned())
            };
            one(tx.execute(
                "INSERT INTO aws_wa_reviews(workload,lens,answers,updated) VALUES(?,?,?,?)",
                params![workload, lens, pair.0, pair.1],
            )?)?;
            pair
        };
        Ok(Self {
            lens,
            answers,
            updated,
        })
    }
    fn verify(&self, tx: &Transaction<'_>, workload: &str, detach: bool) -> Result<()> {
        let sql = if detach {
            "SELECT EXISTS(SELECT 1 FROM aws_wa_detached_reviews WHERE workload=?1 AND lens=?2 AND answers=?3 AND updated=?4)
             AND NOT EXISTS(SELECT 1 FROM aws_wa_reviews WHERE workload=?1 AND lens=?2)"
        } else {
            "SELECT EXISTS(SELECT 1 FROM aws_wa_reviews WHERE workload=?1 AND lens=?2 AND answers=?3 AND updated=?4)
             AND NOT EXISTS(SELECT 1 FROM aws_wa_detached_reviews WHERE workload=?1 AND lens=?2)"
        };
        let ok: bool = tx.query_row(
            sql,
            params![workload, self.lens, self.answers, self.updated],
            |r| r.get(0),
        )?;
        if !ok {
            return Err(Fault::Storage);
        }
        Ok(())
    }
}

pub(in super::super) fn change(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    w: &mut Workload,
    input: &Value,
    detach: bool,
) -> Result<Value> {
    let requested = input["LensAliases"]
        .as_array()
        .filter(|v| !v.is_empty())
        .ok_or(Fault::Invalid)?;
    let prefix = format!(
        "arn:aws:wellarchitected:{}:{}:lens/",
        ctx.region, ctx.account
    );
    let mut seen = BTreeSet::new();
    let mut transfers = Vec::new();
    let mut aliases: Vec<String> = serde_json::from_value(w.doc["Lenses"].clone())?;
    for item in requested {
        let lens = item.as_str().ok_or(Fault::Invalid)?;
        if !seen.insert(lens) {
            return Err(Fault::Invalid);
        }
        if !lens.strip_prefix(&prefix).is_some_and(|s| {
            s.len() == 32
                && s.bytes()
                    .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
        }) {
            return Err(Fault::Missing);
        }
        if detach {
            if !aliases.iter().any(|a| a == lens) {
                return Err(Fault::Missing);
            }
            aliases.retain(|a| a != lens);
        } else if !aliases.iter().any(|a| a == lens) {
            aliases.push(lens.to_owned());
        }
        transfers.push(Transfer::apply(tx, ctx, &w.arn, lens, detach)?);
    }
    if aliases.len() > 20 {
        return Err(Fault::Limit);
    }
    w.doc["Lenses"] = json!(aliases);
    refresh(tx, ctx, w)?;
    for t in transfers {
        t.verify(tx, &w.arn, detach)?
    }
    Ok(json!({}))
}

pub(super) fn refresh(tx: &Transaction<'_>, ctx: &Context<'_>, w: &mut Workload) -> Result<()> {
    let aliases = w.doc["Lenses"].as_array().ok_or(Fault::Storage)?;
    let active = reviews(tx, w)?;
    // Public aliases have no local review. Never present partial totals.
    if !aliases.is_empty() && aliases.len() == active.len() {
        let mut counts = BTreeMap::new();
        for review in active {
            for pillar in review.lens.pillars {
                for question in pillar.questions {
                    let verdict = risk(&question, review.answers.get(&question.id))?;
                    *counts.entry(verdict).or_insert(0usize) += 1;
                }
            }
        }
        w.doc["RiskCounts"] = json!(counts);
    } else {
        w.doc
            .as_object_mut()
            .ok_or(Fault::Storage)?
            .remove("RiskCounts");
    }
    w.doc["UpdatedAt"] = json!(ctx.now_rfc3339);
    w.save(tx, ctx, &w.name)?;
    budget(tx)
}

pub(super) fn risk(q: &Question, answer: Option<&Answer>) -> Result<&'static str> {
    if answer.is_some_and(|a| !a.applicable) {
        return Ok("NOT_APPLICABLE");
    }
    let Some(selected) = answer
        .and_then(|a| a.selected.as_ref())
        .filter(|s| !s.is_empty())
    else {
        return Ok("UNANSWERED");
    };
    for rule in &q.risk_rules {
        if rule.condition == "default" || Expression::matches(&rule.condition, q, selected)? {
            return match rule.risk.as_str() {
                "HIGH_RISK" => Ok("HIGH"),
                "MEDIUM_RISK" => Ok("MEDIUM"),
                "NO_RISK" => Ok("NONE"),
                _ => Err(Fault::Storage),
            };
        }
    }
    Err(Fault::Storage)
}

/// Refuse a condition that no answer of this question could decide.
pub(super) fn condition(text: &str, question: &Question) -> Result<()> {
    Expression::matches(text, question, &[]).map_err(|_| {
        Fault::Refused(
            "invalid",
            "Use a risk condition of at most 512 bytes and 16 nested expressions over the choices of this question.",
        )
    })?;
    Ok(())
}

// Same bounded grammar as Go waCondition. Parse both sides even when
// the left value already determines the result.
struct Expression<'a> {
    text: &'a str,
    question: &'a Question,
    selected: &'a [String],
}
impl<'a> Expression<'a> {
    fn matches(text: &'a str, question: &'a Question, selected: &'a [String]) -> Result<bool> {
        if text.len() > 512 {
            return Err(Fault::Invalid);
        }
        let mut p = Self {
            text,
            question,
            selected,
        };
        let result = p.or(0)?;
        if !p.text.trim().is_empty() {
            return Err(Fault::Invalid);
        }
        Ok(result)
    }
    fn take(&mut self, token: &str) -> bool {
        self.text = self.text.trim_start();
        if let Some(rest) = self.text.strip_prefix(token) {
            self.text = rest;
            true
        } else {
            false
        }
    }
    fn or(&mut self, depth: u8) -> Result<bool> {
        let mut v = self.and(depth)?;
        while self.take("||") {
            v |= self.and(depth)?
        }
        Ok(v)
    }
    fn and(&mut self, depth: u8) -> Result<bool> {
        let mut v = self.atom(depth)?;
        while self.take("&&") {
            v &= self.atom(depth)?
        }
        Ok(v)
    }
    fn atom(&mut self, depth: u8) -> Result<bool> {
        if depth > 16 {
            return Err(Fault::Invalid);
        }
        if self.take("!") {
            return Ok(!self.atom(depth + 1)?);
        }
        if self.take("(") {
            let v = self.or(depth + 1)?;
            if !self.take(")") {
                return Err(Fault::Invalid);
            }
            return Ok(v);
        }
        let n = self
            .text
            .bytes()
            .take_while(|b| b.is_ascii_alphanumeric() || *b == b'_')
            .count();
        let (id, rest) = self.text.split_at(n);
        if n == 0 || !self.question.choices.iter().any(|c| c.id == id) {
            return Err(Fault::Invalid);
        }
        self.text = rest;
        Ok(self.selected.iter().any(|s| s == id))
    }
}
