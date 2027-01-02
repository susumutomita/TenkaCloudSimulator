//! WorkSpaces Instances inventory from persisted metadata, with no provisioning.
use super::*;
use rusqlite::OptionalExtension;
use serde_json::json;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "workspaces-instances.ListRegions.handle",
        Hook::Handle(list),
    ),
    (
        "workspaces-instances.ListWorkspaceInstances.handle",
        Hook::Handle(list),
    ),
    (
        "workspaces-instances.GetWorkspaceInstance.handle",
        Hook::Handle(get),
    ),
    (
        "workspaces-instances.ListTagsForResource.handle",
        Hook::Handle(get),
    ),
];

// Keep the Go catalog's reference order for position-based region pages.
const REGIONS: &[&str] = &[
    "us-east-1",
    "us-east-2",
    "us-west-2",
    "af-south-1",
    "ap-east-1",
    "ap-southeast-5",
    "ap-south-1",
    "ap-northeast-2",
    "ap-southeast-1",
    "ap-southeast-2",
    "ap-northeast-1",
    "ca-central-1",
    "eu-central-1",
    "eu-west-1",
    "eu-west-2",
    "eu-west-3",
    "eu-south-2",
    "me-central-1",
    "il-central-1",
    "sa-east-1",
];

struct Instance {
    id: String,
    seq: i64,
    created: i64,
    deleted: Option<i64>,
    tags: Vec<Value>,
}

impl Instance {
    fn scan(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        let raw: String = row.get(4)?;
        let tags = serde_json::from_str(&raw).map_err(|e| {
            rusqlite::Error::FromSqlConversionFailure(4, rusqlite::types::Type::Text, Box::new(e))
        })?;
        Ok(Self {
            id: row.get(0)?,
            seq: row.get(1)?,
            created: row.get(2)?,
            deleted: row.get(3)?,
            tags,
        })
    }
    fn state(&self, now: i128) -> Option<&'static str> {
        // A transition takes three seconds. Retain deallocated rows for one hour.
        if let Some(ms) = self.deleted {
            return match now - i128::from(ms) {
                ..3000 => Some("DEALLOCATING"),
                3000..3603000 => Some("DEALLOCATED"),
                _ => None,
            };
        }
        Some(if now - i128::from(self.created) < 3000 {
            "ALLOCATING"
        } else {
            "ALLOCATED"
        })
    }
    fn summary(&self, state: &str) -> Value {
        json!({"WorkspaceInstanceId":self.id,"ProvisionState":state})
    }
}

fn get(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["WorkspaceInstanceId"])?;
    let id = attach::text(q.input, "WorkspaceInstanceId");
    let region = &q.call.region;
    q.auth.authorize(&format!(
        "arn:aws:workspaces-instances:{region}:{}:workspaceinstance/{id}",
        q.env.account
    ))?;
    let instance =
        q.db.query_row(
            "SELECT id,seq,created_ms,deleted_ms,tags FROM aws_wsi_instances
         WHERE region=? AND id=?",
            [region.as_str(), id],
            Instance::scan,
        )
        .optional()?;
    if let Some(i) = instance
        && let Some(state) = i.state(q.env.now.unix_timestamp_nanos().div_euclid(1_000_000))
    {
        let answer = if q.call.name == "ListTagsForResource" {
            json!({"Tags":i.tags})
        } else {
            i.summary(state)
        };
        return attach::reply(q, &answer);
    }
    let mut error = attach::fault(
        "notfound",
        "ResourceNotFoundException",
        format!("WorkspaceInstance {id} was not found."),
    );
    error.fields = attach::document(&json!({"ResourceId":id,"ResourceType":"WorkspaceInstance"}))?;
    Err(error.into())
}

fn list(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    attach::only(q, &["MaxResults", "NextToken", "ProvisionStates"])?;
    let call = q.call;
    let mut states = Vec::new();
    if let Some(Raw::Array(items)) = q.input.get("ProvisionStates") {
        for item in items {
            let Raw::String(state) = item else {
                return Err(crate::authorize::internal().into());
            };
            states.push(state.as_str());
        }
    }
    states.sort_unstable();
    let scope = format!("{}\0{}", call.principal, states.join(","));
    let invalid = || {
        attach::fault(
            "validation",
            "ValidationException",
            "NextToken is not valid for this request.",
        )
    };
    let after = match q.input.get("NextToken") {
        Some(Raw::String(t)) => {
            page::page_after(t, call.name, &call.region, &scope).ok_or_else(invalid)?
        }
        _ => 0,
    };
    let limit = match q.input.get("MaxResults") {
        Some(Raw::Number(n)) => n
            .parse::<usize>()
            .ok()
            .filter(|n| (1..=25).contains(n))
            .ok_or_else(|| {
                attach::refuse(
                    "ValidationException",
                    "MaxResults must be between 1 and 25.",
                )
            })?,
        _ => 25,
    };
    let mut answer = json!({});
    let token = |last| Value::String(page::page_token(call.name, &call.region, &scope, last));
    if call.name == "ListRegions" {
        let start = usize::try_from(after)
            .ok()
            .filter(|i| *i <= REGIONS.len())
            .ok_or_else(invalid)?;
        q.auth.authorize("*")?;
        let end = (start + limit).min(REGIONS.len());
        answer["Regions"] = Value::Array(
            REGIONS[start..end]
                .iter()
                .map(|s| json!({"RegionName":s}))
                .collect(),
        );
        if end < REGIONS.len() {
            answer["NextToken"] = token(end as i64);
        }
    } else {
        q.auth.authorize("*")?;
        let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000);
        let mut query = q.db.prepare(
            "SELECT id,seq,created_ms,deleted_ms,tags FROM aws_wsi_instances
             WHERE region=? AND seq>? ORDER BY seq",
        )?;
        let mut items = Vec::new();
        let mut last = after;
        for row in query.query_map(rusqlite::params![call.region, after], Instance::scan)? {
            let i = row?;
            let Some(state) = i.state(now) else { continue };
            if !states.is_empty() && !states.contains(&state) {
                continue;
            }
            if items.len() == limit {
                answer["NextToken"] = token(last);
                break;
            }
            last = i.seq;
            items.push(i.summary(state));
        }
        answer["WorkspaceInstances"] = Value::Array(items);
    }
    attach::reply(q, &answer)
}
