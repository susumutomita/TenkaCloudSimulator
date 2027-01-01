service! {
    name: "arm",
    requires: &[],
    owns: |name: &str| name.starts_with("azure_arm_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        out["azureCatalog"] = tenka_sim_azure::arm::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        // A console scope is no owner of the subscription.
        let subject = if actor.console_scope.is_none() { actor.selected.as_str() } else { "" };
        tenka_sim_azure::arm::handle(&sim.host, subject, request, || db.get()).map(Some)
    },
}
