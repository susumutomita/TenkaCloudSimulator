//! The workspaces of a team. Each belongs to one Region.
use super::*;
use crate::shared::wire;
use rusqlite::{OptionalExtension, params};
use tenka_sim_rules::policy::equal_fold;

/// The documented limit. Archived workspaces and the default one do not count.
pub(super) const LIMIT: i64 = 1000;
/// A local limit: an archived workspace is never deleted.
pub(super) const RECORDS: i64 = 5000;
/// A local limit, like the lengths of keys and values.
pub(super) const TAGS: usize = 50;
const TAG_KEY: usize = 128;
const TAG_VALUE: usize = 256;
/// All tags of a workspace: a page can hold 1,000 workspaces.
const TAG_BYTES: usize = 8 << 10;
const COLOR: &str = "#6C5BB9";

pub(super) type Tags = BTreeMap<String, String>;

#[derive(Serialize)]
struct Residency {
    allowed_inference_geos: &'static str,
    default_inference_geo: &'static str,
    workspace_geo: &'static str,
}

#[derive(Serialize)]
pub(super) struct Workspace {
    r#type: &'static str,
    pub(super) id: String,
    archived_at: Option<String>,
    compartment_id: String,
    created_at: String,
    data_residency: Residency,
    display_color: String,
    /// Always null: customer-managed keys are not available.
    external_key_id: Option<String>,
    name: String,
    tags: Tags,
    /// Always null: user profiles are not available.
    user_profile_id: Option<String>,
    #[serde(skip)]
    created_ms: i64,
    #[serde(skip)]
    archived_ms: Option<i64>,
}

/// The members that a request sets. A tag without a value is removed.
#[derive(Default)]
pub(super) struct Change {
    pub(super) name: Option<String>,
    pub(super) color: Option<String>,
    pub(super) tags: BTreeMap<String, Option<String>>,
}

pub(super) struct Listing<'a> {
    pub(super) after: &'a str,
    pub(super) before: &'a str,
    pub(super) limit: usize,
    pub(super) ids: Vec<String>,
    pub(super) archived: bool,
    pub(super) default: bool,
}

/// A list of the Claude API that two cursors page.
#[derive(Serialize)]
pub(super) struct Page<T> {
    data: Vec<T>,
    first_id: Option<String>,
    has_more: bool,
    last_id: Option<String>,
}

impl<T> Page<T> {
    pub(super) fn new(ids: &[&str], has_more: bool, data: Vec<T>) -> Self {
        Self {
            data,
            first_id: ids.first().map(|id| (*id).to_owned()),
            has_more,
            last_id: ids.last().map(|id| (*id).to_owned()),
        }
    }
}

pub(super) fn valid_id(id: &str) -> bool {
    id.strip_prefix("wrkspc_").is_some_and(|name| {
        (1..=64).contains(&name.len()) && name.bytes().all(|b| b.is_ascii_alphanumeric())
    })
}

/// The name of a workspace in the IAM policies of its Region.
pub(super) fn arn(region: &str, id: &str) -> String {
    format!("arn:aws:{SERVICE}:{region}:000000000000:workspace/{id}")
}

/// The simulator has no sign-up that could create the default workspace of a
/// Region, so its ID is computed.
pub(super) fn default_id(region: &str) -> String {
    let text = fixed_text(&format!("default workspace {region}"));
    format!("wrkspc_01{}", &text[..22])
}

fn uuid(random: &str) -> String {
    let mut id = String::new();
    for (index, byte) in random.bytes().take(16).enumerate() {
        if matches!(index, 4 | 6 | 8 | 10) {
            id.push('-');
        }
        id.push_str(&format!("{byte:02x}"));
    }
    id
}

fn workspace(id: &str, compartment: String, created_ms: i64) -> Result<Workspace> {
    Ok(Workspace {
        r#type: "workspace",
        id: id.to_owned(),
        archived_at: None,
        compartment_id: compartment,
        created_at: moment(created_ms)?,
        data_residency: Residency {
            allowed_inference_geos: "unrestricted",
            default_inference_geo: "global",
            workspace_geo: "us",
        },
        display_color: COLOR.to_owned(),
        external_key_id: None,
        name: String::new(),
        tags: Tags::new(),
        user_profile_id: None,
        created_ms,
        archived_ms: None,
    })
}

impl Workspace {
    fn archive(&mut self, at: Option<i64>) -> Result<()> {
        self.archived_at = at.map(moment).transpose()?;
        self.archived_ms = at;
        Ok(())
    }

