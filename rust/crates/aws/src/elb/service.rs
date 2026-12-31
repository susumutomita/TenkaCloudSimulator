service! {
    name: "elb",
    requires: &["iam"],
    owns: |name: &str| name.starts_with("aws_elb_"),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["elasticloadbalancing"] = serde_json::json!({
            "operations": aws::elb::OPERATIONS,
            "targetTypes": ["lambda"]
        });
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::elb::matches(request) {
            return Ok(None);
        }
        if request.extensions().get::<aws::sdk::Session>().is_some()
            || request.extensions().get::<aws::sdk::Verified>().is_some()
        {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Request outside session scope")));
        }
        Ok(Some(aws::elb::metadata(
            db.get()?, &sim.host, &actor.selected, actor.console_scope.is_some(), request, &sim.sequence
        )))
    },
}
