//! The file in which the operator names a Data Studio user and synthetic
//! assets, and the rows that it leaves in the database.
use super::{decoded, described, members_of, save, string};
use crate::{PROJECT, moment};
use rusqlite::{Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::BTreeSet;
use tenka_sim_core::schema::Result as Started;
use tenka_sim_rules::gcp::datastudio::{self as rules, Asset, MAX_ASSETS, Sharing};
use tenka_sim_wire::google_azure_json::Shape;

/// An asset with its sharing, as the database keeps it.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default)]
pub(super) struct Stored {
    #[serde(flatten)]
    pub asset: Asset,
    pub sharing: Sharing,
    /// Counts the changes of the sharing.
    pub revision: u64,
}

/// A checked file. One with anything wrong is refused whole.
#[derive(Clone, Debug)]
pub struct AssetsFile {
    user: String,
    assets: Vec<Stored>,
}

const ASSET: Shape<'static> = Shape::Object(&[
    ("name", Shape::Text),
    ("assetType", Shape::Text),
    ("title", Shape::Text),
    ("description", Shape::Text),
    ("owner", Shape::Text),
    ("creator", Shape::Text),
    ("folder", Shape::Text),
    ("workspace", Shape::Text),
    ("trashed", Shape::Boolean),
    ("createTime", Shape::Text),
    ("updateTime", Shape::Text),
    ("updateByMeTime", Shape::Text),
    ("lastViewByMeTime", Shape::Text),
    ("lastAccessTime", Shape::Text),
    ("permissions", super::ROLES),
]);

impl AssetsFile {
    pub fn parse(data: &[u8]) -> Result<Self, String> {
        if std::str::from_utf8(data).is_err() || !super::valid_unicode_escapes(data) {
            return Err("it is not valid UTF-8".into());
        }
        let file = decoded(
            data,
            &[("user", Shape::Text), ("assets", Shape::List(&ASSET))],
        )?;
        let user = rules::address(&string(&file, "user"))
            .ok_or("user must be the email address of a Data Studio user")?;
        let given = file["assets"].as_array().map_or(&[][..], Vec::as_slice);
        if given.len() > MAX_ASSETS {
            return Err(format!("at most {MAX_ASSETS} assets are supported"));
        }
        let mut seen = BTreeSet::new();
        let mut assets = Vec::new();
        for (i, item) in given.iter().enumerate() {
            let wrong = |reason: String| format!("asset {}: {reason}", i + 1);
            let asset = asset(item).map_err(|reason| wrong(reason.into()))?;
            let sharing = Sharing::new(&asset.owner, &members_of(&item["permissions"]))
                .map_err(|reason| wrong(described(&reason)))?;
            if !seen.insert(asset.name.clone()) {
                return Err(wrong(format!("the name {} is used twice", asset.name)));
            }
            assets.push(Stored {
                asset,
                sharing,
                revision: 0,
            });
        }
        Ok(Self { user, assets })
    }
}

fn asset(item: &Value) -> Result<Asset, &'static str> {
    let text = |member| string(item, member);
    let mut asset = Asset {
        name: text("name"),
        asset_type: text("assetType"),
        title: text("title"),
        description: text("description"),
        owner: text("owner"),
        creator: text("creator"),
        folder: text("folder"),
        workspace: text("workspace"),
        trashed: item["trashed"] == true,
        create_time: text("createTime"),
        update_time: text("updateTime"),
        update_by_me_time: text("updateByMeTime"),
        last_view_by_me_time: text("lastViewByMeTime"),
        last_access_time: text("lastAccessTime"),
    };
    asset.check()?;
    for time in [
        &mut asset.create_time,
        &mut asset.update_time,
        &mut asset.update_by_me_time,
        &mut asset.last_view_by_me_time,
        &mut asset.last_access_time,
    ] {
        if !time.is_empty() {
            let nanos = moment::parse(time).ok_or("times must be RFC 3339 timestamps")?;
            // One width for all times, so that their text sorts by time.
            *time = moment::seconds(nanos);
        }
    }
    Ok(asset)
}

/// Adds the assets of the file that the database does not know by name yet.
/// Known ones keep their present state, so a restart changes nothing. Without
/// a file the database keeps what it has.
pub fn bind(tx: &Transaction<'_>, file: Option<&AssetsFile>) -> Started<()> {
    if let Some(file) = file {
        tx.execute(
            "INSERT INTO gcp_datastudio_users(project,email) VALUES(?,?) ON CONFLICT(project) DO UPDATE SET email=excluded.email",
            [PROJECT.get(), &file.user],
        )?;
        for stored in &file.assets {
            tx.execute(
                "INSERT INTO gcp_datastudio_assets(project,name,document) VALUES(?,?,?) ON CONFLICT DO NOTHING",
                params![PROJECT, stored.asset.name, save(stored)?],
            )?;
        }
    }
    let count: u32 = tx.query_row(
        "SELECT count(document) FROM gcp_datastudio_assets WHERE project=?",
        [PROJECT.get()],
        |r| r.get(0),
    )?;
    if count as usize > MAX_ASSETS {
        return Err(format!("Data Studio assets file: the database would hold {count} assets, and at most {MAX_ASSETS} are supported").into());
    }
    Ok(())
}
