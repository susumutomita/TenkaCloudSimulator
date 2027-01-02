service! {
    name: "cloudwatch",
    requires: &["iam"],
    owns: |name: &str| name.starts_with("aws_cloudwatch_"),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["cloudwatch"] = aws::cloudwatch::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::cloudwatch::matches(request) {
            return Ok(None);
        }
        Ok(Some(aws::cloudwatch::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            actor.console_scope.is_some(),
            request,
        )))
    },
}
