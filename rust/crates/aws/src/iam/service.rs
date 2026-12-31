service! {
    name: "iam",
    requires: &[],
    owns: |name: &str| name.starts_with("aws_iam_"),
    capabilities: |_, _, out| {
        let mut iam = aws::iam::roles::capabilities();
        if !cfg!(feature = "aws") {
            iam["instanceProfileCloudFormation"] = serde_json::json!(false);
        }
        out["services"]["iam"] = iam;
    },
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() {
            return Ok(None);
        }
        Ok(aws::iam::roles::http::handle(
            db.get()?,
            &sim.host,
            &actor.selected,
            request,
            &sim.sequence,
        ))
    },
}
