service! {
    name: "dynamodb",
    requires: &[],
    owns: |name: &str| name.starts_with("aws_dynamodb_"),
    capabilities: |_, _, out| out["services"]["dynamodb"] = aws::dynamodb::capabilities(),
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() || !aws::dynamodb::matches(request) {
            return Ok(None);
        }
        Ok(Some(aws::dynamodb::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            request,
        )))
    },
}
