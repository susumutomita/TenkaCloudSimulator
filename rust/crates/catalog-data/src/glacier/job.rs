//! One stored retrieval job. Its state follows from the clock: in progress
//! before it completes, succeeded until its output expires, then gone.
use super::{Ruled, invalid};
use rusqlite::{Connection, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{Checked, missing, refuse, text},
    authorize::internal,
    dispatch::Fields,
    raw::Raw,
    references::Result,
    value::stamp,
};
use time::OffsetDateTime;

/// Simulator delays in milliseconds. None of them is an AWS timing.
const INVENTORY_DELAY: i64 = 5_000;
const OUTPUT_HELD: i64 = 24 * 60 * 60 * 1000;

pub(super) fn timestamp(ms: i64) -> Result<String> {
    let second =
        OffsetDateTime::from_unix_timestamp(ms.div_euclid(1000)).map_err(|_| internal())?;
    let text = stamp::format(second);
    Ok(format!(
        "{}.{:03}Z",
        text.trim_end_matches('Z'),
        ms.rem_euclid(1000)
    ))
}

#[derive(Clone, Copy, PartialEq, Debug)]
pub(super) enum Action {
    Archive,
    Inventory,
}
impl Action {
    pub fn name(self) -> &'static str {
        match self {
            Self::Archive => "ArchiveRetrieval",
            Self::Inventory => "InventoryRetrieval",
        }
    }
}

/// What a valid `InitiateJob` asks for.
#[derive(Debug)]
pub(super) struct Wanted {
    pub action: Action,
    pub description: String,
    pub archive: String,
    pub tier: String,
    pub range: Option<String>,
    delay: i64,
}

/// Reject the parameters that the requested type of job would not act on.
fn refuse_members(parameters: &Fields, kind: &str, members: &[&str]) -> Checked {
    match members.iter().find(|&&name| parameters.contains_key(name)) {
        Some(member) => Err(invalid(format!(
            "{member} is not supported for an {kind} job by the simulator."
        ))),
        None => Ok(()),
    }
}

impl Wanted {
    pub fn read(parameters: &Fields) -> Ruled<Self> {
        let absent = |message: &str| refuse("MissingParameterValueException", message);
        let Some(Raw::String(kind)) = parameters.get("Type") else {
            return Err(absent("The job parameters must name a Type."));
        };
        let description = text(parameters, "Description").to_owned();
        let wanted = match kind.as_str() {
            "archive-retrieval" => {
                let archive = text(parameters, "ArchiveId");
                if archive.is_empty() {
                    return Err(absent(
                        "ArchiveId is required for an archive-retrieval job.",
                    ));
                }
                let tier = match parameters.get("Tier") {
                    Some(_) => text(parameters, "Tier"),
                    None => "Standard",
                };
                let delay = match tier {
                    "Expedited" => 2_000,
                    "Standard" => 5_000,
                    "Bulk" => 10_000,
                    _ => return Err(invalid("Tier must be Expedited, Standard or Bulk.")),
                };
                let unused = [
                    "Format",
                    "InventoryRetrievalParameters",
                    "OutputLocation",
                    "SelectParameters",
                    "SNSTopic",
                ];
                refuse_members(parameters, "archive-retrieval", &unused)?;
                let range = parameters.get("RetrievalByteRange");
                Self {
                    action: Action::Archive,
                    description,
                    archive: archive.into(),
                    tier: tier.into(),
                    range: range.map(|_| text(parameters, "RetrievalByteRange").into()),
                    delay,
                }
            }
            "inventory-retrieval" => {
                if parameters.contains_key("Format") && text(parameters, "Format") != "JSON" {
                    return Err(invalid(
                        "The simulator returns a vault inventory as JSON only.",
                    ));
                }
                let unused = [
                    "ArchiveId",
                    "RetrievalByteRange",
                    "Tier",
                    "InventoryRetrievalParameters",
                    "OutputLocation",
                    "SelectParameters",
                    "SNSTopic",
                ];
                refuse_members(parameters, "inventory-retrieval", &unused)?;
                Self {
                    action: Action::Inventory,
                    description,
                    archive: String::new(),
                    tier: String::new(),
                    range: None,
                    delay: INVENTORY_DELAY,
                }
            }
            "select" => {
                return Err(invalid("Select jobs are not supported by the simulator."));
            }
            _ => {
                return Err(invalid(
                    "Type must be archive-retrieval or inventory-retrieval.",
                ));
            }
        };
        super::printable("Description", &wanted.description)?;
        Ok(wanted)
    }

    pub fn start(self, id: String, vault: &str, now: i64) -> Job {
        let completes = now + self.delay;
        Job {
            id,
            vault: vault.into(),
            action: self.action.name().into(),
            description: self.description,
            tier: self.tier,
            archive: self.archive,
            created: now,
            completes,
            expires: completes + OUTPUT_HELD,
            ..Job::default()
        }
    }
}

