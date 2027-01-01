use super::*;

/// Resolve a top-level idempotency token, then locate tags either at the
/// top level or on the structure expanded by From.
fn bindings<'a>(q: &'a Candidate<'_>) -> (&'a str, &'a str, &'a str) {
    let model = q.service.model();
    let input = model.operations[q.name]
        .input
        .as_deref()
        .unwrap_or_default();
    let shape = model.shapes.get(input);
    let token = shape
        .and_then(|s| s.members.iter().find(|(_, v)| v.idempotency_token))
        .map_or("", |(k, _)| k.as_str());
    let mut owner = input;
    let mut key = tags::tag_member(model, owner);
    let from = text(q.spec, "From");
    if key.is_empty()
        && !from.is_empty()
        && let Some(member) = shape.and_then(|s| s.members.get(from))
    {
        owner = &member.shape;
        key = tags::tag_member(model, owner);
    }
    let tag_shape = model
        .shapes
        .get(owner)
        .and_then(|s| s.members.get(key))
        .map_or("", |m| m.shape.as_str());
    (token, key, tag_shape)
}

fn defaults(
    env: &mut crate::generate::Environment<'_>,
    res: &Value,
    row: &mut Row,
    parent: Option<&Row>,
    ecs_revision: i32,
) -> Result<()> {
    // Track which keys came from the request separately from generated identity.
    let supplied = row
        .document
        .keys()
        .cloned()
        .collect::<std::collections::BTreeSet<_>>();
    if ecs_revision > 0 {
        row.document
            .insert("revision".into(), Raw::Number(ecs_revision.to_string()));
    }
    for (field, value) in [("ARNMember", &row.arn), ("IDMember", &row.id)] {
        let key = text(res, field);
        if !key.is_empty() {
            row.document
                .insert(key.to_owned(), Raw::String(value.clone()));
        }
    }
    if let Some(generators) = res["Generate"].as_object() {
        let mut keys = generators.keys().collect::<Vec<_>>();
        keys.sort_unstable();
        for key in keys {
            let generator = &generators[key];
            let name = generator.as_str().unwrap_or_default();
            if (row.document.contains_key(key) && !name.starts_with('$'))
                || (supplied.contains(key) && name == "$name")
            {
                continue;
            }
            if let Some(value) = env.generated(generator, row, parent).map_err(generation)? {
                row.document.insert(key.clone(), value);
            }
        }
    }
    Ok(())
}

/// As in prepareCreate, this does not authorize the new ARN or insert the
/// candidate. The caller performs those steps and any operation hooks.
pub fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    res: &Value,
    ecs_revision: i32,
) -> Result<(Row, Option<Row>)> {
    let parent = q.parent_row(res)?;
    let candidate = Candidate {
        service: q.call.service,
        name: q.call.name,
        spec: q.call.spec,
        region: &q.call.region,
        input: q.input,
    };
    let row = candidate.build(q.env, res, parent.as_ref(), ecs_revision)?;
    Ok((row, parent))
}

/// Pure creation after parent resolution, shared by native API and stack declarations.
/// No database access or IAM side effects occur when validating a stack.
pub(crate) struct Candidate<'a> {
    pub service: &'a crate::Service,
    pub name: &'a str,
    pub region: &'a str,
    pub spec: &'a Value,
    pub input: &'a Fields,
}
impl Candidate<'_> {
    pub(crate) fn build(
        &self,
        env: &mut crate::generate::Environment<'_>,
        res: &Value,
        parent: Option<&Row>,
        ecs_revision: i32,
    ) -> Result<Row> {
        let spec = self.spec;
        let (token, tags_member, tags_shape) = bindings(self);
        let mut document = Fields::new();
        let mut input = members::flatten(spec, self.input);
        if self.service.definition().model == "kafka" && self.name == "CreateCluster" {
            crate::table::msk::project(&mut input)?;
        }
        for (key, value) in &input {
            let put_lookup = spec["Kind"] == "put" && spec["Lookup"] == key.as_str();
            if key == tags_member
                || key == token
                || (!put_lookup && members::passive(self.service, spec, key))
            {
                continue;
            }
            let target = members::member(res, key);
            if !members::storable(self.service, res, target) {
                return Err(Failure::from(members::unsupported(spec, key)).into());
            }
            document.insert(target.to_owned(), value.clone());
        }
        let mut name = match document.get(text(res, "NameMember")) {
            Some(Raw::String(s)) => s.clone(),
            _ => String::new(),
        };
        let tags = if let Some(value) = input.get(tags_member).filter(|_| !tags_member.is_empty()) {
            tags::tags_from(self.service.model(), tags_shape, value)
        } else {
            BTreeMap::new()
        };
        let mut id = Generator::parse(text(res, "ID"))
            .and_then(|g| g.issue(&name, env.entropy))
            .map_err(generation)?;
        if !res["IDPrefix"].is_null() {
            return Err(unavailable_site(self.service, self.name));
        }
        if res["Singleton"] == true {
            id = "default".into();
            name = "default".into();
        }
        if name.is_empty() {
            name = id.clone();
        }
        if id.is_empty() {
            return Err(Failure::from(Fault::invalid(
                "A name is required to identify this resource.",
            ))
            .into());
        }
        tags::check_limit(self.service, &tags).map_err(Failure::from)?;
        let mut row = Row {
            service: self.service.definition().model.clone(),
            region: self.region.to_owned(),
            kind: text(res, "Kind").to_owned(),
            parent: parent.map(|r| r.id.clone()).unwrap_or_default(),
            id,
            name,
            tags,
            document,
            ..Row::default()
        };
        if ecs_revision > 0 {
            row.id = format!("{}:{ecs_revision}", row.name);
        }
        row.arn = env.arn(text(res, "ARN"), &row, parent, self.input);
        if ecs_revision > 0 {
            row.id.clone_from(&row.arn);
        }
        defaults(env, res, &mut row, parent, ecs_revision)?;
        assignments(spec, env, &mut row, parent)?;
        members::rotate_token(res, &mut row.document, env.entropy).map_err(generation)?;
        if let Some(crate::attach::Hook::Document(init)) =
            self.service.attached(res, "InitDocument")
        {
            init(&mut row.document);
        } else if row.service == "kafka" && crate::table::msk::resource_hook(res, "InitDocument") {
            crate::table::msk::initialize(&mut row.document);
        } else if !res["InitDocument"].is_null() {
            return Err(unavailable_site(self.service, self.name));
        }
        Ok(row)
    }
}
