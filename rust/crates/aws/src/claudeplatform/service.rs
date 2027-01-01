service! {
    name: "claudeplatform",
    requires: &["bedrock_runtime"],
    owns: |name: &str| name.starts_with("aws_claude_"),
    listed: "aws-external-anthropic",
    console: |_: &Principal| true,
    capabilities: |sim, out| {
        out["services"]["aws-external-anthropic"] = aws::claudeplatform::capabilities(sim.inference.as_deref());
    },
    before: None,
    handle: |sim, actor, request, db| {
        use aws::claudeplatform::{self, Caller};
        if !claudeplatform::matches(request) {
            return Ok(None);
        }
        // A participant has one identity, however often the header names it.
        if !actor.is_operator() && let Ok(name) = actor.selected.parse() {
            request.headers_mut().insert("x-simulator-principal", name);
        }
        let caller = Caller {
            principal: &actor.selected,
            // Without authentication nobody has an identity.
            ordinary: sim.access.is_some()
                && actor.console_scope.is_none()
                && request.extensions().get::<aws::sdk::Session>().is_none(),
        };
        claudeplatform::handle(db.release(), &sim.host, sim.inference.as_deref(), &caller, request)
            .map(Some)
            .map_err(|_| ())
    },
}
