service! {
    name: "autoscaling-plans",
    requires: &["iam"],
    owns: |name: &str| name.starts_with("aws_autoscaling_"),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["autoscaling-plans"] = aws::autoscaling_plans::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::autoscaling_plans::matches(request) {
            return Ok(None);
        }
        Ok(Some(aws::autoscaling_plans::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            actor.console_scope.is_some(),
            request,
        )))
    },
}
