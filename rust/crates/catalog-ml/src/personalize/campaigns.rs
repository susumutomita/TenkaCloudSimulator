//! Campaigns. A campaign deploys an ACTIVE solution version at once, and
//! keeps the solution and the dataset group of that version for the list of
//! campaigns and the limit of the group.
use super::{count, invalid, limit, row, solution_of};
use rusqlite::Transaction;
use serde_json::json;
use tenka_sim_aws_catalog::{
    admit,
    attach::{self, Checked, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    personalize::{require_row, tags},
    project::Projection,
    raw::Raw,
    references::Result,
    store::{Row, write},
    value::stamp,
};

/// The most campaigns of a dataset group.
const PER_GROUP: usize = 5;

/// Refuse the settings that mean nothing for a plain count.
pub fn check(input: &mut Fields) -> Checked {
    let none = Fields::new();
    let config = match input.get("campaignConfig") {
        Some(Raw::Object(config)) => config,
        _ => &none,
    };
    let set = |name: &str| config.get(name) == Some(&Raw::Bool(true));
    let reason = if set("syncWithLatestSolutionVersion")
        || text(input, "solutionVersionArn").ends_with("/$LATEST")
    {
        "Automatic campaign updates (SolutionArn/$LATEST and syncWithLatestSolutionVersion) are not supported by the simulator; name a solution version."
    } else if set("enableMetadataWithRecommendations") {
        "Metadata in recommendations needs an Items dataset, which the simulator does not import."
    } else if config.contains_key("itemExplorationConfig") {
        "itemExplorationConfig applies only to the User-Personalization recipe."
    } else if config.contains_key("rankingInfluence") {
        "rankingInfluence is not supported by the simulator."
    } else {
        return Ok(());
    };
    Err(invalid(reason))
}

pub fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = q.input;
    let (name, deployed) = (text(input, "name"), text(input, "solutionVersionArn"));
    let arn = attach::arn(q, "campaign", name)?;
    q.auth.authorize(&arn)?;
    let Some(solution) = solution_of(q, deployed)? else {
        let message = format!("The solutionVersion {deployed} does not exist.");
        return Err(attach::missing(message).into());
    };
    q.auth.authorize(&solution)?;
    let mut campaign = row(&q.call.region, "campaign", name, &arn);
    campaign.tags = tags(q, &arn)?;
    let resource = attach::resource(q, &campaign.kind)?;
    let now = stamp::format(q.env.now);
    let tx = mutation::begin(q.call.request, q.db)?;
    let version = deployable(&tx, &campaign.region, deployed)?;
    let group = text(&version.document, "datasetGroupArn");
    room(&tx, &campaign.region, group, "")?;
    campaign.document = attach::document(&json!({
        "name": name, "campaignArn": arn, "solutionVersionArn": deployed,
        "minProvisionedTPS": 1, "status": "ACTIVE",
        "creationDateTime": now, "lastUpdatedDateTime": now,
        "solutionArn": solution, "datasetGroupArn": group,
    }))?;
    configure(&mut campaign.document, input);
    admit::insert(&tx, resource, &mut campaign, None)?;
    mutation::commit(q.call.request, tx)?;
    Ok(out.output(&campaign)?)
}

pub fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let arn = text(q.input, "campaignArn");
    q.auth.authorize(arn)?;
    let region = &q.call.region;
    let now = Raw::String(stamp::format(q.env.now));
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut campaign = require_row(&tx, region, "campaign", arn)?;
    let document = &mut campaign.document;
    if let Some(Raw::String(deployed)) = q.input.get("solutionVersionArn") {
        let version = deployable(&tx, region, deployed)?;
        let group = text(&version.document, "datasetGroupArn");
        if group != text(document, "datasetGroupArn") {
            room(&tx, region, group, arn)?;
        }
        document.insert("solutionVersionArn".into(), Raw::String(deployed.clone()));
        for name in ["solutionArn", "datasetGroupArn"] {
            let value = text(&version.document, name).to_owned();
            document.insert(name.into(), Raw::String(value));
        }
    }
    configure(document, q.input);
    let mut latest = Fields::from([
        ("status".into(), Raw::String("ACTIVE".into())),
        ("creationDateTime".into(), now.clone()),
        ("lastUpdatedDateTime".into(), now.clone()),
    ]);
    for name in ["solutionVersionArn", "minProvisionedTPS", "campaignConfig"] {
        if let Some(value) = document.get(name) {
            latest.insert(name.into(), value.clone());
        }
    }
    document.insert("latestCampaignUpdate".into(), Raw::Object(latest));
    document.insert("lastUpdatedDateTime".into(), now);
    write::update_row(&tx, &campaign)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::from([(
        "campaignArn".into(),
        Raw::String(arn.into()),
    )]))
}

fn configure(document: &mut Fields, input: &Fields) {
    for name in ["minProvisionedTPS", "campaignConfig"] {
        if let Some(value) = input.get(name) {
            document.insert(name.into(), value.clone());
        }
    }
}

fn deployable(tx: &Transaction<'_>, region: &str, arn: &str) -> Result<Row> {
    let version = require_row(tx, region, "solutionVersion", arn)?;
    let status = text(&version.document, "status");
    if status != "ACTIVE" {
        return Err(invalid(format!(
            "The solution version {arn} is {status}; only an ACTIVE solution version can be deployed."
        ))
        .into());
    }
    Ok(version)
}

/// Whether the group takes one more campaign besides the one that changes.
fn room(tx: &Transaction<'_>, region: &str, group: &str, except: &str) -> Result<()> {
    let campaigns = count(tx, region, "campaign", |row| {
        row.arn != except && text(&row.document, "datasetGroupArn") == group
    })?;
    if campaigns >= PER_GROUP {
        return Err(limit(format!(
            "A dataset group holds at most {PER_GROUP} active campaigns."
        ))
        .into());
    }
    Ok(())
}
