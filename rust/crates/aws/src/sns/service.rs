service! {
    name: "sns",
    requires: &["sqs"],
    owns: |name: &str| name.starts_with("aws_sns_"),
    capabilities: |_, _, out| out["services"]["sns"] = aws::sns::capabilities(),
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() || !aws::sns::matches(request) {
            return Ok(None);
        }
        Ok(Some(aws::sns::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            request,
            &sim.sequence,
        )))
    },
}
