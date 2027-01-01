service! {
    name: "blob",
    requires: &[],
    owns: |name: &str| name.starts_with("azure_blob_"),
    capabilities: |_, out| {
        out["cloudStorage"]["azure"] = tenka_sim_azure::blob::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        // A console scope never is the owner of the account.
        let subject = if actor.console_scope.is_some() { "scoped" } else { &actor.selected };
        Ok(Some(tenka_sim_azure::blob::handle(db.get()?, &sim.host, subject, request)))
    },
}
