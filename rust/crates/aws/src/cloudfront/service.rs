service! {
    name: "cloudfront",
    requires: &[],
    owns: |name: &str| matches!(
        name,
        "aws_cloudfront_distributions" | "aws_cloudfront_invalidations" | "aws_cloudfront_cache"
    ),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["cloudfront"] = tenka_sim_aws::cloudfront::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !tenka_sim_aws::cloudfront::matches(request) {
            return Ok(None);
        }
        if actor.console_scope.is_some() || request.extensions().get::<tenka_sim_aws::sdk::Session>().is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Request outside session scope")));
        }
        Ok(Some(tenka_sim_aws::cloudfront::handle(db.get()?, &sim.host, &actor.selected, request)))
    },
}
