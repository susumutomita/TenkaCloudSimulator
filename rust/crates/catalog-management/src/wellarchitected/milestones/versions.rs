//! Custom lenses: import a draft, publish its only version, read and delete.
use super::super::{IMPORT, LENSES};
use super::{
    Context, Fault, Lens, Question, Result, budget, fingerprint, lenses, one, paginate, remember,
    replayed,
};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde_json::{Value, json};
use std::collections::{BTreeMap, BTreeSet};

const COLUMNS: &str = "arn,spec,version,tags,created,updated";

struct Stored {
    arn: String,
    spec: String,
    version: String,
    tags: String,
    created: String,
    updated: String,
}
impl Stored {
    fn read(row: &Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            arn: row.get(0)?,
            spec: row.get(1)?,
            version: row.get(2)?,
            tags: row.get(3)?,
            created: row.get(4)?,
            updated: row.get(5)?,
        })
    }
    fn status(&self) -> &'static str {
        if self.version.is_empty() {
            "DRAFT"
        } else {
            "PUBLISHED"
        }
    }
    fn view(&self, account: &str) -> Result<Value> {
        let lens: Lens = serde_json::from_str(&self.spec)?;
        let tags: BTreeMap<String, String> = serde_json::from_str(&self.tags)?;
        let mut view = json!({
            "LensArn":self.arn,"LensAlias":self.arn,"Name":lens.name,"LensName":lens.name,
            "Description":lens.description,"Owner":account,"Tags":tags,
            "LensType":"CUSTOM_SELF","CreatedAt":self.created,"UpdatedAt":self.updated
        });
        if !self.version.is_empty() {
            view["LensVersion"] = json!(self.version);
            view["LensStatus"] = json!("CURRENT");
        }
        Ok(view)
    }
}

pub(in super::super) fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    op: &str,
    input: &Value,
    id: &str,
) -> Result<Value> {
    let token = input["ClientRequestToken"]
        .as_str()
        .filter(|token| !token.is_empty());
    let mut request = input.clone();
    if let Some(fields) = request.as_object_mut() {
        fields.remove("ClientRequestToken");
    }
    let hash = fingerprint(&request)?;
    if let Some(token) = token
        && let Some(result) = replayed(tx, ctx, op, token, &hash)?
    {
        return Ok(result);
    }
    let out = run(tx, ctx, op, input, id)?;
    if let Some(token) = token {
        remember(tx, ctx, op, token, &hash, &out)?;
    }
    if !matches!(op, "GetLens" | LENSES) {
        budget(tx)?;
    }
    Ok(out)
}

fn run(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    op: &str,
    input: &Value,
    id: &str,
) -> Result<Value> {
    let given = |member: &str| input[member].as_str().unwrap_or_default();
    let own = format!(
        "arn:aws:wellarchitected:{}:{}:lens/",
        ctx.region, ctx.account
    );
    let arn = given("LensAlias");
    match op {
        IMPORT => {
            if !arn.is_empty() {
                return refused(
                    "invalid",
                    "This local profile imports new custom lenses and publishes their first version.",
                );
            }
            return import(tx, ctx, input, format!("{own}{id}"));
        }
        LENSES => {
            let mut rows = tx.prepare(&format!(
                "SELECT {COLUMNS} FROM aws_wa_lenses WHERE region=? ORDER BY arn"
            ))?;
            let found = rows
                .query_map([ctx.region], Stored::read)?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            let (status, kind, name) = (given("LensStatus"), given("LensType"), given("LensName"));
            let mut items = Vec::new();
            for lens in found {
                let view = lens.view(ctx.account)?;
                if (matches!(status, "" | "ALL") || status == lens.status())
                    && matches!(kind, "" | "CUSTOM_SELF")
                    && (name.is_empty() || view["LensName"] == name)
                {
                    items.push(view);
                }
            }
            let mut out = json!({});
            out["LensSummaries"] = Value::Array(paginate(ctx, op, input, items, &mut out)?);
            return Ok(out);
        }
        _ => {}
    }
    if !arn.strip_prefix(&own).is_some_and(|id| {
        id.len() == 32
            && id
                .bytes()
                .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
    }) {
        return refused(
            "notfound",
            "The custom lens ARN is outside this account or region.",
        );
    }
    let lens = tx
        .query_row(
            &format!("SELECT {COLUMNS} FROM aws_wa_lenses WHERE arn=?"),
            [arn],
            Stored::read,
        )
        .optional()?
        .ok_or(Fault::Refused(
            "notfound",
            "The custom lens does not exist.",
        ))?;
    match op {
        "GetLens" => {
            let version = given("LensVersion");
            if !version.is_empty() && version != lens.version {
                return refused("notfound", "That version of this lens does not exist.");
            }
            Ok(json!({"Lens":lens.view(ctx.account)?}))
        }
        "CreateLensVersion" => publish(tx, ctx, &lens, given("LensVersion")),
        "DeleteLens" => {
            let status = given("LensStatus");
            if status != "ALL" && status != lens.status() {
                return refused("notfound", "The lens has no version in that status.");
            }
            let used: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM aws_wa_reviews WHERE lens=?)",
                [arn],
                |r| r.get(0),
            )?;
            if used {
                return refused(
                    "conflict",
                    "Disassociate the custom lens from its current workloads before deletion.",
                );
            }
            one(tx.execute("DELETE FROM aws_wa_lenses WHERE arn=?", [arn])?)?;
            Ok(json!({}))
        }
        _ => Err(Fault::Unsupported),
    }
}

