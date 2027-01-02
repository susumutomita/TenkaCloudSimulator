//! Admission fixes the callback target and saves only the known references
//! needed after native resources commit. Response attributes stay private.
use super::{
    compile::json,
    from_json,
    records::{Custom, Record, Resource},
};
use tenka_sim_rules::cfn::{
    Object, Result, VALUES_BYTES, VALUES_LIMIT_ERROR, Value, Values, custom, gives_list,
    plan::Plan, walk_references,
};

fn know(record: &mut Record, raw: &Value, values: &mut Values) -> Result<()> {
    let deferred = record.deferred.get_or_insert_with(Default::default);
    deferred
        .known
        .insert("AWS::Region".into(), record.region.clone());
    let mut check = Ok(());
    walk_references(raw, |name| {
        if check.is_err() || deferred.known.contains_key(name) {
            return;
        }
        if let Some(known) = values.refs.get(name).or_else(|| values.attrs.get(name)) {
            check = values
                .budget
                .text(name)
                .and_then(|_| values.budget.text(known));
            deferred.known.insert(name.into(), known.clone());
        }
    });
    check
}
fn compile(region: &str, raw: &Value, values: &mut Values) -> Result<Custom> {
    let props = raw
        .object()
        .filter(|o| !matches!(o.get("ServiceToken"), None | Some(Value::Null)))
        .ok_or("A custom resource requires ServiceToken.")?;
    let mut fixed = |field: &str| {
        values.resolve(&props[field]).map_err(|e| {
            if e == VALUES_LIMIT_ERROR {
                e
            } else {
                format!("{field} cannot come from another custom resource.")
            }
        })
    };
    let token = fixed("ServiceToken")?;
    let function = token.text();
    let prefix = crate::lambda::store::arn(region, "");
    if !function
        .strip_prefix(&prefix)
        .is_some_and(tenka_sim_rules::lambda::name)
    {
        return Err("ServiceToken must be the ARN of a Lambda function in the Region of the stack, without a version or alias. The simulator does not support an Amazon SNS topic here.".into());
    }
    let declared = json(&custom::scalars(raw)?);
    let timeout = if props.contains_key("ServiceTimeout") {
        fixed("ServiceTimeout")?
            .text()
            .parse::<u64>()
            .ok()
            .filter(|n| (1..=3600).contains(n))
            .ok_or("ServiceTimeout must be from 1 to 3600 seconds.")?
    } else {
        3600
    };
    Ok(Custom {
        declared,
        function: function.into(),
        timeout,
        ..Default::default()
    })
}
pub(super) fn admit(
    record: &mut Record,
    key: &str,
    entry: &Object,
    enabled: bool,
    values: &mut Values,
) -> Result<()> {
    let raw = &entry["Properties"];
    let c = compile(&record.region, raw, values).map_err(|e| format!("{key}: {e}"))?;
    if enabled {
        know(record, raw, values)?;
        record.resources.push(Resource {
            logical_id: key.into(),
            kind: entry["Type"].text().into(),
            custom: Some(c),
            retain: entry
                .get("DeletionPolicy")
                .is_some_and(|v| v.text() == "Retain"),
            ..Default::default()
        });
    }
    Ok(())
}
pub(super) fn outputs(
    record: &mut Record,
    plan: &Plan,
    raw: &Object,
    values: &mut Values,
) -> Result<()> {
    plan.for_outputs(raw, values, |key, value, values| {
        let encoded = if custom::uses(value, &plan.resources) {
            if gives_list(value) {
                return Err("Outputs must resolve to strings.".into());
            }
            know(record, value, values)?;
            json(&custom::scalars(value)?)
        } else {
            let Value::String(text) = values.resolve(value)? else {
                return Err("Outputs must resolve to strings.".into());
            };
            text.into()
        };
        record
            .deferred
            .as_mut()
            .ok_or("Missing deferred outputs.")?
            .outputs
            .insert(key.into(), encoded);
        Ok(())
    })?;
    if let Some(d) = record.deferred.as_mut() {
        d.left = values.budget.0;
    }
    Ok(())
}
pub(super) fn resolve(
    record: &mut Record,
    raw: &serde_json::Value,
    mask: bool,
    limit: usize,
) -> Result<Value> {
    let d = record
        .deferred
        .as_mut()
        .ok_or("Missing deferred references.")?;
    let mut values = Values::new(Default::default(), Default::default());
    for (k, v) in &d.known {
        let map = if k.contains('.') {
            &mut values.attrs
        } else {
            &mut values.refs
        };
        map.insert(k.clone(), v.clone());
    }
    for r in &record.resources {
        if let Some(c) = &r.custom
            && c.state == "COMPLETE"
        {
            values
                .refs
                .insert(r.logical_id.clone(), r.physical_id.clone());
            for (k, v) in &c.attributes {
                values.attrs.insert(
                    format!("{}.{k}", r.logical_id),
                    if mask && c.no_echo {
                        "*****".into()
                    } else {
                        v.clone()
                    },
                );
            }
        }
    }
    let initial = limit.min(d.left);
    values.budget.0 = initial;
    let result = values.resolve(&from_json(raw));
    d.left -= initial - values.budget.0;
    result
}
pub(super) fn finish(record: &mut Record) -> Result<()> {
    let Some(d) = &record.deferred else {
        return Ok(());
    };
    for (key, value) in d.outputs.clone() {
        let text = if let Some(s) = value.as_str() {
            s.into()
        } else {
            match resolve(record, &value, true, VALUES_BYTES) {
                Ok(Value::String(s)) => s,
                Ok(_) => return Err(format!("Output {key} must resolve to a string")),
                Err(_) => {
                    resolve(record, &value, false, VALUES_BYTES)
                        .map_err(|e| format!("Output {key}: {e}"))?;
                    "*****".into()
                }
            }
        };
        record.outputs.insert(key, text);
    }
    Ok(())
}
