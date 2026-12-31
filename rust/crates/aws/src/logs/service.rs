service! {
    name: "logs",
    requires: &[],
    owns: |name: &str| name.starts_with("aws_logs_"),
    capabilities: |_, _, out| {
        let mut logs = aws::logs::capabilities();
        if cfg!(any(
            all(
                feature = "aws",
                feature = "python",
                not(target_family = "wasm")
            ),
            all(feature = "aws-lambda", target_family = "wasm")
        )) {
            logs["automaticLambdaDelivery"] = serde_json::json!(true);
        }
        if !cfg!(feature = "aws") {
            logs["cloudFormation"] = serde_json::json!(false);
        }
        out["services"]["logs"] = logs;
    },
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() {
            return Ok(None);
        }
        let connection = db.get()?;
        Ok(aws::logs::matches(request)
            .then(|| aws::logs::handle(connection, &sim.host, &actor.selected, request)))
    },
}
