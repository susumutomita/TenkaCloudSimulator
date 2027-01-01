google! {
    module: workflows,
    name: "workflows",
    tables: "gcp_workflows",
    capability: "gcpWorkflows",
    worker: &tenka_sim_gcp::workflows::WORKER,
}
