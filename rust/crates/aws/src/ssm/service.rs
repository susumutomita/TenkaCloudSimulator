service! {
    name: "ssm",
    requires: &[],
    owns: |name: &str| {
        name.starts_with("aws_ssm_")
            || name.starts_with("aws_cloudtrail_events")
            || matches!(
                name,
                "aws_cfn_stacks"
                    | "aws_cfn_ownership"
                    | "aws_iam_roles"
                    | "aws_iam_role_generation"
                    | "aws_iam_role_policies"
                    | "aws_iam_managed_policies"
                    | "aws_iam_managed_policy_versions"
                    | "aws_iam_role_managed_policies"
                    | "aws_iam_role_boundaries"
            )
    },
    capabilities: |sim, out| {
        let types = if sim.ssm_key.is_some() {
            &["String", "StringList", "SecureString"][..]
        } else {
            &["String", "StringList"][..]
        };
        out["services"]["ssm"] = aws::ssm::documents::ssm_capabilities(types);
    },
    before: None,
    handle: |sim, actor, request, db| {
        if !request
            .headers()
            .get("x-amz-target")
            .is_some_and(|v| v.as_bytes().starts_with(b"AmazonSSM."))
        {
            return Ok(None);
        }
        let session = request.extensions().get::<aws::sdk::Session>();
        use aws::shared::Principal;
        let who = match session {
            Some(session) => Principal::Live(session, actor.console_scope.as_ref()),
            None => Principal::Local(&actor.selected),
        };
        db.release();
        if let Some(reply) = sim.machine_request(who, request) {
            return Ok(Some(reply));
        }
        let db = db.get()?;
        let reply = if request
            .headers()
            .get("x-amz-target")
            .and_then(|v| v.to_str().ok())
            .is_some_and(aws::documents::owns)
        {
            aws::documents::handle(db, &sim.host, who, request)
        } else {
            aws::ssm::handle(db, &sim.host, sim.ssm_key.as_ref(), who, request)
        };
        Ok(Some(reply))
    },
}
