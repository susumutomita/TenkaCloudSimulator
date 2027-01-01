//! Credentials that a virtual machine finds at its metadata address. They
//! belong to the role that its instance profile holds now.
//! https://docs.aws.amazon.com/AWSEC2/latest/UserGuide/instance-metadata-security-credentials.html
use super::{
    Authority, Session,
    sessions::{Alive, Issued},
};
use crate::{ec2::lease::Owner, roles};
use anyhow::{Result, anyhow};
use rusqlite::Connection;
use serde::Serialize;
use std::{collections::BTreeMap, sync::Mutex};
use tenka_sim_core::Host;
use time::{Duration, OffsetDateTime, format_description::BorrowedFormatItem, macros};

const LIFE: i64 = 6 * 3600;
const RENEW: Duration = Duration::HOUR;
const PATH: &str = "/latest/meta-data/iam/security-credentials";
const STAMP: &[BorrowedFormatItem<'_>] =
    macros::format_description!("[year]-[month]-[day]T[hour]:[minute]:[second]Z");

#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Info<'a> {
    code: &'a str,
    last_updated: String,
    instance_profile_arn: String,
    instance_profile_id: &'a str,
}
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Refusal<'a> {
    code: &'a str,
    message: String,
    last_updated: String,
}
#[derive(Serialize)]
#[serde(rename_all = "PascalCase")]
struct Credentials<'a> {
    code: &'a str,
    last_updated: String,
    #[serde(rename = "Type")]
    kind: &'a str,
    access_key_id: &'a str,
    secret_access_key: &'a str,
    token: &'a str,
    expiration: String,
}

struct Given {
    role: String,
    since: OffsetDateTime,
    issued: Issued,
}
/// One set for each machine, the same one until an hour before its end.
#[derive(Default)]
pub struct Instances(Mutex<BTreeMap<String, Given>>);

fn stamp(time: OffsetDateTime) -> Result<String> {
    Ok(time.format(STAMP)?)
}

impl Issued {
    fn document(&self, since: OffsetDateTime) -> Result<String> {
        Ok(serde_json::to_string_pretty(&Credentials {
            code: "Success",
            last_updated: stamp(since)?,
            kind: "AWS-HMAC",
            access_key_id: &self.key,
            secret_access_key: &self.secret,
            token: &self.token,
            expiration: stamp(self.expires)?,
        })?)
    }
}

impl Authority {
    /// What CloudShell finds at its metadata address: other credentials for
    /// the role session of the person who opened it. They end with it, and as
    /// soon as `alive` says no.
    pub fn shell(&self, session: &Session, alive: Alive, host: &dyn Host) -> Result<String> {
        let since = OffsetDateTime::from_unix_timestamp_nanos(host.unix_nanos())?;
        let mut lent = session.clone();
        lent.alive = Some(alive);
        self.keep(lent, host)
            .ok_or_else(|| anyhow!("no credentials for CloudShell"))?
            .document(since)
    }
}

impl Instances {
    /// Nothing for a path that the metadata does not have, and for a machine
    /// without a role.
    pub fn answer(
        &self,
        authority: &Authority,
        db: &mut Connection,
        host: &dyn Host,
        owner: &Owner,
        path: &str,
    ) -> Result<Option<String>> {
        let name = path.strip_prefix(PATH);
        if owner.profile_name.is_empty() || name.is_none() && path != "/latest/meta-data/iam/info" {
            return Ok(None);
        }
        let tx = db.transaction()?;
        let found = roles::instance_role(&tx, &owner.profile_name, &owner.profile_id)
            .map_err(|e| anyhow!(e.message))?;
        drop(tx);
        let Some((role, trusted)) = found else {
            return Ok(None);
        };
        let now =
            OffsetDateTime::from_unix_timestamp_nanos(i128::from(host.unix_millis()) * 1_000_000)?;
        let text = match name {
            None => serde_json::to_string_pretty(&Info {
                code: "Success",
                last_updated: stamp(now)?,
                instance_profile_arn: format!(
                    "arn:aws:iam::{}:instance-profile/{}",
                    owner.account, owner.profile_name
                ),
                instance_profile_id: &owner.profile_id,
            })?,
            Some("" | "/") => role.name,
            Some(name) if name.strip_prefix('/') != Some(&role.name) => return Ok(None),
            Some(_) if !trusted => serde_json::to_string_pretty(&Refusal {
                code: "AssumeRoleUnauthorizedAccess",
                message: format!(
                    "EC2 cannot assume the role {}.  Please see documentation at https://docs.aws.amazon.com/IAM/latest/UserGuide/troubleshoot_iam-ec2.html#troubleshoot_iam-ec2_errors-info-doc.",
                    role.name
                ),
                last_updated: stamp(now)?,
            })?,
            Some(_) => {
                let mut all = self.0.lock().map_err(|_| anyhow!("credentials"))?;
                all.retain(|_, g| now < g.issued.expires - RENEW);
                if all.get(&owner.instance).is_none_or(|g| g.role != role.id) {
                    let issued = authority
                        .issue(&role, &owner.instance, LIFE, host)
                        .ok_or_else(|| anyhow!("no session for the role of the instance"))?;
                    let given = Given {
                        role: role.id,
                        since: now,
                        issued,
                    };
                    all.insert(owner.instance.clone(), given);
                }
                let Given { since, issued, .. } = &all[&owner.instance];
                issued.document(*since)?
            }
        };
        Ok(Some(text))
    }
}
