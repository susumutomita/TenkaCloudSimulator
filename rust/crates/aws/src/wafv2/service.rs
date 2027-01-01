service! {
    name: "wafv2",
    requires: &["iam"],
    owns: |name: &str| name.starts_with("aws_wafv2_"),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["wafv2"] = aws::wafv2::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::wafv2::matches(request) {
            return Ok(None);
        }
        Ok(Some(aws::wafv2::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            actor.console_scope.is_some(),
            request,
        )))
    },
}
