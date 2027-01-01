//! The tag mutability of one repository, for the form in the console. Saving
//! needs the revision that the form showed, so it never overwrites a change
//! that somebody else made since.
use super::store;
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use rusqlite::{Connection, TransactionBehavior};
use sha2::Sha256;
use tenka_sim_aws_catalog::{
    attach::text,
    raw::Raw,
    store::{Row, write},
};
pub use tenka_sim_rules::aws::ecr::SettingRefusal as Refusal;
use tenka_sim_rules::{
    aws::{ACCOUNT, REGIONS, ecr as rules},
    policy::ADMINISTRATOR,
};

#[cfg(test)]
mod tests;

const PREFIX: &str = "ecr-tm-v1.";
const MODE: &str = "imageTagMutability";

/// One exact repository. Each part must fit the others.
pub struct Target {
    pub region: String,
    pub registry: String,
    pub name: String,
    pub arn: String,
}
impl Target {
    fn exact(&self) -> bool {
        self.registry == ACCOUNT
            && REGIONS.contains(&self.region.as_str())
            && rules::repository_name(&self.name)
            && self.arn == rules::arn(&self.region, ACCOUNT, &self.name)
    }
}

#[derive(Debug, PartialEq)]
pub struct Setting {
    pub mode: String,
    pub revision: String,
}

/// The form of one running Simulator. Its key signs the revisions.
pub struct Editor(pub [u8; 32]);

fn unavailable<E>(_: E) -> Refusal {
    Refusal::Unavailable
}

/// The repository, whose row must name it in every place.
fn stored(db: &Connection, target: &Target) -> Result<Option<Row>, Refusal> {
    let row = store::known(db, &target.region, &target.name).map_err(unavailable)?;
    let consistent = |row: &Row| {
        row.arn == target.arn
            && row.name == target.name
            && text(&row.document, "repositoryName") == target.name
            && text(&row.document, "repositoryArn") == target.arn
            && text(&row.document, "registryId") == target.registry
            && row.seq > 0
            && row.generation > 0
    };
    match row {
        Some(row) if !consistent(&row) => Err(Refusal::Unavailable),
        row => Ok(row),
    }
}

fn editable(row: &Row) -> Result<&str, Refusal> {
    let mode = text(&row.document, MODE);
    let filters = "imageTagMutabilityExclusionFilters";
    if !rules::plain_mode(mode) || row.document.contains_key(filters) {
        return Err(Refusal::ReadOnly);
    }
    Ok(mode)
}

impl Editor {
    /// The setting of a repository and the revision that saving needs.
    pub fn select(&self, db: &Connection, target: &Target) -> Result<Setting, Refusal> {
        if !target.exact() {
            return Err(Refusal::Invalid);
        }
        let row = stored(db, target)?.ok_or(Refusal::Missing)?;
        self.setting(&row)
    }

    pub fn update(
        &self,
        db: &mut Connection,
        target: &Target,
        revision: &str,
        mode: &str,
    ) -> Result<Setting, Refusal> {
        if !target.exact() {
            return Err(Refusal::Invalid);
        }
        if revision.is_empty() {
            return Err(Refusal::RevisionRequired);
        }
        let revision = revision
            .strip_prefix(PREFIX)
            .and_then(|code| URL_SAFE_NO_PAD.decode(code).ok())
            .filter(|code| code.len() == 32 && rules::plain_mode(mode))
            .ok_or(Refusal::Invalid)?;
        let tx = db
            .transaction_with_behavior(TransactionBehavior::Immediate)
            .map_err(unavailable)?;
        let mut row = stored(&tx, target)?.ok_or(Refusal::Stale)?;
        self.sign(&row)?
            .verify_slice(&revision)
            .map_err(|_| Refusal::Stale)?;
        editable(&row)?;
        row.document.insert(MODE.into(), Raw::String(mode.into()));
        write::update_row(&tx, &row).map_err(unavailable)?;
        tx.commit().map_err(unavailable)?;
        row.generation += 1;
        self.setting(&row)
    }

    fn setting(&self, row: &Row) -> Result<Setting, Refusal> {
        let code = self.sign(row)?.finalize().into_bytes();
        Ok(Setting {
            mode: editable(row)?.into(),
            revision: format!("{PREFIX}{}", URL_SAFE_NO_PAD.encode(code)),
        })
    }

    /// The sequence number tells a repository from a later one with its name.
    fn sign(&self, row: &Row) -> Result<Hmac<Sha256>, Refusal> {
        let mut mac = Hmac::<Sha256>::new_from_slice(&self.0).map_err(unavailable)?;
        for part in [
            PREFIX,
            ADMINISTRATOR,
            ACCOUNT,
            &row.region,
            &row.arn,
            &row.id,
        ] {
            mac.update(part.as_bytes());
            mac.update(b"\0");
        }
        mac.update(&row.seq.to_be_bytes());
        mac.update(&row.generation.to_be_bytes());
        Ok(mac)
    }
}
