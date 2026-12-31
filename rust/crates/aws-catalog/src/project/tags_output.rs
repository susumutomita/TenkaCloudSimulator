use super::*;

impl Projection<'_, '_> {
    /// Caller has resolved and authorized the row before checking extra input.
    pub fn list_tags(&mut self, row: &Row, input: &Fields) -> Result<Fields, Failure> {
        let call = self.call;
        if call.service.definition().model == "redshift" && call.name == "DescribeTags" {
            return redshift(row, input);
        }
        let lookup = call.spec["Lookup"].as_str().unwrap_or_default();
        if let Some(name) = input.keys().find(|name| name.as_str() != lookup) {
            return Err(Fault {
                kind: "unsupported".into(),
                message: format!(
                    "Member {name} of {} is not supported by the simulator.",
                    call.name
                ),
            }
            .into());
        }
        let model = call.service.model();
        let mut out = Fields::new();
        if let Some(shape) = official(call).and_then(|s| model.shapes.get(s)) {
            for (name, m) in &shape.members {
                if tags::is_tag_shape(model, &m.shape)
                    && let Some(value) = project(
                        model,
                        &m.shape,
                        &tags::render_tags(model, &m.shape, &row.tags),
                        0,
                    )
                {
                    out.insert(name.clone(), value);
                }
            }
        }
        Ok(out)
    }
}

fn redshift(row: &Row, input: &Fields) -> Result<Fields, Failure> {
    let kind = match row.kind.as_str() {
        "cluster" => "cluster",
        "clusterParameterGroup" => "parametergroup",
        "clusterSubnetGroup" => "subnetgroup",
        _ => {
            return Err(Fault {
                kind: "notfound".into(),
                message: format!("The resource {} does not support DescribeTags.", row.arn),
            }
            .into());
        }
    };
    let accepts = |name: &str, value: &str| !matches!(input.get(name),Some(Raw::Array(items)) if !items.is_empty() && !items.iter().any(|v|matches!(v,Raw::String(s) if s==value)));
    let mut entries = Vec::new();
    for (key, value) in &row.tags {
        if accepts("TagKeys", key) && accepts("TagValues", value) {
            let tag = Fields::from([
                ("Key".into(), Raw::String(key.clone())),
                ("Value".into(), Raw::String(value.clone())),
            ]);
            entries.push(Raw::Object(Fields::from([
                ("ResourceName".into(), Raw::String(row.arn.clone())),
                ("ResourceType".into(), Raw::String(kind.into())),
                ("Tag".into(), Raw::Object(tag)),
            ])));
        }
    }
    Ok(Fields::from([(
        "TaggedResources".into(),
        Raw::Array(entries),
    )]))
}
