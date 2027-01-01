use super::*;
use sha2::{Digest, Sha256};

pub(super) enum Declared {
    Balancer(elb::LoadBalancer),
    Group(elb::TargetGroup, Option<String>),
    Listener(elb::Listener),
}

// Only generated list positions contain dots or a lower-case "member".
// Otherwise a property could alias a different Query field.
fn add(fields: &mut BTreeMap<String, String>, name: &str, value: &Value) -> Result<()> {
    let text = match value {
        Value::Object(obj) => {
            for (key, item) in obj {
                if !key.as_bytes().first().is_some_and(u8::is_ascii_uppercase)
                    || !key.bytes().all(|b| b.is_ascii_alphanumeric())
                {
                    return Err(Error::validation(format!("unsupported property {key}")));
                }
                if name.is_empty() {
                    add(fields, key, item)?;
                } else {
                    add(fields, &format!("{name}.{key}"), item)?;
                }
            }
            return Ok(());
        }
        Value::Array(items) => {
            for (i, item) in items.iter().enumerate() {
                add(fields, &format!("{name}.member.{}", i + 1), item)?;
            }
            return Ok(());
        }
        Value::Bool(b) => b.to_string(),
        Value::Number(n) => n.to_string(),
        Value::String(s) => s.clone(),
        Value::Null => return Err(Error::validation(format!("unsupported value of {name}"))),
    };
    fields.insert(name.into(), text);
    Ok(())
}

pub(super) fn read(record: &Record, key: &str, kind: &str, p: &Value) -> Result<Declared> {
    use std::fmt::Write;
    let mut hash = String::with_capacity(28);
    for byte in Sha256::digest(format!("{}\0{key}", record.id))
        .iter()
        .take(14)
    {
        write!(hash, "{byte:02x}").map_err(|_| internal())?;
    }
    let id = &hash[..16];
    let mut properties = p.as_object().cloned().unwrap_or_default();
    if kind != LISTENER && !properties.contains_key("Name") {
        let name = format!(
            "{}-{}-{}",
            record.name.chars().take(7).collect::<String>(),
            key.chars().take(11).collect::<String>(),
            &hash[16..28]
        );
        properties.insert("Name".into(), Value::String(name));
    }
    let targets = if kind == GROUP && !p["Targets"].is_null() {
        properties.remove("Targets")
    } else {
        None
    };
    let mut fields = BTreeMap::new();
    add(&mut fields, "", &Value::Object(properties))?;
    let mut f = form::Form::new(fields);
    let region = &record.region;
    let declared = match kind {
        LB => {
            let mut lb = form::load_balancer(&mut f, region)?;
            lb.id = id.into();
            lb.stack_id = record.id.clone();
            lb.arn = elb::load_balancer_arn(region, &lb.name, id, &lb.kind);
            Declared::Balancer(lb)
        }
        GROUP => {
            let mut tg = form::target_group(&mut f, region)?;
            f.finish()?;
            tg.id = id.into();
            tg.arn = elb::target_group_arn(region, &tg.name, id);
            // RegisterTargets is its own API request; check its fields separately.
            let mut registrations = BTreeMap::new();
            if let Some(t) = targets {
                add(&mut registrations, "Targets", &t)?;
            }
            f = form::Form::new(registrations);
            let (mut ids, port) = form::targets(&mut f, 1)?;
            let target = ids.pop();
            if let Some(t) = &target
                && (elb::instance_target(t).is_none() || port != 0)
            {
                return Err(Error::validation(
                    "a target group of a stack can only register an instance; register a Lambda function or a load balancer through the API",
                ));
            }
            Declared::Group(tg, target)
        }
        LISTENER => {
            let mut l = form::listener(&mut f, region)?;
            elb::arn(region, &l.load_balancer_arn, "load balancer")?;
            l.arn = elb::listener_arn(&l.load_balancer_arn, id);
            Declared::Listener(l)
        }
        _ => return Err(internal()),
    };
    f.finish()?;
    Ok(declared)
}

pub(in crate::cloudformation) fn compile(
    record: &Record,
    key: &str,
    kind: &str,
    p: &Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    let mut put = |suffix: &str, v: String| {
        attrs.insert(format!("{key}.{suffix}"), v);
    };
    match read(record, key, kind, p)? {
        Declared::Balancer(lb) => {
            put("DNSName", elb::dns_name(&lb));
            put("LoadBalancerArn", lb.arn.clone());
            put("LoadBalancerName", lb.name);
            put(
                "LoadBalancerFullName",
                lb.arn
                    .split_once(":loadbalancer/")
                    .ok_or_else(internal)?
                    .1
                    .into(),
            );
            Ok(lb.arn)
        }
        Declared::Group(tg, _) => {
            put("TargetGroupArn", tg.arn.clone());
            put(
                "TargetGroupFullName",
                format!("targetgroup/{}/{}", tg.name, tg.id),
            );
            put("TargetGroupName", tg.name);
            Ok(tg.arn)
        }
        Declared::Listener(l) => {
            put("ListenerArn", l.arn.clone());
            Ok(l.arn)
        }
    }
}
