service! {
    name: "route53",
    requires: &[],
    owns: |name: &str| matches!(
        name,
        "aws_route53_zones" | "aws_route53_records" | "aws_route53_changes"
    ),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["route53"] = tenka_sim_aws::route53::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !tenka_sim_aws::route53::matches(request) {
            return Ok(None);
        }
        if actor.console_scope.is_some() || request.extensions().get::<tenka_sim_aws::sdk::Session>().is_some() {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Request outside session scope")));
        }
        Ok(Some(tenka_sim_aws::route53::handle(db.get()?, &sim.host, &actor.selected, request)))
    },
}
