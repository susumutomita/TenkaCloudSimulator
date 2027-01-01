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
        // No workspace can admit a message yet, so none reaches a model.
        let ordinary = actor.console_scope.is_none()
            && request.extensions().get::<aws::sdk::Session>().is_none();
        if let Some(reply) = aws::bedrock_runtime::claude(&sim.host, request, ordinary, |_, _| {
            Err(aws::bedrock_runtime::Error::Disabled)
        }).map_err(|_| ())? {
            return Ok(Some(reply));
        }
        if !aws::bedrock_runtime::selected(request.headers(), request.uri().path()) {
            return Ok(None);
        }
        // A participant has one identity, however often the header names it.
        if actor.authenticated != tenka_sim_core::policy::ADMINISTRATOR
            && let Ok(name) = actor.selected.parse()
        {
            request.headers_mut().insert("x-simulator-principal", name);
        }
        let session = request.extensions().get::<aws::sdk::Session>();
        // An earlier service may have left the lock here. A generation can
        // take minutes, so the lock covers the read of the policies only.
        db.release();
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
