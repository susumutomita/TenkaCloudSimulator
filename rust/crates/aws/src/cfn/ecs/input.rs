//! Convert the supported CloudFormation properties, then validate them against
//! the RegisterTaskDefinition input shape used by the native catalog.
use super::{Error, Result, Value, internal};
use std::sync::LazyLock;

static MODEL: LazyLock<Value> = LazyLock::new(|| {
    serde_json::from_str(include_str!(concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../../internal/aws/catalog/models/ecs.json"
    )))
    .expect("embedded ECS model")
});

fn native(v: &Value) -> Result<Value> {
    Ok(match v {
        Value::Object(obj) => {
            let mut output = serde_json::Map::new();
            for (key, value) in obj {
                match key.as_str() {
                    "Options" => {
                        output.insert("options".into(), value.clone());
                    }
                    "Family"
                    | "Cpu"
                    | "Memory"
                    | "NetworkMode"
                    | "RequiresCompatibilities"
                    | "ExecutionRoleArn"
                    | "TaskRoleArn"
                    | "ContainerDefinitions"
                    | "Name"
                    | "Essential"
                    | "Image"
                    | "PortMappings"
                    | "ContainerPort"
                    | "HostPort"
                    | "Protocol"
                    | "AppProtocol"
                    | "Environment"
                    | "Value"
                    | "Secrets"
                    | "ValueFrom"
                    | "LogConfiguration"
                    | "LogDriver"
                    | "Tags"
                    | "Key" => {
                        let mut field = key.clone();
                        field[..1].make_ascii_lowercase();
                        output.insert(field, native(value)?);
                    }
                    _ => {
                        return Err(Error::validation(format!(
                            "unsupported task definition property {}",
                            tenka_sim_rules::policy::quoted_key(key)
                        )));
                    }
                }
            }
            Value::Object(output)
        }
        Value::Array(items) => Value::Array(items.iter().map(native).collect::<Result<_>>()?),
        other => other.clone(),
    })
}

fn string(shape: &Value, text: &str, at: &str) -> Result<()> {
    let len = text.chars().count() as u64;
    if let Some(min) = shape["min"].as_u64()
        && len < min
    {
        return Err(Error::validation(format!(
            "{at} must be at least {min} characters."
        )));
    }
    if let Some(max) = shape["max"].as_u64()
        && len > max
    {
        return Err(Error::validation(format!(
            "{at} must be at most {max} characters."
        )));
    }
    if let Some(choices) = shape["enum"].as_array()
        && !choices.iter().any(|v| v == text)
    {
        let allowed = choices
            .iter()
            .filter_map(Value::as_str)
            .collect::<Vec<_>>()
            .join(", ");
        return Err(Error::validation(format!("{at} must be one of {allowed}.")));
    }
    // Only TagKey and TagValue have patterns in the supported subset.
    if let Some(pattern) = shape["pattern"].as_str() {
        static TAG: LazyLock<regex::Regex> = LazyLock::new(|| {
            regex::Regex::new(
                MODEL["shapes"]["TagKey"]["pattern"]
                    .as_str()
                    .expect("ECS TagKey pattern"),
            )
            .expect("embedded ECS tag regex")
        });
        if TAG.as_str() != pattern {
            return Err(internal());
        }
        if !TAG.is_match(text) {
            return Err(Error::validation(format!(
                "{at} does not match the official pattern."
            )));
        }
    }
    Ok(())
}

fn decode(name: &Value, v: &mut Value, at: &str, depth: usize, nodes: &mut usize) -> Result<()> {
    *nodes += 1;
    if depth > 24 || *nodes > 4096 {
        return Err(Error::validation(format!(
            "Request structure exceeds the simulator's bounded nesting or size at {at}."
        )));
    }
    if v.is_null() {
        return Err(Error::validation(format!("Null is not accepted for {at}.")));
    }
    let shape = &MODEL["shapes"][name.as_str().ok_or_else(internal)?];
    let expected = |what: &str| Error::validation(format!("Expected {what} for {at}."));
    match shape["type"].as_str() {
        Some("structure") => {
            let obj = v.as_object_mut().ok_or_else(|| expected("an object"))?;
            for (key, member) in obj.iter_mut() {
                let field = shape["members"].get(key).ok_or_else(|| {
                    Error::validation(format!(
                        "Unknown member {at}.{key} is not part of the official input shape."
                    ))
                })?;
                decode(
                    &field["shape"],
                    member,
                    &format!("{at}.{key}"),
                    depth + 1,
                    nodes,
                )?;
            }
            if let Some(required) = shape["required"].as_array() {
                for key in required.iter().filter_map(Value::as_str) {
                    if !obj.contains_key(key) {
                        return Err(Error::validation(format!(
                            "Missing required member {at}.{key}."
                        )));
                    }
                }
            }
        }
        Some("list") => {
            let list = v.as_array_mut().ok_or_else(|| expected("a list"))?;
            if let Some(max) = shape["max"].as_u64()
                && list.len() as u64 > max
            {
                return Err(Error::validation(format!(
                    "{at} must have at most {max} elements or bytes."
                )));
            }
            for (index, item) in list.iter_mut().enumerate() {
                decode(
                    &shape["member"]["shape"],
                    item,
                    &format!("{at}[{index}]"),
                    depth + 1,
                    nodes,
                )?;
            }
        }
        Some("map") => {
            for (key, member) in v.as_object_mut().ok_or_else(|| expected("a map"))? {
                decode(
                    &shape["key"]["shape"],
                    &mut Value::String(key.clone()),
                    &format!("{at} key"),
                    depth + 1,
                    nodes,
                )?;
                decode(
                    &shape["value"]["shape"],
                    member,
                    &format!("{at}.{key}"),
                    depth + 1,
                    nodes,
                )?;
            }
        }
        Some("string") => string(shape, v.as_str().ok_or_else(|| expected("a string"))?, at)?,
        Some("integer") => {
            let number = v
                .as_i64()
                .or_else(|| v.as_str()?.parse::<i64>().ok())
                .ok_or_else(|| expected("an integer"))?;
            *v = number.into();
        }
        Some("boolean") => {
            if !v.is_boolean() {
                return Err(expected("a boolean"));
            }
        }
        _ => return Err(internal()),
    }
    Ok(())
}

