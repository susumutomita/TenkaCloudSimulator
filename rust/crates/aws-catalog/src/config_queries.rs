//! Config query hooks. Inputs have already passed the model validator,
//! with time bounds converted to epoch milliseconds by the caller.
use super::{Context, Fault, Result, capture, hex};
use md5::{Digest as _, Md5};
use rusqlite::{OptionalExtension, Row, Transaction, params};
use serde_json::{Value, json};
use sha2::{Digest as _, Sha256};
use std::collections::{BTreeMap, BTreeSet};

const HISTORY: &str = "GetResourceConfigHistory";
const LIST: &str = "ListDiscoveredResources";
const BATCH: &str = "BatchGetResourceConfig";
fn field<'a>(input: &'a Value, k: &str) -> Result<&'a str> {
    input[k]
        .as_str()
        .filter(|s| !s.is_empty())
        .ok_or(Fault::Invalid)
}
pub(super) struct Page {
    pub(super) limit: usize,
    pub(super) after: i64,
    prefix: String,
    token: &'static str,
}
impl Page {
    fn new(input: &Value, op: &str, ctx: &Context<'_>, scope: String) -> Result<Self> {
        Self::parse(
            input,
            op,
            ctx,
            scope,
            if op == HISTORY { 10 } else { 100 },
            "nextToken",
            "limit",
        )
    }
    pub(super) fn parse(
        input: &Value,
        op: &str,
        ctx: &Context<'_>,
        scope: String,
        default: usize,
        token: &'static str,
        size: &str,
    ) -> Result<Self> {
        let prefix =
            hex(&Sha256::digest(format!("{op}\0{}\0{scope}", ctx.region)))[..16].to_owned();
        let after = match input.get(token) {
            None => 0,
            Some(v) => {
                let suffix = v
                    .as_str()
                    .and_then(|s| s.strip_prefix(&prefix))
                    .filter(|s| s.len() == 16)
                    .ok_or(Fault::InvalidToken)?;
                let id = i64::from_str_radix(suffix, 16).map_err(|_| Fault::InvalidToken)?;
                if id < 0 || format!("{id:016x}") != suffix {
                    return Err(Fault::InvalidToken);
                }
                id
            }
        };
        let limit = match input.get(size) {
            Some(v) => v.as_u64().filter(|n| *n <= 100).ok_or(Fault::Invalid)? as usize,
            None => 0,
        };
        let limit = match limit {
            0 => default,
            n => n,
        };
        Ok(Self {
            limit,
            after,
            prefix,
            token,
        })
    }
    pub(super) fn render(&self, member: &str, mut values: Vec<(i64, Value)>) -> Value {
        let mut out = json!({});
        if values.len() > self.limit {
            values.truncate(self.limit);
            out[self.token] = json!(format!("{}{:016x}", self.prefix, values[self.limit - 1].0));
        }
        out[member] = Value::Array(values.into_iter().map(|(_, v)| v).collect());
        out
    }
}
fn item(r: &Row<'_>, ctx: &Context<'_>, full: bool) -> Result<(i64, Value)> {
    let state: i64 = r.get(0)?;
    let capture: i64 = r.get(1)?;
    let name: String = r.get(4)?;
    let status: String = r.get(6)?;
    let config: String = r.get(7)?;
    let mut out = json!({"version":"1.3","accountId":ctx.account,"configurationItemCaptureTime":capture as f64/1000.0,
 "configurationItemStatus":status,"configurationStateId":state.to_string(),"arn":r.get::<_,String>(5)?,
 "resourceType":r.get::<_,String>(2)?,"resourceId":r.get::<_,String>(3)?,"awsRegion":ctx.region});
    if !name.is_empty() {
        out["resourceName"] = json!(name)
    }
    if status != "ResourceDeleted" {
        out["configuration"] = json!(config)
    }
    if full {
        let tags: String = r.get(8)?;
        let parsed: BTreeMap<String, String> = serde_json::from_str(&tags)?;
        out["tags"] = json!(parsed);
        out["configurationItemMD5Hash"] =
            json!(format!("{:x}", Md5::digest(format!("{config}\0{tags}"))));
    }
    Ok((state, out))
}
struct History<'a> {
    ty: &'a str,
    id: &'a str,
    start: i64,
    end: i64,
    forward: bool,
    page: Page,
}
impl<'a> History<'a> {
    fn parse(ctx: &Context<'_>, v: &'a Value) -> Result<Self> {
        let ty = field(v, "resourceType")?;
        let id = field(v, "resourceId")?;
        let bound = |k: &str| {
            v.get(k)
                .map(|t| t.as_i64().ok_or(Fault::Invalid))
                .transpose()
        };
        let earlier = bound("earlierTime")?;
        let later = bound("laterTime")?;
        if earlier.is_some_and(|s| s >= later.unwrap_or(ctx.now_ms)) {
            return Err(Fault::InvalidTimeRange);
        }
        let start = earlier.unwrap_or(-1);
        let end = later.unwrap_or(i64::MAX);
        let forward = match v.get("chronologicalOrder") {
            None => false,
            Some(o) if o == "Reverse" => false,
            Some(o) if o == "Forward" => true,
            _ => return Err(Fault::Invalid),
        };
        let upper = later.map_or_else(|| "now".into(), |t| t.to_string());
        let page = Page::new(
            v,
            HISTORY,
            ctx,
            format!("{ty}\0{id}\0{start}\0{upper}\0{forward}"),
        )?;
        Ok(Self {
            ty,
            id,
            start,
            end,
            forward,
            page,
        })
    }
    fn get(self, tx: &Transaction<'_>, ctx: &Context<'_>) -> Result<Value> {
        if !tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_config_resources WHERE region=? AND resource_type=? AND resource_id=?)",
 [ctx.region,self.ty,self.id],|r|r.get::<_,bool>(0))?{return Err(Fault::NotDiscovered)}
        let mut sql="SELECT state_id,capture_ms,resource_type,resource_id,resource_name,arn,status,configuration,tags
 FROM aws_config_items WHERE region=?1 AND resource_type=?2 AND resource_id=?3
 AND capture_ms>=?4 AND capture_ms<=?5".to_owned();
        sql.push_str(if self.forward {
            " AND state_id>?6 ORDER BY state_id LIMIT ?7"
        } else {
            " AND (?6=0 OR state_id<?6) ORDER BY state_id DESC LIMIT ?7"
        });
        let mut stmt = tx.prepare(&sql)?;
        let mut rows = stmt.query(params![
            ctx.region,
            self.ty,
            self.id,
            self.start,
            self.end,
            self.page.after,
            self.page.limit as i64 + 1
        ])?;
        let mut values = Vec::new();
        while let Some(row) = rows.next()? {
            values.push(item(row, ctx, true)?)
        }
        Ok(self.page.render("configurationItems", values))
    }
}
struct List<'a> {
    ty: &'a str,
    name: Option<&'a str>,
    ids: BTreeSet<&'a str>,
    deleted: bool,
    page: Page,
}
impl<'a> List<'a> {
    fn parse(ctx: &Context<'_>, v: &'a Value) -> Result<Self> {
        let ty = field(v, "resourceType")?;
        let name = v
            .get("resourceName")
            .map(|x| x.as_str().ok_or(Fault::Invalid))
            .transpose()?;
        let deleted = v["includeDeletedResources"] == true;
        let mut ids = BTreeSet::new();
        if let Some(values) = v.get("resourceIds") {
            if name.is_some() {
                return Err(Fault::Invalid);
            }
            for id in values
                .as_array()
                .filter(|a| (1..=20).contains(&a.len()))
                .ok_or(Fault::Invalid)?
            {
                ids.insert(id.as_str().ok_or(Fault::Invalid)?);
            }
        }
        let mut scope = format!(
            "{ty}\0{deleted}\0{}\0{}",
            name.is_some(),
            name.unwrap_or_default()
        );
        for id in &ids {
            scope.push('\0');
            scope.push_str(id)
        }
        let page = Page::new(v, LIST, ctx, scope)?;
        Ok(Self {
            ty,
            name,
            ids,
            deleted,
            page,
        })
    }
    fn get(self, tx: &Transaction<'_>, ctx: &Context<'_>) -> Result<Value> {
        let mut stmt = tx.prepare(
            "SELECT rowid,resource_id,resource_name,deleted_ms FROM aws_config_resources
 WHERE region=? AND resource_type=? AND rowid>? ORDER BY rowid",
        )?;
        let mut rows = stmt.query(params![ctx.region, self.ty, self.page.after])?;
        let mut values = Vec::new();
        while let Some(row) = rows.next()? {
            let id: String = row.get(1)?;
            let name: String = row.get(2)?;
            let gone: Option<i64> = row.get(3)?;
            if gone.is_some() && !self.deleted
                || self.name.is_some_and(|n| n != name)
                || !self.ids.is_empty() && !self.ids.contains(id.as_str())
            {
                continue;
            }
            let mut out = json!({"resourceType":self.ty,"resourceId":id});
            if !name.is_empty() {
                out["resourceName"] = json!(name)
            }
            if let Some(ms) = gone {
                out["resourceDeletionTime"] = json!(ms as f64 / 1000.)
            }
            values.push((row.get(0)?, out));
            if values.len() > self.page.limit {
                break;
            }
        }
        Ok(self.page.render("resourceIdentifiers", values))
    }
}
fn batch(tx: &Transaction<'_>, ctx: &Context<'_>, keys: &[(&str, &str)]) -> Result<Value> {
    let mut stmt=tx.prepare("SELECT i.state_id,i.capture_ms,i.resource_type,i.resource_id,i.resource_name,i.arn,i.status,i.configuration,i.tags
 FROM aws_config_resources r JOIN aws_config_items i ON i.state_id=r.latest_state
 AND i.region=r.region AND i.resource_type=r.resource_type AND i.resource_id=r.resource_id
 WHERE r.region=? AND r.resource_type=? AND r.resource_id=? AND r.deleted_ms IS NULL")?;
    let mut out = Vec::new();
    let mut seen = BTreeSet::new();
    for &(ty, id) in keys {
        if seen.insert((ty, id))
            && let Some(value) = stmt
                .query_row([ctx.region, ty, id], |row| Ok(item(row, ctx, false)))
                .optional()?
        {
            out.push(value?.1)
        }
    }
    Ok(json!({"baseConfigurationItems":out,"unprocessedResourceKeys":[]}))
}
/// Authorize before any reads. Invoke the host's rule evaluator after
/// capture even with a stopped recorder. Any error aborts the caller's tx.
pub fn execute(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    op: &str,
    v: &Value,
    allow: impl FnOnce(&str, &str) -> bool,
    evaluate: impl FnOnce(&Transaction<'_>, &Context<'_>) -> Result<()>,
) -> Result<Value> {
    if !matches!(op, HISTORY | LIST | BATCH) {
        return Err(Fault::Invalid);
    }
    if !allow(&format!("config:{op}"), "*") {
        return Err(Fault::Denied);
    }
    let sync = || {
        capture(tx, ctx)?;
        evaluate(tx, ctx)
    };
    match op {
        HISTORY => {
            let query = History::parse(ctx, v)?;
            sync()?;
            query.get(tx, ctx)
        }
        LIST => {
            let query = List::parse(ctx, v)?;
            sync()?;
            query.get(tx, ctx)
        }
        _ => {
            let mut keys = Vec::new();
            for key in v["resourceKeys"]
                .as_array()
                .filter(|a| (1..=100).contains(&a.len()))
                .ok_or(Fault::Invalid)?
            {
                keys.push((field(key, "resourceType")?, field(key, "resourceId")?))
            }
            sync()?;
            batch(tx, ctx, &keys)
        }
    }
}
