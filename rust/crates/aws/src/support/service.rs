service! {
    name: "support",
    requires: &[],
    owns: |name: &str| name.starts_with("aws_support_"),
    console: |_: &Principal| true,
    capabilities: |_, out| out["services"]["support"] = aws::support::capabilities(),
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::support::matches(request) {
            return Ok(None);
        }
        Ok(Some(aws::support::handle(
            db.get()?, &sim.host, &sim.support_key, &actor.selected,
            actor.console_scope.is_some(), request,
        )))
    },
}
