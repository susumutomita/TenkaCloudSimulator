service! {
    name: "ec2",
    requires: &["iam", "cloudformation"],
    owns: |name: &str| name.starts_with("aws_ec2_"),
    visible: |actor: &Principal| actor.console_scope.is_none(),
    capabilities: |_, out| {
        out["services"]["ec2"] = serde_json::json!({"operations":[
            "CreateVpc", "DeleteVpc", "DescribeVpcs", "DescribeVpcAttribute", "ModifyVpcAttribute"
        ]});
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !aws::ec2::matches(request) {
            return Ok(None);
        }
        // EC2 is not a supported SDK session service in this build.
        if request.extensions().get::<aws::sdk::Session>().is_some()
            || request.extensions().get::<aws::sdk::Verified>().is_some()
        {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Request outside session scope")));
        }
        Ok(Some(aws::ec2::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            actor.console_scope.is_some(),
            request,
            &sim.sequence,
        )))
    },
}
