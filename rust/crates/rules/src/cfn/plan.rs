//! Select active resources and validate dependencies before touching storage.
use super::{Object, Result, Value, Values, conditions, resource_order};
use alloc::{collections::BTreeMap, format, string::String, vec::Vec};

type Strings = BTreeMap<String, String>;
type Flags = BTreeMap<String, bool>;

pub struct Plan {
    pub enabled: Flags,
    conditions: Flags,
    pub resources: Object,
    pub order: Vec<String>,
}
impl Plan {
    pub fn prepare(template: &Object, refs: &Strings) -> Result<Self> {
        let empty = Object::new();
        let raw = template
            .get("Resources")
            .and_then(Value::object)
            .ok_or("Require 1–100 supported resources.")?;
        let conditions = conditions::values(
            template
                .get("Conditions")
                .and_then(Value::object)
                .unwrap_or(&empty),
            refs,
        )?;
        let mut enabled = Flags::new();
        for (key, item) in raw {
            if refs.contains_key(key) {
                return Err("Resource logical ID conflicts with parameter.".into());
            }
            enabled.insert(
                key.clone(),
                conditions::enabled(item.object().unwrap_or(&empty), &conditions)?,
            );
        }
        let mut resources = Object::new();
        for (key, item) in raw {
            let obj = item.object().unwrap_or(&empty);
            let props = obj.get("Properties").unwrap_or(&Value::Null);
            let selected = conditions::select(props, &conditions)
                .ok()
                .flatten()
                .ok_or("Invalid conditional resource properties.")?;
            conditions::links(props, raw, refs, &enabled, false)?;
            conditions::links(&selected, raw, refs, &enabled, enabled[key])?;
            conditions::dependency(
                obj.get("DependsOn").unwrap_or(&Value::Null),
                raw,
                &enabled,
                enabled[key],
            )?;
            let mut copy = obj.clone();
            copy.remove("Condition");
            copy.insert("Properties".into(), selected);
            resources.insert(key.clone(), Value::Object(copy));
        }
        let order = resource_order(&resources)?;
        super::custom::check(&resources)?;
        Ok(Self {
            enabled,
            conditions,
            resources,
            order,
        })
    }

    pub fn outputs(&self, raw: &Object, resolver: &mut Values) -> Result<Strings> {
        let mut results = Strings::new();
        self.for_outputs(raw, resolver, |key, projected, resolver| {
            let Value::String(value) = resolver.resolve(projected)? else {
                return Err("Outputs must resolve to strings.".into());
            };
            results.insert(key.into(), value);
            Ok(())
        })?;
        Ok(results)
    }
    pub fn for_outputs(
        &self,
        raw: &Object,
        resolver: &mut Values,
        mut consume: impl FnMut(&str, &Value, &mut Values) -> Result<()>,
    ) -> Result<()> {
        for (key, item) in raw {
            let output = item.object().ok_or("Output must be an object.")?;
            let v = output.get("Value").ok_or("Output requires Value.")?;
            if output
                .get("Description")
                .is_some_and(|v| !matches!(v, Value::String(_)))
            {
                return Err("Output Description must be a string.".into());
            }
            for field in output.keys() {
                if !matches!(field.as_str(), "Value" | "Description" | "Condition") {
                    return Err(format!("Unsupported output attribute: {field}"));
                }
            }
            let active = conditions::enabled(output, &self.conditions)?;
            let projected = conditions::select(v, &self.conditions)
                .ok()
                .flatten()
                .ok_or("Invalid conditional output value.")?;
            conditions::links(v, &self.resources, &resolver.refs, &self.enabled, false)?;
            if active {
                conditions::links(
                    &projected,
                    &self.resources,
                    &resolver.refs,
                    &self.enabled,
                    true,
                )?;
                consume(key, &projected, resolver)?;
            }
        }
        Ok(())
    }
}

pub fn parameter(p: &Object, generated: &str) -> Result<String> {
    for k in p.keys() {
        if !matches!(
            k.as_str(),
            "Name" | "Value" | "Type" | "Description" | "Tier"
        ) {
            return Err(format!("Unsupported parameter property: {k}"));
        }
    }
    let text = |k: &str| p.get(k).map_or("", Value::text);
    let name = p.get("Name").map_or(generated, Value::text);
    let value = text("Value");
    if !crate::parameters::valid(name)
        || !matches!(text("Type"), "String" | "StringList")
        || value.is_empty()
        || value.len() > 4096
    {
        return Err("Invalid or unsupported SSM parameter properties.".into());
    }
    if !matches!(text("Tier"), "" | "Standard") {
        return Err("Only Standard parameters are supported.".into());
    }
    if text("Type") == "StringList" && value.split(',').any(|s| s.trim().is_empty()) {
        return Err("StringList elements cannot be empty.".into());
    }
    if text("Description").len() > 1024 {
        return Err("Parameter description exceeds 1024 bytes.".into());
    }
    Ok(name.into())
}
