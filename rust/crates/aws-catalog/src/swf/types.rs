//! Inert workflow and activity type definitions in the domain's Region.
use super::*;

struct Definition {
    name: String,
    version: String,
    status: String,
    description: String,
    config: String,
    created: i64,
    deprecated: Option<i64>,
}
const COLUMNS: &str = "name,version,status,description,config,created_ms,deprecated_ms";
impl Definition {
    fn read(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            name: row.get(0)?,
            version: row.get(1)?,
            status: row.get(2)?,
            description: row.get(3)?,
            config: row.get(4)?,
            created: row.get(5)?,
            deprecated: row.get(6)?,
        })
    }
    fn effective(&self, d: &Domain) -> &str {
        if d.status == "DEPRECATED" {
            "DEPRECATED"
        } else {
            &self.status
        }
    }
    fn info(&self, member: &str, d: &Domain) -> Value {
        let mut v = json!({"status":self.effective(d),"creationDate":self.created as f64/1000.0});
        v[member] = json!({"name":self.name,"version":self.version});
        if !self.description.is_empty() {
            v["description"] = json!(self.description)
        }
        if let Some(at) = self.deprecated.or(d.deprecated) {
            v["deprecationDate"] = json!(at as f64 / 1000.0)
        }
        v
    }
    fn config(&self) -> Result<Value> {
        let cfg: Value = serde_json::from_str(&self.config).map_err(|_| internal())?;
        if !cfg.is_object() {
            return Err(internal().into());
        }
        if cfg.get("defaultLambdaRole").is_some() {
            return Err(unavailable().into());
        }
        Ok(cfg)
    }
}

fn config(input: &Value) -> Result<String> {
    if input.get("defaultLambdaRole").is_some() {
        return Err(unavailable().into());
    }
    let mut out = json!({});
    for field in [
        "defaultTaskStartToCloseTimeout",
        "defaultTaskList",
        "defaultTaskPriority",
        "defaultExecutionStartToCloseTimeout",
        "defaultChildPolicy",
        "defaultTaskHeartbeatTimeout",
        "defaultTaskScheduleToStartTimeout",
        "defaultTaskScheduleToCloseTimeout",
    ] {
        let Some(value) = input.get(field) else {
            continue;
        };
        let s = text(input, field);
        if field.ends_with("Timeout") {
            if s.is_empty() {
                continue;
            }
            duration(field, s, field != "defaultExecutionStartToCloseTimeout")?;
        }
        if field == "defaultTaskPriority" && !s.is_empty() && s.parse::<i32>().is_err() {
            return Err(invalid(
                "taskPriority must be an integer between -2147483648 and 2147483647.",
            )
            .into());
        }
        out[field] = value.clone();
    }
    Ok(out.to_string())
}

pub(super) fn handle(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    let op = q.call.name;
    let kind = if op.contains("Workflow") {
        "workflow"
    } else {
        "activity"
    };
    let member = format!("{kind}Type");
    let region = &q.call.region;
    let domain = text(&input, "domain");
    name("domain", domain, true)?;
    let register = op.starts_with("Register");
    let list = op.starts_with("List");
    let obj = if register || list {
        &input
    } else {
        &input[&member]
    };
    let key = text(obj, "name");
    let version = text(obj, "version");
    for field in ["name", "version"] {
        let path = if register || list {
            field.to_owned()
        } else {
            format!("{member}.{field}")
        };
        name(&path, text(obj, field), false)?;
    }
    if let Some(tasks) = input.get("defaultTaskList") {
        name("defaultTaskList.name", text(tasks, "name"), false)?
    }
    let configuration = if register {
        Some(config(&input)?)
    } else {
        None
    };
    let status = text(&input, "registrationStatus");
    let page = if list {
        Some(Page::new(q, &input, &format!("{domain}\0{status}\0{key}"))?)
    } else {
        None
    };
    q.auth.swf_domain(domain)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let d = load(&tx, region, domain)?;
    if let Some(page) = page {
        let mut stmt=tx.prepare(&format!("SELECT {COLUMNS} FROM swf_types WHERE region=? AND domain=? AND kind=? ORDER BY name,version"))?;
        let mut items = Vec::new();
        for item in stmt.query_map(params![region, domain, kind], Definition::read)? {
            let item = item?;
            if !key.is_empty() && key != item.name {
                continue;
            }
            item.config()?;
            if item.effective(&d) == status {
                items.push((
                    format!("{}\0{}", item.name, item.version),
                    item.info(&member, &d),
                ));
            }
        }
        return reply(q, &page.finish("typeInfos", items)?);
    }
    let predicate = "region=?1 AND domain=?2 AND kind=?3 AND name=?4 AND version=?5";
    let args = [region.as_str(), domain, kind, key, version];
    let row = tx
        .query_row(
            &format!("SELECT {COLUMNS} FROM swf_types WHERE {predicate}"),
            args,
            Definition::read,
        )
        .optional()?;
    let ident = format!("name={key}, version={version}");
    if let Some(configuration) = configuration {
        isolated(&tx, region, domain)?;
        if d.status == "DEPRECATED" {
            return Err(invalid(format!(
                "Domain {domain} is deprecated; no new types can be registered."
            ))
            .into());
        }
        if row.is_some() {
            return Err(fault(
                "conflict",
                "TypeAlreadyExistsFault",
                format!("Type already exists: {ident}"),
            )
            .into());
        }
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM swf_types WHERE region=? AND domain=? AND kind=?",
            params![region, domain, kind],
            |r| r.get(0),
        )?;
        if count >= 10000 {
            return Err(fault("limit","LimitExceededFault","The simulator keeps at most 1000 workflow types and 1000 activity types per domain.").into());
        }
        tx.execute("INSERT INTO swf_types(region,domain,kind,name,version,status,description,config,created_ms) VALUES(?,?,?,?,?,'REGISTERED',?,?,?)",
            params![region,domain,kind,key,version,text(&input,"description"),configuration,now(q)])?;
    } else {
        let item = row.ok_or_else(|| missing(format!("Unknown {kind} type: {ident}")))?;
        let configuration = item.config()?;
        if op.starts_with("Describe") {
            return reply(
                q,
                &json!({"typeInfo":item.info(&member,&d),"configuration":configuration}),
            );
        }
        isolated(&tx, region, domain)?;
        let deprecated = item.effective(&d) == "DEPRECATED";
        if op.starts_with("Deprecate") {
            if deprecated {
                return Err(fault(
                    "conflict",
                    "TypeDeprecatedFault",
                    format!("Type already deprecated: {ident}"),
                )
                .into());
            }
            tx.execute(
                &format!(
                    "UPDATE swf_types SET status='DEPRECATED',deprecated_ms=?6 WHERE {predicate}"
                ),
                params![region, domain, kind, key, version, now(q)],
            )?;
        } else if op.starts_with("Undeprecate") {
            if item.status == "REGISTERED" {
                return Err(fault(
                    "conflict",
                    "TypeAlreadyExistsFault",
                    format!("Type is not deprecated: {ident}"),
                )
                .into());
            }
            tx.execute(
                &format!(
                    "UPDATE swf_types SET status='REGISTERED',deprecated_ms=NULL WHERE {predicate}"
                ),
                args,
            )?;
        } else if op.starts_with("Delete") {
            if !deprecated {
                return Err(fault(
                    "conflict",
                    "TypeNotDeprecatedFault",
                    format!("Type is not deprecated: {ident}"),
                )
                .into());
            }
            tx.execute(&format!("DELETE FROM swf_types WHERE {predicate}"), args)?;
        } else {
            return Err(unavailable().into());
        }
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
