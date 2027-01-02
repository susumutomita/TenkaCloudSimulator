//! Network Security Manager inventory. Only summaries leave the local store.
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault, Raw},
    references::Result,
    store::{self, Row, page::Keys, read},
    value::Failure,
};

const SERVICE: &str = "network-security-manager";
pub(super) const HOOKS: &[Attachment] = &[
    (
        "network-security-manager.ListRules.handle",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListTemplates.handle",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListPolicies.handle",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListScopes.handle",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListDeployments.handle",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListRuleSnapshots",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListTemplateSnapshots",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListPolicySnapshots",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListScopeSnapshots",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.ListDeploymentSnapshots",
        Hook::Handle(list),
    ),
    (
        "network-security-manager.TagResource.check",
        Hook::Check(target),
    ),
    (
        "network-security-manager.UntagResource.check",
        Hook::Check(target),
    ),
    (
        "network-security-manager.ListTagsForResource.check",
        Hook::Check(target),
    ),
];

fn target(fields: &mut Fields) -> Checked {
    if text(fields, "resourceArn").ends_with(":DRAFT") {
        return Err(Fault::invalid("resourceArn must not include a :DRAFT qualifier.").into());
    }
    Ok(())
}

fn parent(q: &mut Lookup<'_, '_, '_, '_>, kind: &str) -> Result<String> {
    let member = format!("{kind}Identifier");
    let arn = text(q.input, &member);
    let prefix = format!("arn:aws:{SERVICE}:{}:{}:", q.call.region, q.env.account);
    let invalid = || {
        Failure::from(Fault::invalid(format!(
            "{arn} is not the ARN of a Network Security Manager resource in this account and Region."
        )))
    };
    let mut parts = arn.strip_prefix(&prefix).ok_or_else(invalid)?.split(':');
    let actual = parts.next().ok_or_else(invalid)?;
    let id = parts.next().ok_or_else(invalid)?;
    let qualifier = parts.next().unwrap_or_default();
    if parts.next().is_some()
        || !matches!(
            actual,
            "rule" | "policy" | "scope" | "template" | "deployment"
        )
    {
        return Err(invalid().into());
    }
    if actual != kind {
        return Err(Failure::from(Fault::invalid(format!(
            "{member} must be the ARN of a {kind}."
        )))
        .into());
    }
    if qualifier == "DRAFT" {
        q.auth.authorize(&format!("{prefix}{kind}:{id}"))?;
    } else {
        q.auth.authorize(arn)?;
    }
    if !qualifier.is_empty() {
        return Err(Failure::from(Fault::invalid(format!(
            "{member} must be an ARN without a version or :DRAFT."
        )))
        .into());
    }
    match read::find_arn(q.db, SERVICE, arn) {
        Ok(r) if r.kind == kind && r.region == q.call.region => Ok(r.id),
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(attach::missing(format!("The resource {arn} does not exist.")).into())
        }
        Err(e) => Err(e.into()),
    }
}

fn draft(row: &Row) -> bool {
    matches!(row.document.get("draft"), Some(Raw::Object(_)))
}
fn status(row: &Row) -> &'static str {
    if draft(row) { "DRAFT" } else { "ACTIVE" }
}

fn summary(row: &Row, kind: &str, snapshot: bool) -> Result<Raw> {
    let doc = &row.document;
    let published = matches!(doc.get("published"), Some(Raw::Object(_)));
    let mut fields = Fields::new();
    if let Some(Raw::Object(content)) = doc.get(if draft(row) { "draft" } else { "published" }) {
        for key in [
            "firewallType",
            "ruleType",
            "priority",
            "specializedScopeType",
        ] {
            if let Some(v) = content.get(key) {
                fields.insert(key.into(), v.clone());
            }
        }
    }
    let (id, version) = if snapshot {
        (&row.parent, &row.id)
    } else {
        let Some(Raw::Number(n) | Raw::String(n)) = doc.get("nextVersion") else {
            return Err(internal().into());
        };
        (&row.id, n)
    };
    fields.insert(format!("{kind}Id"), Raw::String(id.clone()));
    fields.insert(format!("{kind}Arn"), Raw::String(row.arn.clone()));
    fields.insert(format!("{kind}Name"), Raw::String(row.name.clone()));
    fields.insert("version".into(), Raw::String(version.clone()));
    fields.insert("status".into(), Raw::String(status(row).into()));
    fields.insert("hasPublishedVersion".into(), Raw::Bool(published));
    fields.insert(
        "updatedAt".into(),
        doc.get("updatedAt").ok_or_else(internal)?.clone(),
    );
    if kind == "template" {
        fields.insert("templateOwner".into(), Raw::String("CUSTOMER".into()));
    }
    Ok(Raw::Object(fields))
}

fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (kind, member) = match q.call.name {
        "ListRules" | "ListRuleSnapshots" => ("rule", "rules"),
        "ListTemplates" | "ListTemplateSnapshots" => ("template", "templates"),
        "ListPolicies" | "ListPolicySnapshots" => ("policy", "policies"),
        "ListScopes" | "ListScopeSnapshots" => ("scope", "scopes"),
        "ListDeployments" | "ListDeploymentSnapshots" => ("deployment", "deployments"),
        _ => return Err(internal().into()),
    };
    let snapshot = q.call.name.ends_with("Snapshots");
    let mut rows = if snapshot {
        let id = parent(q, kind)?;
        read::list(
            q.db,
            SERVICE,
            &q.call.region,
            &format!("{kind}Snapshot"),
            &id,
        )?
    } else {
        q.auth.authorize("*")?;
        if text(q.input, "templateOwner") == "AWS" {
            Vec::new()
        } else {
            read::list(q.db, SERVICE, &q.call.region, kind, "")?
        }
    };
    if let Some(Raw::String(filter)) = q.input.get("status") {
        rows.retain(|r| status(r) == filter);
    }
    let model = q.call.service.model();
    let op = &model.operations[q.call.name];
    let keys = Keys::bind(model, op);
    let limit = keys.limit(model, op, input, 100).map_err(Failure::from)?;
    let page = keys
        .select(q.call.name, &q.call.region, input, rows, limit, false)
        .map_err(|mut fault| {
            if fault.kind == "token" {
                fault.message = "The nextToken does not belong to this request.".into();
            }
            Failure::from(fault)
        })?;
    let items = page
        .rows
        .iter()
        .map(|row| summary(row, kind, snapshot))
        .collect::<Result<Vec<_>>>()?;
    let mut output = Fields::new();
    output.insert(
        if snapshot { "snapshots" } else { member }.into(),
        Raw::Array(items),
    );
    if !page.next.is_empty() {
        output.insert("nextToken".into(), Raw::String(page.next));
    }
    attach::reply(q, &attach::plain(&output)?)
}
