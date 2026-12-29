use super::*;
fn action(f: &mut Form) -> Result<Action> {
    let fail = |msg| err("InvalidLoadBalancerAction", msg);
    if f.count("DefaultActions", 5)? != 1 {
        return Err(fail("Exactly one default action is supported."));
    }
    let key = |field: &str| format!("DefaultActions.member.1.{field}");
    let mut action = Action {
        kind: f.text(&key("Type")),
        order: f.integer(&key("Order"), 1, 50000)?.unwrap_or_default(),
        ..Default::default()
    };
    match action.kind.as_str() {
        "forward" => {
            let fixed = key("FixedResponseConfig.");
            if f.values.keys().any(|k| k.starts_with(&fixed)) {
                return Err(fail("A forward action cannot include a fixed response."));
            }
            action.target_group_arn = f.text(&key("TargetGroupArn"));
            action.weight = 1;
            let list = key("ForwardConfig.TargetGroups");
            let item = format!("{list}.member.1.TargetGroupArn");
            if f.values.contains_key(&item) || f.values.contains_key(&list) {
                if f.count(&list, 5)? != 1 {
                    return Err(fail("Forward actions support exactly one target group."));
                }
                let arn = f.text(&item);
                if !action.target_group_arn.is_empty() && action.target_group_arn != arn {
                    return Err(fail(
                        "TargetGroupArn and ForwardConfig must name the same target group.",
                    ));
                }
                action.target_group_arn = arn;
                action.weight = f
                    .integer(&format!("{list}.member.1.Weight"), 0, 999)?
                    .unwrap_or(1);
                if action.weight == 0 {
                    return Err(fail(
                        "A single forward target group needs a positive weight.",
                    ));
                }
                if f.boolean(&key("ForwardConfig.TargetGroupStickinessConfig.Enabled"))?
                    == Some(true)
                {
                    return Err(fail("Target group stickiness is not simulated."));
                }
            }
            if action.target_group_arn.is_empty() {
                return Err(fail("A forward action needs a target group."));
            }
        }
        "fixed-response" => {
            action.fixed_status = f.text(&key("FixedResponseConfig.StatusCode"));
            if !matches!(
                action.fixed_status.as_bytes(),
                [b'2' | b'4' | b'5', b'0'..=b'9', b'0'..=b'9']
            ) {
                return Err(invalid(
                    "FixedResponseConfig StatusCode must be a 2XX, 4XX or 5XX code.",
                ));
            }
            if let Some(ct) = f.get(&key("FixedResponseConfig.ContentType")) {
                if !matches!(
                    ct.as_str(),
                    "text/plain"
                        | "text/css"
                        | "text/html"
                        | "application/javascript"
                        | "application/json"
                ) {
                    return Err(invalid(
                        "FixedResponseConfig ContentType is not one of the documented values.",
                    ));
                }
                action.fixed_content_type = ct;
            }
            action.fixed_body = f.text(&key("FixedResponseConfig.MessageBody"));
            if action.fixed_body.len() > 1024
                || action
                    .fixed_body
                    .chars()
                    .any(|c| c == '\u{fffd}' || c < ' ' && !matches!(c, '\n' | '\r' | '\t'))
            {
                return Err(invalid(
                    "FixedResponseConfig MessageBody must be UTF-8 text of at most 1024 bytes.",
                ));
            }
        }
        "redirect" | "authenticate-oidc" | "authenticate-cognito" | "jwt-validation" => {
            return Err(fail(
                "Only forward and fixed-response actions are simulated.",
            ));
        }
        _ => return Err(invalid("Unknown action type.")),
    }
    Ok(action)
}
pub(crate) fn listener(f: &mut Form, region: &str) -> Result<Listener> {
    let load_balancer_arn = f.text("LoadBalancerArn");
    let protocol = f.text("Protocol");
    match protocol.as_str() {
        "HTTP" | "TCP" => {}
        "HTTPS" | "TLS" | "UDP" | "TCP_UDP" | "GENEVE" | "QUIC" | "TCP_QUIC" => {
            return Err(err(
                "UnsupportedProtocol",
                "Only HTTP listeners and the TCP listeners of Network Load Balancers are simulated; HTTPS needs certificates that this simulator does not provide.",
            ));
        }
        _ => return Err(invalid("Protocol must be HTTP or TCP.")),
    }
    let port = f
        .integer("Port", 1, 65535)?
        .ok_or_else(|| invalid("Port is required for a listener."))?;
    Ok(Listener {
        region: region.into(),
        load_balancer_arn,
        protocol,
        port,
        action: action(f)?,
        tags: f.tags()?,
        ..Default::default()
    })
}
pub(crate) fn targets(f: &mut Form, limit: usize) -> Result<(Vec<String>, i64)> {
    let mut out = Vec::new();
    let mut port = 0;
    for i in 1..=f.count("Targets", limit)? {
        let key = |field: &str| format!("Targets.member.{i}.{field}");
        let id = f.text(&key("Id"));
        if arn_region(&id, "Application Load Balancer").is_some() {
            port = f.integer(&key("Port"), 1, 65535)?.unwrap_or(port);
        } else if let Some((instance, own)) = instance_target(&id) {
            if own != 0 {
                return Err(err(
                    "InvalidTarget",
                    "The port of an instance is given in Port.",
                ));
            }
            if let Some(n) = f.integer(&key("Port"), 1, 65535)? {
                out.push(target_key(instance, n));
                continue;
            }
        } else {
            if f.get(&key("AvailabilityZone"))
                .is_some_and(|zone| zone != "all")
            {
                return Err(err(
                    "InvalidTarget",
                    "Lambda targets accept only the AvailabilityZone value all.",
                ));
            }
            if f.values.contains_key(&key("Port")) {
                return Err(err("InvalidTarget", "Lambda targets do not accept a port."));
            }
        }
        out.push(id);
    }
    Ok((out, port))
}
