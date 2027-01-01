service! {
    name: "ec2",
    requires: &["iam", "cloudformation"],
    owns: |name: &str| name.starts_with("aws_ec2_") || name.starts_with("aws_ebs_"),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["ec2"] = aws::ec2::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::ec2::matches(request) {
            return Ok(None);
        }
        let role = if actor.is_operator() { "operator" } else { "participant" };
        Ok(Some(aws::ec2::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            actor.console_scope.as_ref(),
            request,
            &sim.sequence,
            aws::ec2::RoutePages {
                key: &sim.route_key,
                gateway_key: &sim.gateway_key,
                actor: [&actor.authenticated, &actor.selected, role],
            },
        )))
    },
}
