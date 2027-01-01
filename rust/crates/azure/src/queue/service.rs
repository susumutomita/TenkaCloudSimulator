service! {
    name: "queue",
    requires: &[],
    owns: |name: &str| name == "azure_queues" || name.starts_with("azure_queue_"),
    describe: |actor: &Principal, out: &mut Value| {
        if actor.console_scope.is_none() && actor.selected == tenka_sim_rules::azure::OWNER {
            out["azureQueue"] = tenka_sim_azure::queue::console();
        }
    },
    capabilities: |_, out| {
        out["cloudStorage"]["azure-queue"] = tenka_sim_azure::queue::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        // A console scope never is the owner of the account.
        let subject = if actor.console_scope.is_some() { "" } else { &actor.selected };
        Ok(Some(tenka_sim_azure::queue::handle(db.get()?, &sim.host, subject, request)))
    },
}
