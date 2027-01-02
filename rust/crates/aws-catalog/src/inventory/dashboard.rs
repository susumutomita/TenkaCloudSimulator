//! Version and local display settings for an existing synthetic workspace.
use super::*;
use rusqlite::Connection;
const VERSIONS: [&str; 3] = ["9.4", "10.4", "12.4"];
pub(crate) const HOOKS: &[Attachment] = &[
    (
        "grafana.DescribeWorkspaceConfiguration.handle",
        Hook::Handle(configuration),
    ),
    (
        "grafana.UpdateWorkspaceConfiguration.handle",
        Hook::Handle(configuration),
    ),
    ("grafana.ListVersions.handle", Hook::Handle(list)),
];
fn invalid(msg: impl Into<String>) -> Failure {
    crate::raw::Fault::invalid(msg).into()
}
fn find(db: &Connection, arn: &str, region: &str) -> Result<store::Row> {
    match store::read::find_arn(db, "grafana", arn) {
        Ok(w) if w.region == region && w.kind == "workspace" => Ok(w),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(attach::fault(
                "notfound",
                "ResourceNotFoundException",
                "The workspace does not exist in this Region.",
            )
            .into())
        }
        Err(e) => Err(e.into()),
    }
}
// Compare numeric segments without truncating large or zero-padded versions.
fn parts(version: &str) -> Result<Vec<(usize, &str)>> {
    let mut result = vec![];
    for segment in version.split('.') {
        if segment.is_empty() || !segment.bytes().all(|b| b.is_ascii_digit()) {
            return Err(attach::internal().into());
        }
        let digits = segment.trim_start_matches('0');
        result.push((digits.len(), digits));
    }
    if !(2..=3).contains(&result.len()) {
        return Err(attach::internal().into());
    }
    result.resize(3, (0, ""));
    Ok(result)
}
fn upgrades(row: &store::Row) -> Result<Vec<&'static str>> {
    let current = parts(text(&row.document, "grafanaVersion"))?;
    let mut later = vec![];
    for version in VERSIONS {
        if parts(version)? > current {
            later.push(version)
        }
    }
    Ok(later)
}
fn settings(s: &str) -> Result<Option<bool>> {
    let sections=crate::raw::unique_object(s.as_bytes()).ok_or_else(||invalid("configuration must be one JSON object whose options are plugins.pluginAdminEnabled and unifiedAlerting.enabled with boolean values."))?;
    let mut admin = None;
    for (section, v) in sections {
        let (key,options)=match (section.as_str(),v){
 ("plugins",Raw::Object(o))=>("pluginAdminEnabled",o),
 ("unifiedAlerting",Raw::Object(o))=>("enabled",o),
 _=>return Err(invalid(format!("configuration section {section} is not supported; the documented options are plugins.pluginAdminEnabled and unifiedAlerting.enabled.")).into())
 };
        for (name, value) in options {
            if let Raw::Bool(b) = value
                && name == key
            {
                if section == "plugins" {
                    admin = Some(b)
                }
            } else {
                return Err(invalid(format!("configuration option {section}.{name} is not a supported boolean option; the documented options are plugins.pluginAdminEnabled and unifiedAlerting.enabled.")).into());
            }
        }
    }
    Ok(admin)
}
fn stored(row: &store::Row) -> &str {
    match row.document.get("configuration") {
        Some(Raw::String(s)) => s,
        _ => "{}",
    }
}
fn configuration(q: &mut Lookup, _: &Input, _: &mut Projection) -> Result<Fields> {
    let arn = attach::arn(q, "workspace", text(q.input, "workspaceId"))?;
    q.auth.authorize(&arn)?;
    if q.call.name == "DescribeWorkspaceConfiguration" {
        let w = find(q.db, &arn, &q.call.region)?;
        let mut out = json!({"configuration":stored(&w)});
        if let Some(Raw::String(v)) = w.document.get("grafanaVersion") {
            out["grafanaVersion"] = json!(v)
        }
        return attach::reply(q, &out);
    }
    let config = text(q.input, "configuration");
    let admin = settings(config)?;
    let tx = crate::mutation::begin(q.call.request, q.db)?;
    let mut w = find(&tx, &arn, &q.call.region)?;
    if settings(stored(&w))? != admin {
        return Err(attach::fault(
            "unimplemented",
            "",
            "Changing plugin administration settings is not supported.",
        )
        .into());
    }
    if let Some(Raw::String(v)) = q.input.get("grafanaVersion")
        && v != text(&w.document, "grafanaVersion")
    {
        let later = upgrades(&w)?;
        if !later.contains(&v.as_str()) {
            return Err(invalid(format!("grafanaVersion {v} is not a version this workspace can be upgraded to: {}. A workspace cannot be downgraded.",later.join(", "))).into());
        }
        w.document
            .insert("grafanaVersion".into(), Raw::String(v.clone()));
    }
    w.document
        .insert("configuration".into(), Raw::String(config.into()));
    w.document
        .insert("modified".into(), Raw::String(stamp::format(q.env.now)));
    store::write::update_row(&tx, &w)?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
fn list(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let (scope, versions) = if let Some(Raw::String(id)) = q.input.get("workspaceId") {
        let arn = attach::arn(q, "workspace", id)?;
        q.auth.action("grafana:DescribeWorkspace", &arn)?;
        q.auth.authorize(&arn)?;
        let w = find(q.db, &arn, &q.call.region)?;
        (arn, upgrades(&w)?)
    } else {
        q.auth.authorize("*")?;
        (String::new(), VERSIONS.to_vec())
    };
    let limit = match input.get("maxResults") {
        Some(Canonical::Integer(n)) => *n as usize,
        _ => 100,
    };
    let after = match q.input.get("nextToken") {
        Some(Raw::String(t)) => page::page_after(t, q.call.name, &q.call.region, &scope)
            .ok_or_else(|| invalid("nextToken is not a token this request returned."))?
            as usize,
        _ => 0,
    };
    let page = versions.iter().skip(after).take(limit).collect::<Vec<_>>();
    let mut out = json!({"grafanaVersions":page});
    if after.saturating_add(limit) < versions.len() {
        out["nextToken"] = json!(page::page_token(
            q.call.name,
            &q.call.region,
            &scope,
            (after + limit) as i64
        ))
    }
    attach::reply(q, &out)
}
