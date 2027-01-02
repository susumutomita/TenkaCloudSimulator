//! Generic catalog list execution on the request's already scoped connection.
//! Input admission precedes IAM. Only an authorized caller may observe
//! missing named rows, cursor failures, totals or projection errors.
use crate::{
    attach::Hook,
    dispatch::{Context, Fields},
    lookup::{Lookup, lookup_path},
    members::{reject_unconsumed, text},
    project::Projection,
    raw::{Fault, Raw},
    references::{Error, Result},
    response::sprint,
    store::{
        Row,
        page::{self, Keys, List},
        read,
    },
    value::{Canonical, Failure, project},
};
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet};

pub(crate) mod certificates;
#[cfg(all(test, feature = "all-services"))]
mod tests;

fn unsupported(call: &Context<'_>) -> Error {
    Failure::from(Fault {
        kind: "unimplemented".into(),
        message: format!(
            "The simulator does not implement {} {}.",
            call.service.definition().title,
            call.name
        ),
    })
    .into()
}

fn admission(
    call: &Context<'_>,
    fields: &Fields,
    input: &BTreeMap<String, Canonical>,
    keys: &Keys,
) -> std::result::Result<bool, Fault> {
    let spec = call.spec;
    let service = call.service.definition().model.as_str();
    let mut consumed = BTreeSet::from([
        text(spec, "Parent").to_owned(),
        keys.input_token.clone(),
        keys.limit_key.clone(),
    ]);
    if let Some(filters) = spec["Filters"].as_object() {
        consumed.extend(filters.keys().cloned());
        if call.service.model().metadata.protocol == "ec2" && !filters.is_empty() {
            consumed.insert("Filters".into());
        }
    }
    match (service, call.name) {
        (
            "rds",
            "DescribeDBInstances"
            | "DescribeDBClusters"
            | "DescribeDBSnapshots"
            | "DescribeDBClusterSnapshots",
        ) => {
            consumed.insert("Filters".into());
        }
        ("kafka", "ListClusters") => {
            consumed.insert("ClusterNameFilter".into());
        }
        ("acm", _) => {
            consumed.extend(["Includes", "CertificateStatuses"].map(String::from));
        }
        (_, "DescribeConnectorProfiles") => {
            consumed.insert("connectorProfileNames".into());
        }
        ("connect", "ListContactFlows") => {
            consumed.insert("ContactFlowTypes".into());
        }
        _ => {}
    }
    let order = text(spec, "Order");
    let descending = page::descending(order, input)?;
    if !order.is_empty() {
        consumed.extend(["SortBy", "SortOrder", "Order", "sortOrder"].map(String::from));
    }
    reject_unconsumed(call.service, spec, fields, &consumed)?;
    Ok(descending)
}

fn authorize(q: &mut Lookup<'_, '_, '_, '_>, res: &Value, parent: Option<&Row>) -> Result<()> {
    let spec = q.call.spec;
    let mut arn = if spec["ListRequiresWildcard"] == true {
        "*".into()
    } else {
        q.env.arn(
            text(res, "ARN"),
            &Row {
                id: "*".into(),
                name: "*".into(),
                ..Default::default()
            },
            parent,
            q.input,
        )
    };
    if spec["AuthorizeParent"] == true
        && let Some(p) = parent.filter(|p| !p.arn.is_empty())
    {
        arn.clone_from(&p.arn);
    }
    if q.call.service.definition().model == "pcs" {
        q.auth.target(&arn, parent, q.ancestor.as_ref())?;
    } else if spec["AuthorizeChain"] == true {
        q.auth.chain(&arn, parent, q.ancestor.as_ref())?;
    } else {
        q.auth.authorize(&arn)?;
    }
    Ok(())
}

fn keep(call: &Context<'_>, fields: &Fields, row: &Row) -> bool {
    let model = call.service.definition().model.as_str();
    if model == "acm" && !certificates::listed(fields, &row.document) {
        return false;
    }
    if (model, call.name) == ("kafka", "ListClusters")
        && let Some(Raw::String(prefix)) = fields.get("ClusterNameFilter")
        && !row.name.starts_with(prefix.as_str())
    {
        return false;
    }
    if call.name == "DescribeConnectorProfiles"
        && let Some(Raw::Array(names)) = fields.get("connectorProfileNames")
        && !names.is_empty()
        && !names
            .iter()
            .any(|v| matches!(v,Raw::String(s) if s==&row.name))
    {
        return false;
    }
    if (model, call.name) == ("connect", "ListContactFlows")
        && let Some(Raw::Array(types)) = fields.get("ContactFlowTypes")
        && !types.contains(row.document.get("Type").unwrap_or(&Raw::Null))
    {
        return false;
    }
    if let Some(filters) = call.spec["Filters"].as_object() {
        for (member, path) in filters {
            if let Some(want) = fields.get(member) {
                let stored = lookup_path(&row.document, path.as_str().unwrap_or_default())
                    .unwrap_or(&Raw::Null);
                if sprint(want) != sprint(stored) {
                    return false;
                }
            }
        }
    }
    true
}

pub(crate) fn needs_override(service: &str, kind: &str) -> bool {
    matches!(
        (service, kind),
        ("firehose", _) | ("ecs", "taskDefinition") | ("medical-imaging", "datastore")
    )
}

