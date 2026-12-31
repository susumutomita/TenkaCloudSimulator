service! {
    name: "appconfig",
    requires: &[],
    owns: |name: &str| name.starts_with("azure_appconfig_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        out["azureData"]["services"]["azure-appconfig"] = serde_json::json!({
            "endpoint": "/_simulator/providers/azure-appconfig/{store}",
            "apiVersion": "2026-04-01", "operations": ["GetKeys", "GetLabels"]
        });
    },
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() || actor.selected != tenka_sim_rules::azure::OWNER {
            return Ok(Some(tenka_sim_azure::appconfig::owner_refused(&sim.host)));
        }
        Ok(Some(tenka_sim_azure::appconfig::handle(db.get()?, &sim.host, request)))
    },
}
