//! Vaults, archives and retrieval jobs of Amazon S3 Glacier. Archive bytes
//! and job output live in SQLite beside the row of the vault. Nothing runs in
//! the background: the state of a job follows from the clock of the request.
use tenka_sim_aws_catalog::{
    attach::{Attachment, Checked, Hook, Input, arn, fault, missing, refuse, text},
    dispatch::Fields,
    lookup::Lookup,
    raw::Raw,
    references::{Error, Result},
    store::{self, Row, read},
    value::{Canonical, Failure},
};

mod archives;
mod job;
mod jobs;
mod output;
mod tree;

pub(crate) const HOOKS: &[Attachment] = &[
    ("glacier.CreateVault.check", Hook::Check(vault_name)),
    ("glacier.DescribeVault.check", Hook::Check(account)),
    ("glacier.ListVaults.check", Hook::Check(list_vaults)),
    ("glacier.DeleteVault.check", Hook::Check(account)),
    (
        "glacier.DeleteVault.checkDelete",
        Hook::Stored(archives::deletable),
    ),
    ("glacier.UploadArchive.check", Hook::Check(vault_name)),
    (
        "glacier.UploadArchive.handle",
        Hook::Handle(archives::upload),
    ),
    ("glacier.DeleteArchive.check", Hook::Check(vault_name)),
    (
        "glacier.DeleteArchive.handle",
        Hook::Handle(archives::delete),
    ),
    ("glacier.InitiateJob.check", Hook::Check(vault_name)),
    ("glacier.InitiateJob.handle", Hook::Handle(jobs::initiate)),
    ("glacier.DescribeJob.check", Hook::Check(vault_name)),
    ("glacier.DescribeJob.handle", Hook::Handle(jobs::describe)),
    ("glacier.ListJobs.check", Hook::Check(vault_name)),
    ("glacier.ListJobs.handle", Hook::Handle(jobs::list)),
    ("glacier.GetJobOutput.check", Hook::Check(vault_name)),
    ("glacier.GetJobOutput.handle", Hook::Handle(output::get)),
    ("glacier.GetDataRetrievalPolicy.check", Hook::Check(account)),
    (
        "glacier.SetDataRetrievalPolicy.check",
        Hook::Check(retrieval_policy),
    ),
];

// Limits of the simulator. None of them is an AWS quota.
const MIB: i64 = 1 << 20;
const REGION_BYTES: i64 = 32 * MIB;
const DESCRIPTION: usize = 1024;

/// The answer of a function that decides.
type Ruled<T> = std::result::Result<T, Failure>;

fn invalid(message: impl Into<String>) -> Failure {
    refuse("InvalidParameterValueException", message)
}

/// `-` is the account of the caller. The official clients send it.
fn account(input: &mut Fields) -> Checked {
    if matches!(text(input, "accountId"), "-" | "000000000000") {
        return Ok(());
    }
    Err(invalid(
        "accountId must be - or the simulator account 000000000000.",
    ))
}

fn vault_name(input: &mut Fields) -> Checked {
    let name = text(input, "vaultName");
    let plain = |c: char| c.is_ascii_alphanumeric() || matches!(c, '_' | '.' | '-');
    if !(1..=255).contains(&name.len()) || !name.chars().all(plain) {
        return Err(invalid(
            "Vault names use 1 to 255 letters, digits, underscores, hyphens and periods.",
        ));
    }
    account(input)
}

fn list_vaults(input: &mut Fields) -> Checked {
    if input.contains_key("limit") {
        return Err(invalid(
            "The limit member is not supported by the simulator.",
        ));
    }
    account(input)
}

