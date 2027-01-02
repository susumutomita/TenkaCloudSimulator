service! {
    name: "kms",
    requires: &["ssm"],
    owns: |name: &str| name.starts_with("aws_kms_"),
    capabilities: |_, out| out["services"]["kms"] = aws::kms::capabilities(),
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() || !aws::kms::matches(request) {
            return Ok(None);
        }
        Ok(Some(aws::kms::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            request,
        )))
    },
}
