service! {
    name: "bedrock_runtime",
    requires: &[],
    owns: |_| false,
    capabilities: |sim, out| {
        out["services"]["bedrock-runtime"] =
            aws::bedrock_runtime::capabilities(sim.inference.as_deref());
    },
    before: None,
    handle: |sim, actor, request, db| {
        let session = request.extensions().get::<aws::sdk::Session>();
        let ordinary = actor.console_scope.is_none() && session.is_none();
        // No workspace can admit a message yet, so none reaches a model.
        if let Some(reply) = aws::bedrock_runtime::claude(&sim.host, request, ordinary, |_, _| {
            Err(aws::bedrock_runtime::Error::Disabled)
        }).map_err(|_| ())? {
            return Ok(Some(reply));
        }
        if !aws::bedrock_runtime::selected(request.headers(), request.uri().path()) {
            return Ok(None);
        }
        // The lock covers the policy read only. A generation can take minutes.
        let principal = &actor.selected;
        aws::bedrock_runtime::handle(
            &sim.host,
            sim.inference.as_deref(),
            principal,
            request,
            |action, resource| {
                let policy = {
                    let state = db.get()?;
                    match session {
                        Some(s) if s.name() == principal && s.expires() > sim.host.unix_millis() => {
                            s.snapshot(state).ok_or(())?
                        }
                        Some(_) => return Err(()),
                        None => tenka_sim_core::policy::Identities::snapshot_in(state, principal)
                            .map_err(|_| ())?,
                    }
                };
                db.release();
                Ok(policy.decision(action, resource))
            },
        ).map(Some).map_err(|_| ())
    },
}
