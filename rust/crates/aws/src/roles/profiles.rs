//! Profile authorization and generation checks share an immediate transaction.
use super::{Params, Result, Role, caller, document, failure, get, rules, store, xml};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rules::profiles::PREFIX;
use rusqlite::{Connection, OptionalExtension, Transaction, TransactionBehavior};
use serde::{Deserialize, Serialize};
use tenka_sim_core::{
    Host,
    policy::{Decision, PolicyContext},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) mod state;

#[derive(PartialEq, Eq)]
pub(super) struct Profile {
    pub(super) name: String,
    pub(super) id: String,
    pub(super) created: String,
    pub(super) deleted: bool,
    pub(super) role: Option<Role>,
}
impl Profile {
    fn fields(&self) -> String {
        let roles = self
            .role
            .as_ref()
            .map(|role| format!("<member>{}</member>", xml::fields(role)))
            .unwrap_or_default();
        format!(
            "<Path>/</Path><InstanceProfileName>{0}</InstanceProfileName><InstanceProfileId>{1}</InstanceProfileId><Arn>{PREFIX}{0}</Arn><CreateDate>{2}</CreateDate><Roles>{roles}</Roles>",
            self.name, self.id, self.created
        )
    }
    fn single(&self) -> String {
        format!("<InstanceProfile>{}</InstanceProfile>", self.fields())
    }
}

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
struct Marker {
    action: String,
    role_id: String,
    role_name: String,
    after: String,
}
impl Marker {
    fn encode(&self) -> Result<String> {
        Ok(URL_SAFE_NO_PAD.encode(serde_json::to_vec(self).map_err(|_| failure())?))
    }
    fn resume(&mut self, raw: &str) -> Result<()> {
        if raw.is_empty() {
            return Ok(());
        }
        let bad = || {
            rules::Error::new(
                "InvalidInput",
                "Invalid or mismatched instance profile pagination marker.",
            )
        };
        if raw.len() > 1024 {
            return Err(bad().into());
        }
        let seen: Marker = serde_json::from_slice(&URL_SAFE_NO_PAD.decode(raw).map_err(|_| bad())?)
            .map_err(|_| bad())?;
        if seen.action != self.action
            || seen.role_id != self.role_id
            || seen.role_name != self.role_name
            || !rules::inline_name(&seen.after)
            || seen.after != seen.after.to_ascii_lowercase()
            || seen.encode()? != raw
        {
            return Err(bad().into());
        }
        self.after = seen.after;
        Ok(())
    }
}

fn list(
    tx: &Transaction<'_>,
    action: &str,
    role: Option<&Role>,
    max: usize,
    raw: &str,
) -> Result<String> {
    let mut marker = Marker {
        action: action.into(),
        role_id: role.map(|r| r.id.clone()).unwrap_or_default(),
        role_name: role.map(|r| r.name.clone()).unwrap_or_default(),
        after: String::new(),
    };
    marker.resume(raw)?;
    if let Some(role) = role {
        state::native(role)?
    }
    let mut stmt=tx.prepare("SELECT name FROM aws_iam_instance_profiles WHERE deleted=0 AND name>? COLLATE NOCASE AND (?='' OR EXISTS(SELECT 1 FROM aws_iam_instance_profile_roles m WHERE m.profile_name=aws_iam_instance_profiles.name AND m.role_name=?)) ORDER BY name COLLATE NOCASE LIMIT ?")?;
    let rows = stmt
        .query_map(
            (
                &marker.after,
                &marker.role_name,
                &marker.role_name,
                max as i64 + 1,
            ),
            |row| row.get::<_, String>(0),
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut out = String::from("<InstanceProfiles>");
    for (i, name) in rows.iter().enumerate() {
        let p = state::read(tx, name)?
            .filter(|p| !p.deleted)
            .ok_or_else(failure)?;
        if i < max {
            out.push_str(&format!("<member>{}</member>", p.fields()));
            marker.after = p.name.to_ascii_lowercase();
        }
    }
    let more = rows.len() > max;
    out.push_str(&format!(
        "</InstanceProfiles><IsTruncated>{more}</IsTruncated>"
    ));
    if more {
        out.push_str(&format!("<Marker>{}</Marker>", marker.encode()?))
    }
    Ok(out)
}

pub(super) fn dispatch(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    action: &str,
    params: &Params,
    header: &mut Option<&'static str>,
    proof: Option<&crate::sdk::Verified>,
) -> Result<Option<String>> {
    let max = rules::profiles::validate(action, params)?;
    let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;
    let name = params
        .get("InstanceProfileName")
        .map(String::as_str)
        .unwrap_or_default();
    let profile = if name.is_empty() {
        Ok(None)
    } else {
        state::read(&tx, name)
    };
    let role = params.get("RoleName").map(|n| get(&tx, n)).transpose();
    let resource = match action {
        "ListInstanceProfiles" => "*".into(),
        "ListInstanceProfilesForRole" => role
            .as_ref()
            .ok()
            .and_then(Option::as_ref)
            .map(Role::arn)
            .unwrap_or_else(|| format!("{}{}", rules::PREFIX, params["RoleName"])),
        "CreateInstanceProfile" => format!("{PREFIX}{name}"),
        _ => format!(
            "{PREFIX}{}",
            profile
                .as_ref()
                .ok()
                .and_then(Option::as_ref)
                .filter(|p| !p.deleted)
                .map_or(name, |p| p.name.as_str())
        ),
    };
    let snapshot = caller(&tx, host, principal, proof)?;
    let mut allow = |op: &str, arn: &str| -> Result<()> {
        let mut values = PolicyContext::new();
        if let Some(proof) = proof {
            values.insert("aws:userid".into(), proof.caller().0.into());
        }
        if op == "iam:PassRole" {
            values.insert("iam:PassedToService".into(), "ec2.amazonaws.com".into());
        }
        let decision = snapshot.decision_known(op, arn, &values, &[]);
        *header = Some(decision.as_str());
        if decision != Decision::Allowed {
            return Err(rules::Error::new(
                "AccessDenied",
                format!("IAM evaluation: {}", decision.as_str()),
            )
            .into());
        }
        Ok(())
    };
    allow(&format!("iam:{action}"), &resource)?;
    let profile = profile?;
    let response = match action {
        "CreateInstanceProfile" => Some(state::create(&tx, host, name, profile.as_ref())?.single()),
        "ListInstanceProfiles" | "ListInstanceProfilesForRole" => Some(list(
            &tx,
            action,
            role?.as_ref(),
            max,
            params.get("Marker").map(String::as_str).unwrap_or_default(),
        )?),
        _ => {
            let p = profile
                .filter(|p| !p.deleted)
                .ok_or_else(|| rules::Error::missing("The instance profile does not exist."))?;
            let role = role?;
            if action == "GetInstanceProfile" {
                Some(p.single())
            } else {
                if action == "AddRoleToInstanceProfile" {
                    allow("iam:PassRole", &role.as_ref().ok_or_else(failure)?.arn())?
                }
                state::change(&tx, p, action, role)?;
                None
            }
        }
    };
    tx.commit()?;
    Ok(response)
}
