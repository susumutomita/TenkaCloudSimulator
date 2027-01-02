service! {
    name: "codestar-notifications",
    requires: &["sns"],
    owns: |name: &str| name.starts_with("aws_notification_") || name.starts_with("aws_catalog_resources"),
    capabilities: |_, out| out["services"]["codestar-notifications"] = aws::codestar_notifications::capabilities(),
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::codestar_notifications::matches(request) {
            return Ok(None);
        }
        Ok(Some(aws::codestar_notifications::handle(
            db.get()?, &sim.host, &sim.notification_key, &actor.selected,
            actor.console_scope.is_some(), request,
        )))
    },
}
