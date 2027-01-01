service! {
    name: "elb",
    requires: &["iam"],
    owns: |name: &str| name.starts_with("aws_elb_"),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["elasticloadbalancing"] = aws::elb::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::elb::matches(request) {
            return Ok(None);
        }
        // A listener answers without a caller. A target may call back into
        // the simulator, so the request holds no database guard.
        #[cfg(all(feature = "python", not(target_family = "wasm")))]
        if request.uri().path().starts_with("/_elb/")
            && [
                "authorization",
                "x-simulator-service",
                "x-simulator-region",
                "x-simulator-principal",
                "x-amz-target",
                "x-amz-security-token",
            ]
            .iter()
            .all(|key| request.headers().get_all(*key).iter().count() <= 1)
        {
            drop(db.guard.take());
            let ctx = sim.lambda_context("", false);
            let targets = sim.targets(&ctx);
            return Ok(Some(aws::elb::traffic(targets, std::mem::take(request))));
        }
        Ok(Some(aws::elb::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            actor.console_scope.is_some(),
            request,
            &sim.sequence,
        )))
    },
}