// strconv.ParseFloat also accepts separators and hexadecimal literals. Only
// positive finite numbers can yield a supported Fargate size.
fn quantity(raw: &str) -> Option<f64> {
    fn digits(text: &str, radix: u32) -> Option<String> {
        let bytes = text.as_bytes();
        for (i, b) in bytes.iter().enumerate() {
            if *b == b'_'
                && (i == 0
                    || !(bytes[i - 1] as char).is_digit(radix)
                    || !(*bytes.get(i + 1)? as char).is_digit(radix))
            {
                return None;
            }
        }
        Some(text.replace('_', ""))
    }
    let Some(hex) = raw.strip_prefix('+').unwrap_or(raw).strip_prefix("0x") else {
        return digits(raw, 10)?.parse().ok();
    };
    let (fraction, power) = hex.split_once('p')?;
    let fraction = if let Some(f) = fraction.strip_prefix('_') {
        if !f.as_bytes().first()?.is_ascii_hexdigit() {
            return None;
        }
        f
    } else {
        fraction
    };
    let fraction = digits(fraction, 16)?;
    let mut power = digits(power, 10)?.parse::<i64>().ok()?;
    let (whole, part) = fraction.split_once('.').unwrap_or((&fraction, ""));
    power = power.checked_sub(4 * part.len() as i64)?;
    let mut bits = 0u64;
    // Keep guard bits plus a sticky bit so the cast rounds once to binary64.
    for digit in whole.chars().chain(part.chars()) {
        let next = u64::from(digit.to_digit(16)?);
        if bits < 1 << 56 {
            bits = bits * 16 + next;
        } else {
            bits |= u64::from(next != 0);
            power = power.checked_add(4)?;
        }
    }
    if !(-128..=128).contains(&power) {
        return None;
    }
    Some(bits as f64 * 2.0f64.powi(power as i32))
}

fn units(value: &Value, unit: &str) -> Option<i64> {
    let text = value.as_str()?.trim().to_ascii_lowercase();
    if let Some(raw) = text.strip_suffix(unit) {
        let number = quantity(raw.trim())?;
        return (number > 0.).then_some((number * 1024.) as i64);
    }
    text.parse::<i64>().ok().filter(|n| *n > 0)
}

fn supported(cpu: i64, memory: i64) -> bool {
    let within = |low: i64, high: i64, step: i64| {
        (low..=high).contains(&memory) && (memory - low) % step == 0
    };
    match cpu {
        256 => matches!(memory, 512 | 1024 | 2048),
        512 => within(1024, 4096, 1024),
        1024 => within(2048, 8192, 1024),
        2048 => within(4096, 16384, 1024),
        4096 => within(8192, 30720, 1024),
        8192 => within(16384, 61440, 4096),
        16384 => within(32768, 122880, 8192),
        _ => false,
    }
}

pub(super) fn validate(props: &Value) -> Result<Value> {
    let mut input = if props.is_null() {
        Value::Object(Default::default())
    } else {
        native(props)?
    };
    let shape = &MODEL["operations"]["RegisterTaskDefinition"]["input"];
    decode(
        shape,
        &mut input,
        shape.as_str().ok_or_else(internal)?,
        0,
        &mut 0,
    )?;
    let family = input["family"].as_str().ok_or_else(internal)?;
    if !(1..=255).contains(&family.len())
        || !family
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
    {
        return Err(Error::validation(
            "Task definition families contain up to 255 letters, numbers, hyphens and underscores.",
        ));
    }
    if input["requiresCompatibilities"]
        .as_array()
        .is_some_and(|items| items.iter().any(|item| item == "FARGATE"))
    {
        if input["networkMode"] != "awsvpc" {
            return Err(Error::validation(
                "Fargate task definitions require the awsvpc network mode.",
            ));
        }
        if !units(&input["cpu"], "vcpu")
            .zip(units(&input["memory"], "gb"))
            .is_some_and(|(cpu, mem)| supported(cpu, mem))
        {
            return Err(Error::validation(
                "Fargate task definitions require a supported task-level cpu and memory combination.",
            ));
        }
    }
    Ok(input)
}
