service! {
    name: "blob",
    requires: &[],
    owns: |name: &str| name.starts_with("azure_blob_"),
    visible: |actor: &Principal| actor.console_scope.is_none()
        && actor.selected == tenka_sim_rules::azure::OWNER,
    capabilities: |_, out| {
        out["cloudStorage"]["azure"] = tenka_sim_azure::blob::capabilities();
    },
    before: None,
    handle: |sim, actor, request, db| {
        if actor.console_scope.is_some() || actor.selected != tenka_sim_rules::azure::OWNER {
            return Ok(Some(error(StatusCode::FORBIDDEN, "Forbidden")));
        }
        if !matches!(request.method().as_str(), "GET" | "HEAD" | "PUT") {
            return Ok(Some(error(StatusCode::NOT_IMPLEMENTED, "NotImplemented")));
        }
        let db = db.get()?;
        let account = tenka_sim_azure::blob::Account::open(db).map_err(|_| ())?;
        Ok(Some(account.handle(db, &sim.host, &actor.selected, request)))
    },
}
