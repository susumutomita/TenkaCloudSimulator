service! {
    name: "bedrock_runtime",
    requires: &[],
    owns: |_| false,
    // No model is available until the host supplies an admitted backend.
    capabilities: |_, _| {},
    before: None,
    handle: |sim, actor, request, _| {
        let ordinary = actor.console_scope.is_none()
            && request.extensions().get::<aws::sdk::Session>().is_none();
        aws::bedrock_runtime::handle(&sim.host, request, ordinary, |_, _| {
            Err(aws::bedrock_runtime::Error::Disabled)
        }).map_err(|_| ())
    },
}
