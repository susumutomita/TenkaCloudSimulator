service! {
    name: "cloudsql",
    requires: &[],
    owns: |name: &str| name.starts_with("gcp_sql_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_gcp::OWNER,
    capabilities: |_, out| {
use tenka_sim_gcp::PROJECT;
        use tenka_sim_rules::gcp::{cloudsql::REGIONS};
        out["gcpCloudSQL"] = serde_json::json!({
            "console": false, "project": PROJECT, "regions": REGIONS,
            "endpoint": "/_simulator/providers/gcp/sqladmin/v1",
            "methods": tenka_sim_gcp::cloudsql::METHODS
        });
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !request.uri().path().starts_with("/sqladmin/v1/") {
            return Ok(None);
        }
        if actor.console_scope.is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        Ok(Some(tenka_sim_gcp::cloudsql::handle(db.get()?, &sim.host, &actor.selected, request)
            .unwrap_or_else(tenka_sim_gcp::cloudsql::unsupported)))
    },
}
