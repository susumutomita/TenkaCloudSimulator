service! {
    name: "cloudformation",
    requires: &["ssm", "iam", "logs", "s3"],
    owns: |name: &str| {
        matches!(
            name,
            "aws_cfn_delete_tokens"
                | "aws_cfn_event_history"
                | "aws_cfn_events"
                | "aws_wafv2_associations"
                | "aws_wafv2_acls"
        )
    },
    capabilities: |_sim, out| {
        out["services"]["cloudformation"] =
            serde_json::json!({"resourceTypes":aws::cloudformation::RESOURCE_TYPES});
        // The signed SDK and console both require an access authority.
        #[cfg(all(feature = "aws", not(target_family = "wasm")))]
        if _sim.access.is_some() {
            use tenka_sim_rules::sdk::Service;
            let signed = [
                Service::Sts,
                Service::Iam,
                Service::CloudFormation,
                Service::Ssm,
                #[cfg(feature = "python")]
                Service::Lambda,
                Service::S3,
            ];
            out["nativeSdk"] = serde_json::json!({
                "version": 1, "services": signed.map(Service::as_str)
            });
            #[cfg(feature = "console")]
            {
                out["consoleHandoff"] =
                    serde_json::json!({"version": 1, "services": ["ssm-parameter"]});
            }
        }
    },
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() {
            return Ok(None);
        }
        let reply = aws::cloudformation::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            !actor.is_operator(),
            request,
        );
        #[cfg(all(feature = "aws", feature = "python", not(target_family = "wasm")))]
        if reply.as_ref().is_some_and(|r| {
            r.extensions()
                .get::<aws::cloudformation::StackChanged>()
                .is_some()
        }) {
            sim.stack_wake
                .store(true, std::sync::atomic::Ordering::Release);
        }
        Ok(reply)
    },
}
