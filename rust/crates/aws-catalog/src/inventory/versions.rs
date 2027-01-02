//! Stored Resilience Hub application definitions. Publishing is an immutable local copy.
use super::*;
use rusqlite::{OptionalExtension, params};
use std::collections::{BTreeMap, BTreeSet};

pub(crate) const HOOKS: &[Attachment] = &[
    ("resiliencehub.CreateApp.check", Hook::Check(app)),
    (
        "resiliencehub.CreateApp.handle",
        Hook::Handle(attach::generic),
    ),
    ("resiliencehub.UpdateApp.check", Hook::Check(app)),
    (
        "resiliencehub.UpdateApp.handle",
        Hook::Handle(attach::generic),
    ),
    ("resiliencehub.DeleteApp.check", Hook::Check(arns)),
    (
        "resiliencehub.PutDraftAppVersionTemplate.check",
        Hook::Check(template),
    ),
    (
        "resiliencehub.PutDraftAppVersionTemplate.handle",
        Hook::Handle(save),
    ),
    ("resiliencehub.PublishAppVersion.check", Hook::Check(arns)),
    ("resiliencehub.PublishAppVersion.handle", Hook::Handle(save)),
    (
        "resiliencehub.DescribeAppVersionTemplate.check",
        Hook::Check(arns),
    ),
    (
        "resiliencehub.DescribeAppVersionTemplate.handle",
        Hook::Handle(describe),
    ),
    ("resiliencehub.ListAppVersions.check", Hook::Check(arns)),
    ("resiliencehub.ListAppVersions.handle", Hook::Handle(list)),
];
fn invalid(msg: impl Into<String>) -> Failure {
    crate::raw::Fault::invalid(msg).into()
}
fn arns(input: &mut Fields) -> attach::Checked {
    crate::table::resiliencehub::arns(input)
}
fn app(input: &mut Fields) -> attach::Checked {
    arns(input)?;
    if text(input, "assessmentSchedule") == "Daily" {
        return Err(attach::fault(
            "validation",
            "ValidationException",
            "Scheduled assessments are not run by the simulator; use the Disabled assessment schedule.",
        ));
    }
    if input.contains_key("permissionModel") || input.contains_key("eventSubscriptions") {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Permission models and event subscriptions are not supported for local definitions.",
        ));
    }
    Ok(())
}
fn members<'a>(
    v: Option<&'a Raw>,
    path: &str,
    allowed: &[&str],
) -> std::result::Result<&'a Fields, Failure> {
    let Some(Raw::Object(obj)) = v else {
        return Err(invalid(format!(
            "{path} of appTemplateBody must be a JSON object."
        )));
    };
    fields(obj, path, allowed)?;
    Ok(obj)
}
fn fields(obj: &Fields, path: &str, allowed: &[&str]) -> attach::Checked {
    if let Some(k) = obj.keys().find(|k| !allowed.contains(&k.as_str())) {
        return Err(invalid(format!(
            "{path} of appTemplateBody has the unsupported member {k:?}."
        )));
    }
    Ok(())
}
fn array<'a>(
    obj: &'a Fields,
    k: &str,
    path: &str,
    max: usize,
) -> std::result::Result<&'a [Raw], Failure> {
    match obj.get(k) {
        None => Ok(&[]),
        Some(Raw::Array(items)) if items.len() <= max => Ok(items),
        Some(Raw::Array(items)) => Err(invalid(format!(
            "{path} of appTemplateBody holds {} items; the quota is {max}.",
            items.len()
        ))),
        _ => Err(invalid(format!(
            "{path} of appTemplateBody must be an array."
        ))),
    }
}
fn required(obj: &Fields, k: &str, path: &str) -> attach::Checked {
    if text(obj, k).is_empty() {
        return Err(invalid(format!(
            "{path}.{k} of appTemplateBody must be a non-empty string."
        )));
    }
    Ok(())
}
fn info(obj: &Fields, path: &str) -> attach::Checked {
    let Some(v) = obj.get("additionalInfo") else {
        return Ok(());
    };
    let Raw::Object(values) = v else {
        return Err(invalid(format!(
            "{path}.additionalInfo of appTemplateBody must be a JSON object."
        )));
    };
    for (key, v) in values {
        if !matches!(v, Raw::String(_))
            && !matches!(v,Raw::Array(a) if a.iter().all(|v|matches!(v,Raw::String(_))))
        {
            return Err(invalid(format!(
                "{path}.additionalInfo.{key} of appTemplateBody must be a string or a list of strings."
            )));
        }
    }
    Ok(())
}
fn logical(v: Option<&Raw>, path: &str, excluded: bool) -> attach::Checked {
    let keys = [
        "identifier",
        "logicalStackName",
        "resourceGroupName",
        "terraformSourceName",
        "eksSourceName",
    ];
    let obj = members(v, path, &keys)?;
    required(obj, "identifier", path)?;
    let mut n = 0;
    for &key in &keys[1..] {
        match obj.get(key) {
            None | Some(Raw::Null) => (),
            Some(Raw::String(s)) => n += usize::from(!s.is_empty()),
            _ => {
                return Err(invalid(format!(
                    "{path}.{key} of appTemplateBody must be a string or null."
                )));
            }
        }
    }
    if excluded && n > 1 {
        return Err(invalid(format!(
            "{path} of appTemplateBody may name only one of {}.",
            keys[1..].join(", ")
        )));
    }
    Ok(())
}
fn template(input: &mut Fields) -> attach::Checked {
    arns(input)?;
    let body = text(input, "appTemplateBody");
    if body.len() > 51200 {
        return Err(invalid(format!(
            "appTemplateBody is {} bytes; the template size quota is 51200 bytes.",
            body.len()
        )));
    }
    let root = crate::raw::unique_object(body.as_bytes()).ok_or_else(|| {
        invalid("appTemplateBody must be exactly one JSON value without repeated object keys.")
    })?;
    fields(
        &root,
        "The root",
        &[
            "resources",
            "appComponents",
            "excludedResources",
            "version",
            "additionalInfo",
        ],
    )?;
    for (i, v) in array(&root, "resources", "resources", 400)?
        .iter()
        .enumerate()
    {
        let path = &format!("resources[{i}]");
        let obj = members(
            Some(v),
            path,
            &["logicalResourceId", "type", "name", "additionalInfo"],
        )?;
        logical(
            obj.get("logicalResourceId"),
            &format!("{path}.logicalResourceId"),
            false,
        )?;
        required(obj, "type", path)?;
        required(obj, "name", path)?;
        info(obj, path)?;
    }
    let mut counts = BTreeMap::new();
    for (i, v) in array(&root, "appComponents", "appComponents", 200)?
        .iter()
        .enumerate()
    {
        let path = &format!("appComponents[{i}]");
        let obj = members(
            Some(v),
            path,
            &["name", "type", "resourceNames", "additionalInfo"],
        )?;
        required(obj, "name", path)?;
        required(obj, "type", path)?;
        let mut seen = BTreeSet::new();
        for v in array(obj, "resourceNames", &format!("{path}.resourceNames"), 400)? {
            match v {
                Raw::String(s) if !s.is_empty() => {
                    if seen.insert(s) {
                        *counts.entry(s).or_insert(0) += 1;
                    }
                }
                _ => {
                    return Err(invalid(format!(
                        "{path}.resourceNames of appTemplateBody must hold non-empty strings."
                    )));
                }
            }
        }
        info(obj, path)?;
    }
    for (name, n) in counts {
        if n > 5 {
            return Err(invalid(format!(
                "Resource {name:?} of appTemplateBody belongs to {n} Application Components; the quota is 5."
            )));
        }
    }
    if let Some(v) = root.get("excludedResources") {
        let obj = members(Some(v), "excludedResources", &["logicalResourceIds"])?;
        for (i, id) in array(
            obj,
            "logicalResourceIds",
            "excludedResources.logicalResourceIds",
            400,
        )?
        .iter()
        .enumerate()
        {
            logical(
                Some(id),
                &format!("excludedResources.logicalResourceIds[{i}]"),
                true,
            )?;
        }
    }
    if !matches!(root.get("version"), None | Some(Raw::Number(_))) {
        return Err(invalid("version of appTemplateBody must be a number."));
    }
    info(&root, "The root")
}
fn save(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let (app, _) = q.lookup(attach::resource(q, "app")?)?;
    let arn = &app.arn;
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    if !tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service=? AND arn=? AND seq=?)",
        params![app.service, arn, app.seq],
        |r| r.get::<_, bool>(0),
    )? {
        return Err(attach::fault(
            "notfound",
            "ResourceNotFoundException",
            format!("The app {arn} does not exist."),
        )
        .into());
    }
    let mut out = json!({"appArn":arn,"appVersion":"draft"});
    if q.call.name == "PutDraftAppVersionTemplate" {
        store::write::exactly_one(tx.execute("INSERT INTO aws_resiliencehub_versions(app,identifier,created_ms,template) VALUES(?,0,?,?) ON CONFLICT(app,identifier) DO UPDATE SET created_ms=excluded.created_ms,template=excluded.template",params![arn,now,text(q.input,"appTemplateBody")]))?;
    } else {
        let draft:String=tx.query_row("SELECT template FROM aws_resiliencehub_versions WHERE app=? AND identifier=0",[arn],|r|r.get(0)).optional()?.ok_or_else(||invalid("The app has no draft template to publish; store one with PutDraftAppVersionTemplate first."))?;
        let latest: i64 = tx.query_row(
            "SELECT max(identifier) FROM aws_resiliencehub_versions WHERE app=?",
            [arn],
            |r| r.get(0),
        )?;
        if latest >= 100 {
            return Err(
                invalid("The simulator keeps at most 100 published versions per app.").into(),
            );
        }
        let name = match q.input.get("versionName") {
            Some(Raw::String(s)) => {
                out["versionName"] = json!(s);
                Some(s)
            }
            _ => None,
        };
        out["identifier"] = json!(latest + 1);
        out["appVersion"] = json!("release");
        store::write::exactly_one(tx.execute("INSERT INTO aws_resiliencehub_versions(app,identifier,version_name,created_ms,template) VALUES(?,?,?,?,?)",params![arn,latest+1,name,now,draft]))?;
    }
    let bytes: i64 = tx.query_row(
        "SELECT sum(length(CAST(template AS BLOB))) FROM aws_resiliencehub_versions",
        [],
        |r| r.get(0),
    )?;
    if bytes > 32 << 20 {
        return Err(invalid("The simulator stores at most 33554432 bytes of application templates across all applications.").into());
    }
    crate::mutation::commit(q.call.request, tx)?;
    attach::reply(q, &out)
}
fn describe(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let (app, _) = q.lookup(attach::resource(q, "app")?)?;
    let version = text(q.input, "appVersion");
    let missing = || {
        attach::fault(
            "notfound",
            "ResourceNotFoundException",
            format!("The app has no {version} version template."),
        )
    };
    let id = match version {
        "draft" | "release" => 0,
        _ => version
            .parse::<i64>()
            .ok()
            .filter(|n| *n > 0 && n.to_string() == version)
            .ok_or_else(missing)?,
    };
    let body:String=q.db.query_row("SELECT template FROM aws_resiliencehub_versions WHERE app=? AND CASE WHEN ? THEN identifier>0 ELSE identifier=? END ORDER BY identifier DESC LIMIT 1",params![app.arn,version=="release",id],|r|r.get(0)).optional()?.ok_or_else(missing)?;
    attach::reply(
        q,
        &json!({"appArn":app.arn,"appVersion":version,"appTemplateBody":body}),
    )
}
fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let (app, _) = q.lookup(attach::resource(q, "app")?)?;
    let bound = |k: &str, default| match input.get(k) {
        Some(Canonical::Timestamp(t)) => t.unix_timestamp_nanos().div_euclid(1_000_000) as i64,
        _ => default,
    };
    let (from, until) = (bound("startTime", 0), bound("endTime", 1i64 << 62));
    let scope = format!("{}\0{from}\0{until}", app.arn);
    let limit = match input.get("maxResults") {
        Some(Canonical::Integer(n)) => *n,
        _ => 100,
    };
    let mut after = match q.input.get("nextToken") {
        Some(Raw::String(token)) => page::page_after(token, q.call.name, &q.call.region, &scope)
            .ok_or_else(|| {
                invalid("The nextToken does not belong to this ListAppVersions request.")
            })?,
        _ => 0,
    };
    let mut stmt=q.db.prepare("SELECT identifier,version_name,created_ms,(SELECT max(identifier) FROM aws_resiliencehub_versions WHERE app=?1) FROM aws_resiliencehub_versions WHERE app=?1 AND identifier>?2 AND created_ms BETWEEN ?3 AND ?4 ORDER BY identifier LIMIT ?5")?;
    let mut rows = stmt.query(params![app.arn, after, from, until, limit + 1])?;
    let mut out = json!({});
    let mut items = vec![];
    while let Some(r) = rows.next()? {
        if items.len() == limit as usize {
            out["nextToken"] = json!(page::page_token(q.call.name, &q.call.region, &scope, after));
            break;
        }
        after = r.get(0)?;
        let version = if after == r.get::<_, i64>(3)? {
            "release".into()
        } else {
            after.to_string()
        };
        let mut v =
            json!({"identifier":after,"appVersion":version,"creationTime":timestamp(r.get(2)?)?});
        if let Some(name) = r.get::<_, Option<String>>(1)? {
            v["versionName"] = json!(name)
        }
        items.push(v);
    }
    out["appVersions"] = Value::Array(items);
    attach::reply(q, &out)
}

// The schema cascades app deletion to assessments, which are outside this port.
pub(crate) fn check_delete(tx: &rusqlite::Transaction, arn: &str) -> Result<()> {
    let linked:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='resiliencehub' AND kind='assessment' AND json_extract(document,'$.appArn')=?)",[arn],|r|r.get(0))?;
    if linked {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Deleting apps with stored assessments is not supported.",
        )
        .into());
    }
    Ok(())
}
