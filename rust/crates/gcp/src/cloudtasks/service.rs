google! {
    module: cloudtasks,
    name: "cloudtasks",
    tables: "gcp_cloudtasks_",
    capability: "gcpCloudTasks",
    worker: &tenka_sim_gcp::cloudtasks::WORKER,
}
