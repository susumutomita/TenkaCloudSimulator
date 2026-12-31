//! Value-only configuration rules. Internal replay fields are never projected.
use super::{Error, INTERNAL, INVALID, Result, encode, timestamp};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};
use std::collections::BTreeMap;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
struct Region {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    sse_kms_key_id: String,
    status: String,
    status_update_date_time: String,
}
impl Region {
    fn active(spec: &Value, now: &str) -> Result<Self> {
        if !spec.is_object() {
            return Err(INVALID);
        }
        Ok(Self {
            sse_kms_key_id: spec["sseKmsKeyId"].as_str().unwrap_or_default().to_owned(),
            status: "ACTIVE".into(),
            status_update_date_time: now.into(),
        })
    }
}
#[derive(Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Document {
    pub arn: String,
    created_by: String,
    created_time: String,
    deletion_protected: bool,
    last_modified_by: String,
    last_modified_time: String,
    region_map: BTreeMap<String, Region>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub simulator_fingerprint: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub simulator_token: String,
    status: String,
}
pub(super) enum Change<'a> {
    Protection(bool),
    Add(&'a str, &'a Value),
    Remove(&'a str),
}
impl<'a> Change<'a> {
    pub fn parse(op: &str, v: &'a Value, regions: &[&str]) -> Result<Self> {
        if op == "UpdateDeletionProtection" {
            return Ok(Self::Protection(
                v["deletionProtected"].as_bool().ok_or(INVALID)?,
            ));
        }
        let [action] = v["actions"].as_array().ok_or(INVALID)?.as_slice() else {
            return Err(INVALID);
        };
        let action = action.as_object().filter(|a| a.len() == 1).ok_or(INVALID)?;
        let (kind, spec) = action.iter().next().ok_or(INVALID)?;
        let name = spec["regionName"]
            .as_str()
            .filter(|s| regions.contains(s))
            .ok_or(INVALID)?;
        match kind.as_str() {
            "addRegionAction" => Ok(Self::Add(name, spec)),
            "deleteRegionAction" => Ok(Self::Remove(name)),
            _ => Err(INVALID),
        }
    }
}
fn nanos(s: &str) -> Result<i128> {
    Ok(OffsetDateTime::parse(s, &Rfc3339)
        .map_err(|_| INTERNAL)?
        .unix_timestamp_nanos())
}
pub(super) fn seconds(s: &str) -> Result<Value> {
    Ok(json!(nanos(s)?.div_euclid(1_000_000) as f64 / 1000.0))
}
impl Document {
    pub fn new(
        arn: &str,
        regions: &Map<String, Value>,
        principal: &str,
        now_ms: i64,
        token: &str,
        fingerprint: String,
    ) -> Result<Self> {
        let now = timestamp(now_ms)?;
        let mut region_map = BTreeMap::new();
        for (name, spec) in regions {
            region_map.insert(name.clone(), Region::active(spec, &now)?);
        }
        Ok(Self {
            arn: arn.into(),
            created_by: principal.into(),
            created_time: now.clone(),
            deletion_protected: false,
            last_modified_by: principal.into(),
            last_modified_time: now,
            region_map,
            simulator_fingerprint: if token.is_empty() {
                String::new()
            } else {
                fingerprint
            },
            simulator_token: token.into(),
            status: "ACTIVE".into(),
        })
    }
    pub fn stored(&self) -> Result<String> {
        let raw = encode(self)?;
        if raw.len() > 64 * 1024 {
            return Err(Error::ServiceQuotaExceededException);
        }
        Ok(raw)
    }
    pub fn apply(&mut self, change: Change<'_>, principal: &str, now_ms: i64) -> Result<()> {
        let now = timestamp(now_ms)?;
        match change {
            Change::Protection(enabled) => self.deletion_protected = enabled,
            Change::Add(name, spec) => {
                if self.region_map.contains_key(name) || self.region_map.len() >= 3 {
                    return Err(INVALID);
                }
                self.region_map
                    .insert(name.into(), Region::active(spec, &now)?);
            }
            Change::Remove(name) => {
                let region = self.region_map.get(name).ok_or(INVALID)?;
                let age = i128::from(now_ms) * 1_000_000 - nanos(&region.status_update_date_time)?;
                if age < 86_400_000_000_000 {
                    return Err(Error::ConflictException);
                }
                if self.region_map.len() == 1 {
                    return Err(INVALID);
                }
                self.region_map.remove(name);
            }
        }
        self.last_modified_by = principal.into();
        self.last_modified_time = now;
        Ok(())
    }
    pub fn view(&self) -> Result<Value> {
        let mut regions = Map::new();
        for (name, info) in &self.region_map {
            let mut output = json!(info);
            output["statusUpdateDateTime"] = seconds(&info.status_update_date_time)?;
            regions.insert(name.clone(), output);
        }
        Ok(
            json!({"arn":self.arn,"createdBy":self.created_by,"createdTime":seconds(&self.created_time)?,
 "deletionProtected":self.deletion_protected,"lastModifiedBy":self.last_modified_by,
 "lastModifiedTime":seconds(&self.last_modified_time)?,"regionMap":regions,"status":self.status}),
        )
    }
}
