service! {
    name: "resource_groups",
    requires: &[],
    owns: |name: &str| name.starts_with("azure_arm_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        out["azureCatalog"] = tenka_sim_azure::resource_groups::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        let owner = actor.console_scope.is_none() && actor.selected == tenka_sim_rules::azure::OWNER;
        Ok(Some(tenka_sim_azure::resource_groups::handle(
            if owner { Some(db.get()?) } else { None }, &sim.host, &actor.selected, request,
        )))
    },
}
