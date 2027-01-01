google! {
    module: cloudscheduler,
    name: "cloudscheduler",
    tables: "gcp_cloudscheduler_",
    capability: "gcpCloudScheduler",
    worker: &tenka_sim_gcp::cloudscheduler::TO_PUBSUB,
    worker: &tenka_sim_gcp::cloudscheduler::TO_APP_ENGINE,
}
