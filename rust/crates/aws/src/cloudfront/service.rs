service! {
    name: "cloudfront",
    requires: &[],
    owns: |name: &str| matches!(
        name,
        "aws_cloudfront_distributions" | "aws_cloudfront_invalidations" | "aws_cloudfront_cache"
    ),
    capabilities: |_, out| {
        out["services"]["cloudfront"] = aws::cloudfront::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::cloudfront::matches(request) {
            return Ok(None);
        }
        if actor.console_scope.is_some() || request.extensions().get::<aws::sdk::Session>().is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Request outside session scope")));
        }
        Ok(Some(aws::cloudfront::handle(db.get()?, &sim.host, &actor.selected, request)))
    },
}