/// The documented shapes of a policy, which has one rule.
fn retrieval_policy(input: &mut Fields) -> Checked {
    let Some(Raw::Object(policy)) = input.get("Policy") else {
        return Err(refuse(
            "MissingParameterValueException",
            "Policy is required.",
        ));
    };
    let Some(Raw::Array(rules)) = policy.get("Rules").filter(|rules| count(rules) == 1) else {
        return Err(invalid("A data retrieval policy has exactly one rule."));
    };
    let none = Fields::new();
    let rule = match &rules[0] {
        Raw::Object(rule) => rule,
        _ => &none,
    };
    let bytes = rule.get("BytesPerHour");
    match text(rule, "Strategy") {
        "BytesPerHour" => {
            if bytes.and_then(whole).is_none_or(|limit| limit < 1) {
                return Err(invalid(
                    "The BytesPerHour strategy requires a BytesPerHour of at least 1.",
                ));
            }
        }
        "FreeTier" | "None" => {
            if bytes.is_some() {
                return Err(invalid(
                    "BytesPerHour applies only to the BytesPerHour strategy.",
                ));
            }
        }
        _ => {
            return Err(invalid("Strategy must be BytesPerHour, FreeTier or None."));
        }
    }
    account(input)
}

fn count(list: &Raw) -> usize {
    match list {
        Raw::Array(items) => items.len(),
        _ => 0,
    }
}

fn whole(number: &Raw) -> Option<i64> {
    match number {
        Raw::Number(digits) => digits.parse().ok(),
        _ => None,
    }
}

/// At most 1,024 printable ASCII characters.
fn printable(member: &str, text: &str) -> Checked {
    if text.len() > DESCRIPTION || text.chars().any(|c| !(' '..='~').contains(&c)) {
        return Err(invalid(format!(
            "{member} must be at most 1,024 printable ASCII characters (0x20 to 0x7E)."
        )));
    }
    Ok(())
}

/// Ask IAM about the named vault before anything about it, its archives or
/// its jobs is read.
fn authorize(q: &mut Lookup<'_, '_, '_, '_>) -> Result<String> {
    let arn = arn(q, "vault", text(q.input, "vaultName"))?;
    q.auth.authorize(&arn)?;
    Ok(arn)
}

fn vault(db: &rusqlite::Connection, arn: &str) -> Result<Row> {
    match read::find_arn(db, "glacier", arn) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(missing(format!("Vault not found for ARN: {arn}")).into())
        }
        found => found.map_err(Error::from),
    }
}

/// Jobs whose output is no longer held stop counting against the limits.
fn expire(tx: &rusqlite::Transaction<'_>, region: &str, now: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_glacier_jobs WHERE region=? AND expires_ms<=?",
        rusqlite::params![region, now],
    )?;
    Ok(())
}

/// Refuse bytes beyond what a Region holds in archives and job output.
fn room(tx: &rusqlite::Transaction<'_>, region: &str, more: usize) -> Result<()> {
    let used: i64 = tx.query_row(
        "SELECT coalesce((SELECT sum(size) FROM aws_glacier_archives WHERE region=?1),0)
 + coalesce((SELECT sum(length(output)) FROM aws_glacier_jobs WHERE region=?1),0)",
        [region],
        |row| row.get(0),
    )?;
    if used.saturating_add(more as i64) > REGION_BYTES {
        return Err(limit(
            "The simulator stores at most 32 MiB of archives and held job output per Region.",
        ));
    }
    Ok(())
}

fn limit(message: &str) -> Error {
    fault("limit", "", message).into()
}

fn marked(tx: &rusqlite::Transaction<'_>, arn: &str) -> Result<()> {
    tx.execute(
        "INSERT OR IGNORE INTO aws_glacier_vault_writes(vault) VALUES(?)",
        [arn],
    )?;
    Ok(())
}

fn millis(q: &Lookup<'_, '_, '_, '_>) -> i64 {
    q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}

/// An opaque URL-safe identifier of the documented length.
fn identifier(q: &mut Lookup<'_, '_, '_, '_>, length: usize) -> Result<String> {
    use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
    let mut bytes = vec![0; length];
    q.env
        .entropy
        .fill(&mut bytes)
        .map_err(|_| store::Error::Invalid("identifier"))?;
    let mut id = URL_SAFE_NO_PAD.encode(bytes);
    id.truncate(length);
    Ok(id)
}

fn blob(input: &Input, member: &str) -> Vec<u8> {
    match input.get(member) {
        Some(Canonical::Blob(bytes)) => bytes.clone(),
        _ => Vec::new(),
    }
}
