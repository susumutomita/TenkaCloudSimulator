google! {
    module: secretmanager,
    name: "secretmanager",
    tables: "gcp_secret" | "gcp_parameter",
    capability: "gcpSecretManager",
    state: shared,
}