fn publish(tx: &Transaction<'_>, ctx: &Context<'_>, lens: &Stored, version: &str) -> Result<Value> {
    if !(1..=32).contains(&version.len())
        || !version
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'.')
    {
        return refused(
            "invalid",
            "Use 1–32 alphanumerics or periods for the version.",
        );
    }
    if !lens.version.is_empty() {
        return refused(
            "conflict",
            "The local lens already has its published version.",
        );
    }
    one(tx.execute(
        "UPDATE aws_wa_lenses SET version=?,updated=? WHERE arn=? AND version=''",
        params![version, ctx.now_rfc3339, lens.arn],
    )?)?;
    Ok(json!({"LensArn":lens.arn,"LensVersion":version}))
}

fn import(tx: &Transaction<'_>, ctx: &Context<'_>, input: &Value, arn: String) -> Result<Value> {
    let raw = input["JSONString"].as_str().unwrap_or_default();
    validate(raw)?;
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_wa_lenses WHERE region=?",
        [ctx.region],
        |r| r.get(0),
    )?;
    if count >= 100 {
        return refused("limit", "The local region already has 100 custom lenses.");
    }
    let tags = match input.get("Tags") {
        Some(tags) => super::encode(tags)?,
        None => "{}".into(),
    };
    let now = ctx.now_rfc3339;
    one(tx.execute(
        "INSERT INTO aws_wa_lenses(arn,region,spec,version,tags,created,updated) VALUES(?,?,?,'',?,?,?)",
        params![arn, ctx.region, raw, tags, now, now],
    )?)?;
    Ok(json!({"LensArn":arn,"Status":"COMPLETE"}))
}

fn refused<T>(kind: &'static str, message: &'static str) -> Result<T> {
    Err(Fault::Refused(kind, message))
}

fn text(value: &str, maximum: usize) -> bool {
    !value.trim().is_empty() && value.chars().count() <= maximum
}

fn distinct<'a>(seen: &mut BTreeSet<&'a str>, id: &'a str) -> bool {
    (3..=128).contains(&id.len())
        && id.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
        && seen.insert(id)
}

/// The lens formats that this profile can evaluate. Nothing else is stored.
fn validate(raw: &str) -> Result<()> {
    if raw.len() > 32 * 1024 {
        return refused(
            "invalid",
            "A local lens must be valid UTF-8 and at most 32 KiB.",
        );
    }
    let lens: Lens = serde_json::from_str(raw).map_err(|error| {
        Fault::Refused(
            "invalid",
            if error.is_data() {
                "Use the supported fields of custom lens schema 2021-11-01."
            } else {
                "The lens JSON is invalid or ambiguous."
            },
        )
    })?;
    if lens.schema_version != "2021-11-01"
        || !text(&lens.name, 128)
        || !text(&lens.description, 2048)
        || !(1..=10).contains(&lens.pillars.len())
    {
        return refused(
            "invalid",
            "Supply a named 2021-11-01 lens with a description and 1–10 pillars.",
        );
    }
    let (mut pillars, mut questions) = (BTreeSet::new(), BTreeSet::new());
    for pillar in &lens.pillars {
        if !distinct(&mut pillars, &pillar.id)
            || pillar.id.len() > 64
            || !text(&pillar.name, 128)
            || !(1..=20).contains(&pillar.questions.len())
        {
            return refused(
                "invalid",
                "Each local pillar needs a distinct ID of 3–64 characters, a name, and 1–20 questions.",
            );
        }
        for question in &pillar.questions {
            if !distinct(&mut questions, &question.id)
                || !text(&question.title, 128)
                || !text(&question.description, 2048)
                || !(1..=15).contains(&question.choices.len())
            {
                return refused(
                    "invalid",
                    "Each question needs a distinct ID, title, description and 1–15 choices.",
                );
            }
            choices(question)?;
            rules(question)?;
        }
    }
    Ok(())
}

fn choices(question: &Question) -> Result<()> {
    let mut seen = BTreeSet::new();
    let mut none = 0;
    for choice in &question.choices {
        let last = choice.id.ends_with("_no");
        none += usize::from(last);
        let planned = match &choice.improvement_plan {
            Some(plan) => text(&plan.display_text, 2048),
            None => last,
        };
        if !distinct(&mut seen, &choice.id) || !text(&choice.title, 128) || !planned || none > 1 {
            return refused(
                "invalid",
                "Supply distinct choices and text improvement plans; only one none-of-these choice is permitted.",
            );
        }
    }
    Ok(())
}

fn rules(question: &Question) -> Result<()> {
    let rules = &question.risk_rules;
    if !(1..=3).contains(&rules.len()) {
        return refused(
            "invalid",
            "Supply 1–3 ordered risk rules ending in default.",
        );
    }
    let mut levels = BTreeSet::new();
    for (at, rule) in rules.iter().enumerate() {
        let known = matches!(rule.risk.as_str(), "HIGH_RISK" | "MEDIUM_RISK" | "NO_RISK");
        let default = rule.condition == "default";
        if !known || !levels.insert(&rule.risk) || default != (at == rules.len() - 1) {
            return refused(
                "invalid",
                "Each risk level must be unique, with a final default.",
            );
        }
        if !default {
            lenses::condition(&rule.condition, question)?;
        }
    }
    Ok(())
}
