google! {
    module: eventarc,
    name: "eventarc",
    tables: "gcp_eventarc_",
    capability: "gcpEventarc",
    worker: &tenka_sim_gcp::eventarc::TO_WORKFLOWS,
    worker: &tenka_sim_gcp::eventarc::TO_FUNCTIONS,
}