pub fn run(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    input: &BTreeMap<String, Canonical>,
    projection: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let call = q.call;
    let spec = call.spec;
    let service = call.service.definition().model.as_str();
    if needs_override(service, text(res, "Kind")) {
        return Err(unsupported(call));
    }
    let parent = q.parent_row(res)?;
    let model = call.service.model();
    let op = &model.operations[call.name];
    let keys = Keys::bind(model, op);
    let descending = admission(call, q.input, input, &keys).map_err(Failure::from)?;
    let limit = keys
        .limit(
            model,
            op,
            input,
            spec["DefaultPage"].as_i64().unwrap_or_default(),
        )
        .map_err(Failure::from)?;
    authorize(q, res, parent.as_ref())?;
    let kind = text(res, "Kind");
    let mut rows = if let Some(rows) = q.supplied(res)? {
        rows
    } else if spec["EveryRegion"] == true {
        read::list_kind(q.db, service, kind)?
    } else if spec["EveryParent"] == true && parent.is_none() {
        read::list_region(q.db, service, &call.region, kind)?
    } else {
        read::list(
            q.db,
            service,
            &call.region,
            kind,
            parent.as_ref().map_or("", |p| p.id.as_str()),
        )?
    };
    if (service, kind) == ("cleanrooms", "configuredTable") {
        for row in &rows {
            crate::inventory::configured_tables::local(q, row)?;
        }
    }
    if (service, kind) == ("appsync", "dataSource") {
        for row in &rows {
            crate::inventory::appsync::local(q, row)?;
        }
    }
    // Pending operator records, clock-based views and service overrides
    // must never fall back to an unfiltered list.
    if service != "rds" && !res["At"].is_null() {
        if let Some(Hook::At(at)) = call.service.attached(res, "At") {
            for row in &mut rows {
                at(&mut row.document, q.env.now);
            }
        } else if crate::table::rtb::link_clock(service, res) {
            for row in &mut rows {
                crate::table::rtb::at(row, q.env.now);
            }
        } else if !crate::table::mediaconvert::system(call, res, &mut rows) {
            return Err(unsupported(call));
        }
    }
    if matches!(service, "acm" | "acm-pca") {
        for row in &mut rows {
            if !certificates::refresh(q.db, &mut row.document, q.env.now, service == "acm-pca")? {
                return Err(unsupported(call));
            }
        }
    }
    let schema_filter =
        crate::table::schemas::handles(call.service, spec) && !spec["Keep"].is_null();
    let kept = match call.service.attached(spec, "Keep") {
        Some(Hook::Keep(keep)) => Some(keep),
        _ => None,
    };
    if !spec["Keep"].is_null() && !schema_filter && kept.is_none() {
        return Err(unsupported(call));
    }
    if service == "rds" {
        for r in &mut rows {
            crate::rds::instance::advance(r, q.env.now);
        }
    }
    let filtered: Vec<&Row> = rows
        .iter()
        .filter(|r| {
            keep(call, q.input, r)
                && (!schema_filter || crate::table::schemas::keep(call.name, q.input, r))
                && kept.is_none_or(|keep| keep(input, &r.document))
        })
        .collect();
    let template = if spec["FailureItem"].is_object() {
        Some(
            crate::raw::json_object(spec["FailureItem"].to_string().as_bytes())
                .map_err(Failure::from)?,
        )
    } else {
        None
    };
    let binding = List {
        kind,
        shape: text(res, "Shape"),
        missing: text(res, "Missing"),
        identity_only: res["IdentityOnly"] == true,
        names: text(spec, "Names"),
        failures: text(spec, "Failures"),
        failure_item: template.as_ref(),
        ..Default::default()
    };
    let (mut selected, failures) = binding.named(input, filtered).map_err(|e| Failure {
        fault: e.fault,
        code: Some(e.code),
        fields: Fields::new(),
    })?;
    if service == "rds" {
        selected.retain(|r| {
            crate::rds::checks::selects_in(q.input, &r.document, |kind, id| {
                crate::rds::arn(q, kind, id)
            })
        });
    } else if service == "ec2" && q.input.contains_key("Filters") {
        return Err(unsupported(call));
    }
    let page = keys
        .select(call.name, &call.region, input, selected, limit, descending)
        .map_err(Failure::from)?;
    let mut out = if matches!(service, "acm" | "acm-pca") {
        Projection {
            call,
            hooks: &mut certificates::Inventory,
        }
        .list_output_refs(res, &page.rows, &keys.output_token, &page.next)?
    } else {
        projection.list_output_refs(res, &page.rows, &keys.output_token, &page.next)?
    };
    let more = text(spec, "HasMore");
    if !more.is_empty() {
        out.insert(more.into(), Raw::Bool(!page.next.is_empty()));
    }
    let total = text(spec, "Total");
    if !total.is_empty() {
        out.insert(total.into(), Raw::Number(page.total.to_string()));
    }
    if !binding.failures.is_empty()
        && let Some(member) = op
            .output
            .as_ref()
            .and_then(|s| model.shapes.get(s))
            .and_then(|s| s.members.get(binding.failures))
        && let Some(v) = project(model, &member.shape, &Raw::Array(failures), 0)
    {
        out.insert(binding.failures.into(), v);
    }
    Ok(out)
}