    fn apply(&mut self, change: Change) -> Result<()> {
        if let Some(name) = change.name {
            if !(1..=255).contains(&name.chars().count()) {
                return Err(invalid("name must contain 1 to 255 characters."));
            }
            self.name = name;
        }
        if let Some(color) = change.color {
            let digits = color.strip_prefix('#').unwrap_or_default();
            if digits.len() != 6 || !digits.bytes().all(|b| b.is_ascii_hexdigit()) {
                return Err(invalid(format!(
                    "display_color must be a hex color such as {COLOR}."
                )));
            }
            self.display_color = color;
        }
        for (key, value) in change.tags {
            if key.starts_with("anthropic") {
                return Err(invalid("Tag keys may not begin with anthropic."));
            }
            let Some(value) = value else {
                self.tags.remove(&key);
                continue;
            };
            if !(1..=TAG_KEY).contains(&key.chars().count()) || value.chars().count() > TAG_VALUE {
                return Err(invalid(format!(
                    "The simulator accepts tag keys of 1 to {TAG_KEY} characters and values of at most {TAG_VALUE} characters."
                )));
            }
            self.tags.insert(key, value);
        }
        if self.tags.len() > TAGS {
            return Err(invalid(format!(
                "The simulator accepts at most {TAGS} tags on a workspace."
            )));
        }
        if self
            .tags
            .iter()
            .map(|(k, v)| k.len() + v.len())
            .sum::<usize>()
            > TAG_BYTES
        {
            return Err(invalid(format!(
                "The simulator accepts at most {} KiB of tag keys and values on a workspace.",
                TAG_BYTES >> 10
            )));
        }
        // The policy evaluator compares keys like this. No condition would match
        // two such tags, not even one that denies.
        let keys: Vec<&String> = self.tags.keys().collect();
        let alike = |(i, key): (usize, &&String)| keys[..i].iter().any(|k| equal_fold(k, key));
        if keys.iter().enumerate().any(alike) {
            return Err(invalid("Two tag keys may not differ only in their case."));
        }
        Ok(())
    }
}

/// None for an ID that this Region does not have. The default workspace has no
/// row until a request changes it.
fn read(tx: &Transaction<'_>, region: &str, id: &str) -> Result<Option<Workspace>> {
    let row = tx
        .query_row(
            "SELECT name,color,compartment,tags,created_ms,archived_ms FROM aws_claude_workspaces WHERE id=? AND region=?",
            [id, region],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, String>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, i64>(4)?,
                    r.get::<_, Option<i64>>(5)?,
                ))
            },
        )
        .optional()?;
    let Some((name, color, compartment, tags, created, archived)) = row else {
        if id != default_id(region) {
            return Ok(None);
        }
        let compartment = uuid(&fixed_text(&format!("default compartment {region}")));
        let mut found = workspace(id, compartment, 0)?;
        found.name = "Default".to_owned();
        return Ok(Some(found));
    };
    let mut found = workspace(id, compartment, created)?;
    found.name = name;
    found.display_color = color;
    found.tags = serde_json::from_str(&tags).map_err(|_| Error::State)?;
    found.archive(archived)?;
    Ok(Some(found))
}

fn save(tx: &Transaction<'_>, region: &str, w: &Workspace) -> Result<()> {
    tx.execute(
        "INSERT INTO aws_claude_workspaces(id,region,name,color,compartment,tags,created_ms,archived_ms) VALUES(?,?,?,?,?,?,?,?)
 ON CONFLICT(id) DO UPDATE SET name=excluded.name,color=excluded.color,tags=excluded.tags,archived_ms=excluded.archived_ms",
        params![
            w.id,
            region,
            w.name,
            w.display_color,
            w.compartment_id,
            wire::encode(&w.tags),
            w.created_ms,
            w.archived_ms
        ],
    )?;
    Ok(())
}

/// Decides an action with the tags that the workspace has in this transaction.
/// A caller without the permission cannot tell whether an ID exists.
fn find(
    tx: &Transaction<'_>,
    region: &str,
    id: &str,
    action: &str,
    access: &mut Access<'_>,
) -> Result<Workspace> {
    let found = read(tx, region, id)?;
    let none = Tags::new();
    let tags = found.as_ref().map_or(&none, |w| &w.tags);
    access.check(action, &arn(region, id), tags)?;
    found.ok_or_else(|| missing(format!("Workspace {id} was not found in {region}.")))
}

/// find for a request that uses what a workspace holds.
pub(super) fn admit(
    tx: &Transaction<'_>,
    region: &str,
    id: &str,
    action: &str,
    access: &mut Access<'_>,
) -> Result<()> {
    if find(tx, region, id, action, access)?.archived_ms.is_some() {
        return Err(invalid(format!("Workspace {id} is archived.")));
    }
    Ok(())
}

