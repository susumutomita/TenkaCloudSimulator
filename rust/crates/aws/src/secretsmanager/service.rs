service! {
    name: "secretsmanager",
    requires: &[],
    owns: |name: &str| name == "aws_secrets" || name.starts_with("aws_secret_"),
    capabilities: |_, out| out["services"]["secretsmanager"] = serde_json::json!({
        "operations": [
            "CreateSecret",
            "DescribeSecret",
            "UpdateSecret",
            "ListSecrets",
            "ListSecretVersionIds",
            "PutSecretValue",
            "GetSecretValue",
            "UpdateSecretVersionStage",
            "DeleteSecret"
        ],
        "protocol": "JSON 1.1 (X-Amz-Target secretsmanager.*)",
        "updateSecret": "Description only; empty clears; no value, KMS key, stage or rotation changes",
        "encryption": "none; dummy plaintext in private SQLite, not AWS KMS",
        "secretLimit": 100,
        "versionsPerSecret": 100,
        "valueBytes": 65536,
        "storedValueBytes": 67108864,
        "retiredARNLimit": 10000,
        "versionStages": [
            "AWSCURRENT",
            "AWSPREVIOUS"
        ],
        "deletion": "full ARN and ForceDeleteWithoutRecovery=true; immediate local removal",
        "unsupported": [
            "KMS encryption",
            "SecretBinary",
            "custom labels",
            "tags",
            "resource policies",
            "rotation",
            "replication",
            "recovery windows",
            "CloudFormation"
        ]
    }),
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some()
            || !request.headers().get("x-amz-target")
                .is_some_and(|v| v.as_bytes().starts_with(b"secretsmanager."))
        {
            return Ok(None);
        }
        let connection = db.get()?;
        Ok(Some(aws::secretsmanager::http::serve(
            connection,
            request,
            &actor.selected,
            &sim.host,
        )))
    },
}
