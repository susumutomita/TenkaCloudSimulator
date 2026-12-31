service! {
    name: "sqs",
    requires: &[],
    owns: |name: &str| name.starts_with("aws_sqs_"),
    capabilities: |_, _, out| out["services"]["sqs"] = aws::sqs::capabilities(),
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() || !aws::sqs::matches(request) {
            return Ok(None);
        }
        drop(db.guard.take());
        Ok(Some(aws::sqs::handle(
            &sim._state,
            &sim.host,
            &actor.selected,
            request,
        )))
    },
}
