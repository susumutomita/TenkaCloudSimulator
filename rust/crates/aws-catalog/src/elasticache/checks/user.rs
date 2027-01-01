use super::*;

pub(super) fn version(v: &mut Fields, engine: &str) {
    let min = match engine {
        "redis" => "6.0",
        "valkey" => "7.2",
        _ => "",
    };
    v.insert("MinimumEngineVersion".into(), string(min));
}

pub(super) fn check(v: &mut Fields, create: bool) -> Checked {
    if v.contains_key("Passwords")
        || v.contains_key("NoPasswordRequired")
        || matches!(v.get("AuthenticationMode"),Some(Raw::Object(mode))
            if text(mode.get("Type"))!="iam"||!matches!(mode.get("Passwords"),None|Some(Raw::Null)))
    {
        return Err(invalid(
            "Only iam authentication is supported: the simulator never stores passwords.",
        ));
    }
    if create {
        if !v.contains_key("AuthenticationMode") {
            return Err(failure(
                COMBINATION,
                "Specify AuthenticationMode with Type iam.",
            ));
        }
        let id = text(v.get("UserId"));
        if text(v.get("UserName")) != id {
            return Err(invalid(
                "The user name of an IAM-authenticated user must equal its user ID.",
            ));
        }
        if id.eq_ignore_ascii_case("default") {
            return Err(invalid(
                "The default user is reserved and not modeled by the simulator.",
            ));
        }
    } else {
        v.remove("AuthenticationMode");
    }
    if let Some(Raw::String(engine)) = v.get("Engine") {
        if !matches!(engine.as_str(), "valkey" | "redis") {
            return Err(invalid("Engine must be valkey or redis."));
        }
        if create {
            let engine = engine.clone();
            version(v, &engine);
        }
    }
    if create {
        v.remove("AuthenticationMode");
        v.insert(
            "Authentication".into(),
            Raw::Object(Fields::from([("Type".into(), string("iam"))])),
        );
        tags(v)?;
    }
    Ok(())
}
