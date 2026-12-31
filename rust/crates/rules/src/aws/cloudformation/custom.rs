//! Native resources are committed before any custom resource is invoked.
use super::{Object, Result, Value, declarations::custom, dependencies, walk_references};
use alloc::{
    collections::{BTreeMap, BTreeSet},
    format,
    string::ToString,
    vec::Vec,
};
fn kind<'a>(resources: &'a Object, key: &str) -> &'a str {
    resources
        .get(key)
        .and_then(Value::object)
        .and_then(|v| v.get("Type"))
        .map_or("", Value::text)
}
pub fn uses(value: &Value, resources: &Object) -> bool {
    let mut found = false;
    walk_references(value, |name| {
        found |= custom(kind(resources, name.split('.').next().unwrap_or_default()))
    });
    found
}
pub fn check(resources: &Object) -> Result<()> {
    if !resources.keys().any(|k| custom(kind(resources, k))) {
        return Ok(());
    }
    let mut needs = BTreeMap::new();
    for (k, v) in resources {
        needs.insert(
            k.as_str(),
            dependencies(v.object().ok_or("Resource must be an object.")?, resources)?,
        );
    }
    for (k, links) in &needs {
        match kind(resources, k) {
            t if custom(t) => {
                let mut left: Vec<_> = links.iter().collect();
                let mut seen = BTreeSet::new();
                while let Some(next) = left.pop() {
                    if !seen.insert(next) {
                        continue;
                    }
                    if matches!(
                        kind(resources, next),
                        "AWS::EC2::Instance" | "AWS::RDS::DBInstance"
                    ) {
                        return Err(format!(
                            "The custom resource {k} needs the instance or the DB instance that runs in it. In the simulator an AWS::EC2::Instance starts after all custom resources of its stack."
                        ));
                    }
                    if let Some(more) = needs.get(next.as_str()) {
                        left.extend(more);
                    }
                }
            }
            "AWS::EC2::Instance" => {
                if resources[*k]
                    .object()
                    .and_then(|o| o.get("Properties"))
                    .is_some_and(|p| uses(p, resources))
                {
                    return Err(format!(
                        "{k} uses a value of a custom resource. In the simulator an instance can only wait for a custom resource, with DependsOn."
                    ));
                }
            }
            _ => {
                if let Some(name) = links.iter().find(|n| custom(kind(resources, n))) {
                    return Err(format!(
                        "{k} depends on the custom resource {name}. In the simulator only other custom resources, an instance and Outputs can use a custom resource."
                    ));
                }
            }
        }
    }
    Ok(())
}
pub fn scalars(value: &Value) -> Result<Value> {
    Ok(match value {
        Value::Null => {
            return Err("null is not allowed in the properties of a custom resource.".into());
        }
        Value::Bool(v) => Value::String(v.to_string()),
        Value::Number(s) | Value::String(s) => Value::String(s.clone()),
        Value::Array(a) => Value::Array(a.iter().map(scalars).collect::<Result<_>>()?),
        Value::Object(o) => Value::Object(
            o.iter()
                .map(|(k, v)| Ok((k.clone(), scalars(v)?)))
                .collect::<Result<_>>()?,
        ),
    })
}
