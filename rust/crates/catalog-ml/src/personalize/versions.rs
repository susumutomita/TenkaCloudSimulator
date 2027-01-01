//! Solution versions. A training counts, for each item, the users of the
//! interactions, and keeps the items with the most users.
use super::{MODEL, count, limit, row};
use rusqlite::{Transaction, named_params};
use serde_json::json;
use tenka_sim_aws_catalog::{
    admit,
    attach::{self, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    personalize::{RECIPE, require_row, tags},
    project::Projection,
    raw::Raw,
    references::Result,
    store::{read, write},
    value::stamp,
};
use tenka_sim_rules::policy::lower;

/// What AWS needs for a training.
const MIN_INTERACTIONS: i64 = 1000;
const MIN_ACTIVE_USERS: i64 = 25;
const MIN_ACTIVE_PERCENT: i64 = 1;
/// The most items that an answer can show.
pub const MAX_RANKS: i64 = 500;
/// The most versions of one solution here. Not a limit of AWS.
const MAX_VERSIONS: usize = 100;

pub fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = q.input;
    let owner = text(input, "solutionArn");
    let mode = match text(input, "trainingMode") {
        "" => "FULL",
        mode => mode,
    };
    let id = attach::issue(q, "hex:8")?;
    let arn = format!("{owner}/{id}");
    q.auth.authorize(owner)?;
    let mut version = row(&q.call.region, "solutionVersion", &id, &arn);
    version.tags = tags(q, &arn)?;
    let resource = attach::resource(q, &version.kind)?;
    let now = stamp::format(q.env.now);
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut solution = require_row(&tx, &version.region, "solution", owner)?;
    let versions = count(&tx, &version.region, &version.kind, |row| {
        text(&row.document, "solutionArn") == owner
    })?;
    if versions >= MAX_VERSIONS {
        return Err(limit(format!(
            "The simulator keeps at most {MAX_VERSIONS} versions per solution."
        ))
        .into());
    }
    let group = text(&solution.document, "datasetGroupArn");
    let event = text(&solution.document, "eventType");
    let mut document = json!({
        "solutionVersionArn": arn, "solutionArn": owner, "recipeArn": RECIPE,
        "datasetGroupArn": group, "performHPO": false, "performAutoML": false,
        "trainingMode": mode, "trainingType": "MANUAL", "status": "CREATE PENDING",
        "creationDateTime": now, "lastUpdatedDateTime": now,
    });
    let name = text(input, "name");
    if !name.is_empty() {
        document["name"] = name.into();
    }
    if !event.is_empty() {
        document["eventType"] = event.into();
    }
    // The row exists before its ranking rows reference it.
    version.document = attach::document(&document)?;
    admit::insert(&tx, resource, &mut version, None)?;
    let mut summary = json!({
        "solutionVersionArn": arn, "trainingMode": mode, "trainingType": "MANUAL",
        "creationDateTime": now, "lastUpdatedDateTime": now,
    });
    let reason = train(&tx, &version.region, group, event, &arn)?.err();
    for document in [&mut document, &mut summary] {
        document["status"] = match &reason {
            None => "ACTIVE".into(),
            Some(reason) => {
                document["failureReason"] = reason.as_str().into();
                "CREATE FAILED".into()
            }
        };
    }
    version.document = attach::document(&document)?;
    version.generation = 1;
    write::update_row(&tx, &version)?;
    version.generation = 2;
    solution.document.insert(
        "latestSolutionVersion".into(),
        Raw::Object(attach::document(&summary)?),
    );
    write::update_row(&tx, &solution)?;
    mutation::commit(q.call.request, tx)?;
    Ok(out.output(&version)?)
}

/// Store the ranking of a version. The inner error is the reason why the data
/// of the group is not enough.
fn train(
    tx: &Transaction<'_>,
    region: &str,
    group: &str,
    event: &str,
    version: &str,
) -> Result<std::result::Result<(), String>> {
    let datasets = read::list(tx, MODEL, region, "dataset", "")?
        .into_iter()
        .filter(|row| {
            text(&row.document, "datasetGroupArn") == group
                && lower(text(&row.document, "datasetType")) == "interactions"
        })
        .collect::<Vec<_>>();
    let dataset = match datasets.as_slice() {
        [dataset] => &dataset.arn,
        [] => return Ok(Err("The dataset group has no Interactions dataset.".into())),
        _ => {
            return Ok(Err(
                "The dataset group has more than one Interactions dataset.".into(),
            ));
        }
    };
    let (records, users, active) = tx.query_row(
        "SELECT coalesce(sum(n),0), count(*), count(CASE WHEN n>=2 THEN 1 END) FROM
         (SELECT count(*) AS n FROM aws_personalize_interactions
          WHERE dataset=:dataset AND (:event='' OR event_type=:event) GROUP BY user_id)",
        named_params! {":dataset": dataset, ":event": event},
        |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
    )?;
    if let Some(reason) = shortage(records, users, active) {
        return Ok(Err(reason));
    }
    tx.execute(
        "INSERT INTO aws_personalize_rankings(version, rank, item_id, users)
         SELECT :version, row_number() OVER (ORDER BY users DESC, item_id), item_id, users FROM
         (SELECT item_id, count(DISTINCT user_id) AS users FROM aws_personalize_interactions
          WHERE dataset=:dataset AND (:event='' OR event_type=:event)
          GROUP BY item_id ORDER BY users DESC, item_id LIMIT :limit)",
        named_params! {
            ":version": version, ":dataset": dataset, ":event": event, ":limit": MAX_RANKS,
        },
    )?;
    Ok(Ok(()))
}

/// What is missing for a training. A user with two interactions is active.
fn shortage(records: i64, users: i64, active: i64) -> Option<String> {
    if records < MIN_INTERACTIONS {
        return Some(format!(
            "Training needs at least {MIN_INTERACTIONS} interactions; the dataset has {records} after event type filtering."
        ));
    }
    if active < MIN_ACTIVE_USERS {
        return Some(format!(
            "Training needs at least {MIN_ACTIVE_USERS} users with at least 2 interactions each; the dataset has {active}."
        ));
    }
    (active * 100 < users * MIN_ACTIVE_PERCENT).then(|| {
        format!(
            "Training needs at least {MIN_ACTIVE_PERCENT} percent of users to have at least 2 interactions."
        )
    })
}

#[cfg(test)]
mod tests {
    use super::shortage;

    #[test]
    fn a_training_needs_active_users() {
        assert_eq!(shortage(5000, 2500, 25), None);
        assert!(shortage(5000, 2501, 25).unwrap().contains("1 percent"));
        assert!(shortage(5000, 24, 24).unwrap().contains("25 users"));
        assert!(shortage(999, 25, 25).unwrap().contains("has 999"));
    }
}