#[derive(Default)]
pub(super) struct Job {
    pub id: String,
    pub vault: String,
    pub seq: i64,
    pub action: String,
    pub description: String,
    pub tier: String,
    pub archive: String,
    pub archive_description: String,
    pub archive_size: i64,
    pub archive_hash: String,
    pub start: i64,
    pub end: i64,
    pub range_hash: String,
    pub created: i64,
    pub completes: i64,
    pub expires: i64,
    pub size: i64,
    pub output: Vec<u8>,
}

pub(super) const COLUMNS: &str = "id, vault, seq, action, description, tier, archive, archive_description, archive_size,
 archive_hash, range_start, range_end, range_hash, created_ms, completes_ms, expires_ms, length(output)";

impl Job {
    pub fn scan(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            id: row.get(0)?,
            vault: row.get(1)?,
            seq: row.get(2)?,
            action: row.get(3)?,
            description: row.get(4)?,
            tier: row.get(5)?,
            archive: row.get(6)?,
            archive_description: row.get(7)?,
            archive_size: row.get(8)?,
            archive_hash: row.get(9)?,
            start: row.get(10)?,
            end: row.get(11)?,
            range_hash: row.get(12)?,
            created: row.get(13)?,
            completes: row.get(14)?,
            expires: row.get(15)?,
            size: row.get(16)?,
            output: row.get::<_, Option<Vec<u8>>>(17)?.unwrap_or_default(),
        })
    }

    /// An unexpired job of the vault, with its output for a download.
    pub fn find(db: &Connection, vault: &str, id: &str, now: i64, output: bool) -> Result<Self> {
        let column = if output { "output" } else { "NULL" };
        let found = db.query_row(
            &format!(
                "SELECT {COLUMNS}, {column} FROM aws_glacier_jobs WHERE vault=? AND id=? AND expires_ms>?"
            ),
            params![vault, id, now],
            Self::scan,
        );
        match found {
            Err(rusqlite::Error::QueryReturnedNoRows) => {
                Err(missing(format!("The job ID was not found: {id}")).into())
            }
            found => Ok(found?),
        }
    }

    pub fn insert(&self, tx: &Transaction<'_>, region: &str) -> Result<()> {
        tx.execute(
            "INSERT INTO aws_glacier_jobs(id, vault, region, seq, action, description, tier, archive, archive_description,
 archive_size, archive_hash, range_start, range_end, range_hash, created_ms, completes_ms, expires_ms, output) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
            params![
                self.id,
                self.vault,
                region,
                self.seq,
                self.action,
                self.description,
                self.tier,
                self.archive,
                self.archive_description,
                self.archive_size,
                self.archive_hash,
                self.start,
                self.end,
                self.range_hash,
                self.created,
                self.completes,
                self.expires,
                self.output
            ],
        )?;
        Ok(())
    }

    /// Only the members that are true for this job now.
    pub fn describe(&self, now: i64) -> Result<Value> {
        let done = now >= self.completes;
        let mut out = json!({
            "JobId": self.id, "Action": self.action, "VaultARN": self.vault,
            "CreationDate": timestamp(self.created)?, "Completed": done,
            "StatusCode": "InProgress", "StatusMessage": "Operation in progress.",
        });
        if done {
            out["StatusCode"] = json!("Succeeded");
            out["StatusMessage"] = json!("Succeeded");
            out["CompletionDate"] = json!(timestamp(self.completes)?);
        }
        if !self.description.is_empty() {
            out["JobDescription"] = json!(self.description);
        }
        if self.action == Action::Inventory.name() {
            out["InventoryRetrievalParameters"] = json!({"Format": "JSON"});
            if done {
                out["InventorySizeInBytes"] = json!(self.size);
            }
            return Ok(out);
        }
        out["ArchiveId"] = json!(self.archive);
        out["ArchiveSizeInBytes"] = json!(self.archive_size);
        out["ArchiveSHA256TreeHash"] = json!(self.archive_hash);
        out["RetrievalByteRange"] = json!(format!("{}-{}", self.start, self.end));
        out["Tier"] = json!(self.tier);
        // The hash of a whole archive is reported once the job has succeeded,
        // that of another tree-hash aligned range at once, and no other.
        let whole = self.end - self.start + 1 == self.archive_size;
        if !self.range_hash.is_empty() && (done || !whole) {
            out["SHA256TreeHash"] = json!(self.range_hash);
        }
        Ok(out)
    }
}

/// `start-end` with at most 18 digits each.
pub(super) fn bounds(text: &str) -> Option<(i64, i64)> {
    let (start, end) = text.split_once('-')?;
    let number = |digits: &str| {
        let plain = (1..=18).contains(&digits.len()) && digits.bytes().all(|b| b.is_ascii_digit());
        plain.then(|| digits.parse().ok()).flatten()
    };
    Some((number(start)?, number(end)?))
}
