service! {
    name: "apigateway",
    requires: &["lambda"],
    owns: |name: &str| name.starts_with("aws_apigateway_"),
    capabilities: |_, _, out| out["services"]["apigateway"] = aws::apigateway::capabilities(),
    before: None,
    handle: {
        #[cfg(target_family = "wasm")]
        {
            |_, _, _, _| Ok(None)
        }
        #[cfg(not(target_family = "wasm"))]
        {
            |sim, actor, request, db| {
                let api = aws::apigateway::matches(request);
                let visit = request
                    .extensions()
                    .get::<crate::registry::DecodedPath>()
                    .is_some_and(|path| path.0.starts_with(b"/_lambda-url/"))
                    && request
                        .headers()
                        .get("x-simulator-service")
                        .is_none_or(|h| h.is_empty());
                if !api && !visit {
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
                Ok(Some(if api {
                    aws::apigateway::handle(&context, request)
                } else {
                    context.visit(request)
                }))
            }
        }
    },
}
