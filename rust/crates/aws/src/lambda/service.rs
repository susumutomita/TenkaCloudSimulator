service! {
    name: "lambda",
    requires: &["iam", "logs", "ssm", "s3"],
    owns: |name: &str| name.starts_with("aws_lambda_"),
    capabilities: |_, _, out| out["services"]["lambda"] = aws::lambda::capabilities(),
    before: {
        #[cfg(target_family = "wasm")]
        {
            Some(|sim, actor, request| sim.function(actor, request))
        }
        #[cfg(not(target_family = "wasm"))]
        {
            None
        }
    },
    handle: {
        #[cfg(target_family = "wasm")]
        {
            |_, _, _, _| Ok(None)
        }
        #[cfg(not(target_family = "wasm"))]
        {
            |sim, actor, request, db| {
                if !aws::lambda::matches(request) {
                    return Ok(None);
                }
                drop(db.guard.take());
                let context = aws::lambda::Context {
                    runtime: &sim.lambda,
                    sequence: &sim.sequence,
                    state: &sim._state,
                    host: &sim.host,
                    principal: &actor.selected,
                    bound: actor.console_scope.is_some(),
                    key: sim.ssm_key.as_ref(),
                };
                Ok(Some(context.handle(request)))
            }
        }
    },
}
