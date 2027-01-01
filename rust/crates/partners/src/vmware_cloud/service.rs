service! {
    name: "vmware_cloud",
    requires: &[],
    owns: |name: &str| name.starts_with("vmware_cloud_"),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |sim, out| {
        // An operator who selected nobody is shown as an empty principal.
        let selected = match out["principal"].as_str() {
            Some("") | None => tenka_sim_rules::policy::ADMINISTRATOR,
            Some(name) => name,
        };
        if let Some(cloud) = &sim.vmware_cloud && cloud.owner == selected {
            out["vmwareCloud"] = tenka_sim_partners::vmware_cloud::capabilities(&cloud.organization);
        }
    },
    before: None,
    handle: |sim, actor, request, db| {
        use tenka_sim_partners::vmware_cloud::{Context, handle};
        let Some(cloud) = &sim.vmware_cloud else { return Ok(None); };
        Ok(Some(handle(
            db.get()?,
            &Context {
                host: &sim.host,
                owner: &cloud.owner,
                // A console session of one service never is the owner.
                subject: if actor.console_scope.is_some() { "" } else { &actor.selected },
                subnets: &vmware_subnets,
            },
            request,
        )))
    },
}
