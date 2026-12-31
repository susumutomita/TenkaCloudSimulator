service! {
    name: "workspaces",
    requires: &[],
    owns: |name: &str| name.starts_with("azure_arm_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        tenka_sim_azure::workspaces::describe(&mut out["azureCatalog"]);
    },
    before: None,
    handle: |sim, actor, request, db| {
        use tenka_sim_azure::workspaces;
        let Some(route) = workspaces::route(request.uri().path()) else {
            return Ok(None);
        };
        let owner = actor.console_scope.is_none() && actor.selected == tenka_sim_rules::azure::OWNER;
        Ok(Some(route.handle(
            if owner { Some(db.get()?) } else { None }, &sim.host, &actor.selected, request,
        )))
    },
}
