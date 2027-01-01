//! Recommendations of a campaign: the ranked items of the version that it
//! deploys, the same for every user and without a score.
use super::{invalid, versions::MAX_RANKS};
use serde_json::json;
use tenka_sim_aws_catalog::{
    attach::{self, Checked, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    personalize::require_row,
    project::Projection,
    raw::Raw,
    references::Result,
};

const DEFAULT_RESULTS: i64 = 25;

fn wanted(input: &Fields) -> Option<i64> {
    match input.get("numResults") {
        Some(Raw::Number(number)) => number.parse().ok(),
        _ => None,
    }
}

/// Refuse what a plain count cannot apply, before anything is read.
pub fn check(input: &mut Fields) -> Checked {
    if input.contains_key("recommenderArn") {
        return Err(invalid(
            "Recommenders are not supported by the simulator; use a campaignArn.",
        ));
    }
    if text(input, "campaignArn").is_empty() {
        return Err(invalid("campaignArn is required."));
    }
    for member in [
        "filterArn",
        "filterValues",
        "promotions",
        "metadataColumns",
        "context",
    ] {
        if input.contains_key(member) {
            return Err(invalid(format!(
                "{member} is not supported by the simulator: Popularity-Count recommendations are returned unfiltered."
            )));
        }
    }
    if text(input, "userId").is_empty() {
        return Err(invalid(
            "userId is required for a campaign of the USER_PERSONALIZATION recipe type.",
        ));
    }
    if wanted(input).is_some_and(|wanted| wanted > MAX_RANKS) {
        return Err(invalid(format!("numResults must be at most {MAX_RANKS}.")));
    }
    Ok(())
}

pub fn recommend(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "campaignArn");
    q.auth.authorize(arn)?;
    let campaign = require_row(q.db, &q.call.region, "campaign", arn)?;
    let items =
        q.db.prepare(
            "SELECT item_id FROM aws_personalize_rankings WHERE version=? ORDER BY rank LIMIT ?",
        )?
        .query_map(
            (
                text(&campaign.document, "solutionVersionArn"),
                wanted(q.input).unwrap_or(DEFAULT_RESULTS),
            ),
            |row| Ok(json!({"itemId": row.get::<_, String>(0)?})),
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let id = attach::issue(q, "uuid")?;
    attach::reply(
        q,
        &json!({"itemList": items, "recommendationId": format!("RID-{id}")}),
    )
}