pub(super) fn create(
    db: &State,
    host: &dyn Host,
    region: &str,
    change: Change,
    access: &mut Access<'_>,
) -> Result<Workspace> {
    access.check("CreateWorkspace", "*", &Tags::new())?;
    if change.name.is_none() {
        return Err(invalid("name is required."));
    }
    let compartment = uuid(&random_text(host)?);
    let mut new = workspace(&new_id(host, "wrkspc")?, compartment, host.unix_millis())?;
    new.apply(change)?;
    transact(db, |tx| {
        // The row of a changed default workspace has no creation time.
        let (active, all): (i64, i64) = tx.query_row(
            "SELECT count(*) FILTER (WHERE archived_ms IS NULL),count(*) FROM aws_claude_workspaces WHERE created_ms>0",
            [],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        if active >= LIMIT {
            return Err(invalid("Workspace limit reached"));
        }
        if all >= RECORDS {
            return Err(invalid(format!(
                "The simulator keeps at most {RECORDS} workspaces, archived ones included."
            )));
        }
        save(tx, region, &new)
    })?;
    Ok(new)
}

pub(super) fn get(
    db: &State,
    region: &str,
    id: &str,
    access: &mut Access<'_>,
) -> Result<Workspace> {
    transact(db, |tx| find(tx, region, id, "GetWorkspace", access))
}

pub(super) fn update(
    db: &State,
    region: &str,
    id: &str,
    change: Change,
    access: &mut Access<'_>,
) -> Result<Workspace> {
    transact(db, |tx| {
        let mut found = find(tx, region, id, "UpdateWorkspace", access)?;
        if found.archived_ms.is_some() {
            return Err(invalid("An archived workspace cannot be changed."));
        }
        if id == default_id(region) && change.name.as_ref().is_some_and(|n| *n != found.name) {
            return Err(invalid("The default workspace cannot be renamed."));
        }
        found.apply(change)?;
        save(tx, region, &found)?;
        Ok(found)
    })
}

/// Archiving cannot be undone. A second request returns the same time. Nobody
/// can reach the files of an archived workspace any more, so they are deleted
/// instead of using the storage of the team for ever.
pub(super) fn archive(
    db: &State,
    host: &dyn Host,
    region: &str,
    id: &str,
    access: &mut Access<'_>,
) -> Result<Workspace> {
    transact(db, |tx| {
        let mut found = find(tx, region, id, "ArchiveWorkspace", access)?;
        if found.archived_ms.is_some() {
            return Ok(found);
        }
        if id == default_id(region) {
            return Err(invalid("The default workspace cannot be archived."));
        }
        tx.execute("DELETE FROM aws_claude_files WHERE workspace=?", [id])?;
        found.archive(Some(host.unix_millis()))?;
        save(tx, region, &found)?;
        Ok(found)
    })
}

/// The workspaces of a Region in the order of their creation.
pub(super) fn list(
    db: &State,
    region: &str,
    query: &Listing<'_>,
    access: &mut Access<'_>,
) -> Result<Page<Workspace>> {
    access.check("ListWorkspaces", "*", &Tags::new())?;
    transact(db, |tx| {
        let first = default_id(region);
        let mut all = vec![(first.clone(), query.default)];
        let mut rows = tx.prepare(
            "SELECT id,archived_ms IS NULL FROM aws_claude_workspaces WHERE region=? AND id<>? ORDER BY seq",
        )?;
        for row in rows.query_map([region, &first], |r| Ok((r.get(0)?, r.get::<_, bool>(1)?)))? {
            let (id, active): (String, bool) = row?;
            all.push((id, active || query.archived));
        }
        let all: Vec<(&str, bool)> = all
            .iter()
            .map(|(id, shown)| {
                let named = query.ids.is_empty() || query.ids.contains(id);
                (id.as_str(), *shown && named)
            })
            .collect();
        let (ids, more) = window(&all, query.after, query.before, query.limit)?;
        let data = ids
            .iter()
            .map(|id| read(tx, region, id)?.ok_or(Error::State))
            .collect::<Result<_>>()?;
        Ok(Page::new(&ids, more, data))
    })
}

/// The page next to a cursor, and whether more listed IDs follow in that
/// direction. A cursor stays valid when its own ID is no longer listed, for
/// example because the workspace was archived between two pages.
pub(super) fn window<'a>(
    mut ids: &[(&'a str, bool)],
    after: &str,
    before: &str,
    limit: usize,
) -> Result<(Vec<&'a str>, bool)> {
    if !after.is_empty() && !before.is_empty() {
        return Err(invalid("after_id and before_id cannot be used together."));
    }
    if !after.is_empty() || !before.is_empty() {
        let cursor = format!("{after}{before}");
        let at = ids
            .iter()
            .position(|(id, _)| *id == cursor)
            .ok_or_else(|| invalid(format!("{cursor} does not name an object in this list.")))?;
        ids = if after.is_empty() {
            &ids[..at]
        } else {
            &ids[at + 1..]
        };
    }
    let listed: Vec<&str> = ids.iter().filter(|(_, l)| *l).map(|(id, _)| *id).collect();
    let more = listed.len() > limit;
    Ok(if !more {
        (listed, false)
    } else if before.is_empty() {
        (listed[..limit].to_vec(), true)
    } else {
        (listed[listed.len() - limit..].to_vec(), true)
    })
}
