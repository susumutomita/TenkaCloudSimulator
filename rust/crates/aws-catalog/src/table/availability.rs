use super::*;

/// Resolve the callbacks actually used by this operation. A callback attached
/// to an unrelated operation must not suppress this one.
pub fn supported(service: &Service, name: &str) -> bool {
    let Route::Declared { kind, spec } = service.route(name) else {
        return false;
    };
    let d = service.definition();
    if kind == OperationKind::Handler
        || !d.questions.is_empty()
        || d.attributes.contains_key("Preflight")
        || d.attributes.contains_key("Ports")
    {
        return false;
    }
    // A dedicated model without its operator configuration is not a
    // substitute for the registered implementation, even for reads.
    if d.model == "codeconnections" && service.hooks.is_none() {
        return false;
    }
    if kind == OperationKind::Hooks {
        let Some(h) = service.hooks else { return false };
        if text(spec, "Kind") != "create"
            || text(spec, "Check") != h.check
            || text(spec, "Record") != h.record
            || spec.as_object().is_none_or(|fields| {
                fields.iter().any(|(key, v)| {
                    !matches!(key.as_str(), "Check" | "Record") && service.is_callback(v)
                })
            })
        {
            return false;
        }
    }
    let action = text(spec, "Kind");
    let model = d.model.as_str();
    let resource = text(spec, "Resource");
    // Go executeKind and the enclosing service workflows also contain
    // overrides that are not represented as generated callback fields.
    if matches!(
        model,
        "service-quotas" | "rds" | "lexv2-models" | "dsql" | "auditmanager"
    ) || matches!(
        (model, resource),
        ("bedrock", "foundationModel") | ("sesv2", "domainIdentity") | ("batch", "jobDefinition")
    ) || matches!(
        (model, name),
        ("resource-groups", "GetGroupQuery" | "ListGroupResources")
            | ("kinesisvideo", "CreateStream")
            | (
                "billingconductor",
                "ListPricingPlans" | "ListBillingGroups" | "ListCustomLineItems"
            )
            | (
                "serverlessrepo",
                "CreateApplication" | "GetApplication" | "UpdateApplication"
            )
    ) {
        return false;
    }
    if matches!(action, "tag" | "untag" | "list-tags") {
        // Tags can identify a row of any resource kind by ARN. Every
        // candidate must have complete visibility and ownership checks.
        return !d.resources.is_empty()
            && !matches!(
                d.model.as_str(),
                "pcs"
                    | "dsql"
                    | "billingconductor"
                    | "wellarchitected"
                    | "guardduty"
                    | "rds"
                    | "fis"
                    | "backup"
            )
            && d.resources.iter().all(|res| ready(service, res));
    }
    if !matches!(action, "read" | "create" | "list" | "update" | "delete")
        || matches!(model, "acm" | "pcs" | "servicediscovery")
        || (action == "list" && (list::needs_override(model, resource) || model == "ec2"))
        || crate::lookup::needs_revision(model, resource)
        || crate::project::hooks::view(model, resource, "", false).is_some()
    {
        return false;
    }
    let mut pending = vec![text(spec, "Resource")];
    let mut seen = BTreeSet::new();
    while let Some(kind) = pending.pop() {
        if !seen.insert(kind) {
            continue;
        }
        let Some(res) = d.resources.iter().find(|res| text(res, "Kind") == kind) else {
            return false;
        };
        if !ready(service, res) || (d.model == "serverlessrepo" && kind == "policy") {
            return false;
        }
        for key in ["Parent", "AlsoParent"] {
            if let Some(parent) = res[key].as_str().filter(|p| !p.is_empty()) {
                pending.push(parent);
            }
        }
        pending.extend(references::references(res).into_iter().map(|r| r.kind));
        if action == "delete" {
            for other in &d.resources {
                if other["Parent"] == kind
                    || other["AlsoParent"] == kind
                    || references::references(other).iter().any(|r| r.kind == kind)
                {
                    pending.push(text(other, "Kind"));
                }
            }
        }
    }
    true
}

fn ready(service: &Service, res: &Value) -> bool {
    res.get("ParentService").is_none()
        && res
            .as_object()
            .is_some_and(|fields| !fields.values().any(|v| service.is_callback(v)))
}
