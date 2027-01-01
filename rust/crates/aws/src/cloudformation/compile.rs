use super::store::{authorize, permissions};
use super::{
    Error, Result, escape, get, internal,
    machines::Machines,
    query::{self, Form},
    records::{self, Record, Resource},
    s3, yaml,
};
use crate::sdk::digest_text;
use rusqlite::{OptionalExtension, Transaction};
use serde_json::Value as Json;
use tenka_sim_core::policy::Snapshot;
use tenka_sim_core::{Host, clock};
use tenka_sim_rules::cfn::{Object, Value, Values, conditions, parameters, plan};

/// What a template can read only while a stack is being created.
type Live<'a, 'b> = (&'a Transaction<'b>, &'a Snapshot, Option<&'a dyn Machines>);

fn id(host: &dyn Host, region: &str, name: &str) -> Result<String> {
    let mut b = [0u8; 16];
    host.random(&mut b).map_err(|_| internal())?;
    b[6] = b[6] & 15 | 64;
    b[8] = b[8] & 63 | 128;
    let h = format!("{:032x}", u128::from_be_bytes(b));
    Ok(format!(
        "arn:aws:cloudformation:{region}:000000000000:stack/{name}/{}-{}-{}-{}-{}",
        &h[..8],
        &h[8..12],
        &h[12..16],
        &h[16..20],
        &h[20..]
    ))
}
pub(super) fn json(v: &Value) -> Json {
    match v {
        Value::Null => Json::Null,
        Value::Bool(x) => Json::Bool(*x),
        Value::String(x) | Value::Number(x) => Json::String(x.clone()),
        Value::Object(m) => Json::Object(m.iter().map(|(k, v)| (k.clone(), json(v))).collect()),
        Value::Array(a) => Json::Array(a.iter().map(json).collect()),
    }
}
fn resolve((tx, policy, machines): Live<'_, '_>, region: &str, keys: Form) -> Result<Form> {
    for k in keys.values() {
        if !parameters::ssm_key(k) {
            return Err(Error::validation(
                "SSM parameter requires an unversioned local name.",
            ));
        }
        authorize(
            policy,
            "ssm:GetParameters",
            &tenka_sim_rules::parameters::arn(region, k),
        )?;
    }
    let mut out = Form::new();
    for (logical, key) in keys {
        let (kind, value) = tx
            .query_row(
                "SELECT type,value FROM aws_ssm_parameters WHERE region=? AND name=?",
                [region, &key],
                |row| Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?)),
            )
            .optional()?
            // A parameter of this simulator always wins.
            .or_else(|| Some(("String".into(), machines?.image(&key)?)))
            .ok_or_else(|| Error::validation("A referenced local SSM parameter does not exist."))?;
        if kind != "String" || !parameters::ssm_string(&value) {
            return Err(Error::validation(
                "SSM value parameters require bounded local Standard String data.",
            ));
        }
        out.insert(logical, value);
    }
    Ok(out)
}

fn bind(values: &mut Values, fields: &Form) -> Result<()> {
    for (k, v) in fields {
        values.budget.text(k)?;
        values.budget.text(v)?;
        values.refs.insert(k.clone(), v.clone());
    }
    Ok(())
}

fn provision(
    live: Option<(&Transaction<'_>, &Snapshot)>,
    host: &dyn Host,
    record: &mut Record,
    template: &Object,
    values: &mut Values,
    capabilities: &str,
) -> Result<()> {
    use super::{iam, iam_compile};
    let capability = ["CAPABILITY_NAMED_IAM", "CAPABILITY_IAM"]
        .into_iter()
        .find(|cap| capabilities.split(' ').any(|v| v == *cap))
        .unwrap_or_default();
    let mut declared = Vec::new();
    let mut revisions = Default::default();
    let plan = plan::Plan::prepare(template, &values.refs)?;
    let empty = Object::new();
    for key in &plan.order {
        let entry = plan.resources[key].object().ok_or_else(internal)?;
        let kind = entry["Type"].text();
        #[cfg(all(feature = "python", not(target_family = "wasm")))]
        if tenka_sim_rules::cfn::declarations::custom(kind) {
            super::custom::admit(record, key, entry, plan.enabled[key], values)?;
            continue;
        }
        let props = values.resolve(&entry["Properties"])?;
        if !matches!(props, Value::Null | Value::Object(_)) {
            return Err(Error::validation("Resource Properties must be an object."));
        }
        let p = props.object().unwrap_or(&empty);
        let mut properties = json(&props);
        let mut native_iam = None;
        let mut waf_ref = None;
        let physical = match kind {
            super::instance::KIND => {
                super::instance::compile(record, key, &mut properties, &mut values.attrs)?
            }
            #[cfg(feature = "stack-rds")]
            k if super::rds::kind(k) => {
                super::rds::compile(record, key, k, &properties, &mut values.attrs)?
            }
            #[cfg(feature = "stack-ecr")]
            super::ecr::KIND => super::ecr::compile(record, key, &properties, &mut values.attrs)?,
            super::ecs::KIND => {
                let arn = super::ecs::compile(
                    live,
                    record,
                    &properties,
                    plan.enabled[key],
                    &mut revisions,
                )?;
                values
                    .attrs
                    .insert(format!("{key}.TaskDefinitionArn"), arn.clone());
                arn
            }
            super::vpc::KIND => super::vpc::compile(record, key, &properties, &mut values.attrs)?,
            k if super::vpc::member(k) => {
                super::vpc::compile_child(record, key, k, &properties, &mut values.attrs)?
            }
            super::origin::KIND => super::origin::compile(record, key, p, &mut values.attrs)?,
            k if super::elb::kind(k) => {
                super::elb::compile(record, key, k, &properties, &mut values.attrs)?
            }
            k if super::waf::kind(k) => {
                let (id, reference) =
                    super::waf::compile(host, record, key, k, &properties, &mut values.attrs)?;
                waf_ref = Some(reference);
                id
            }
            #[cfg(all(
                feature = "python",
                any(not(target_family = "wasm"), feature = "browser-stack")
            ))]
            k if super::api::kind(k) => {
                super::api::compile(record, key, k, &properties, &mut values.attrs)?
            }
            iam::ROLE | iam::PROFILE | iam::POLICY => {
                let (name, marker) =
                    iam_compile::resource(record, key, kind, capability, &properties)?;
                native_iam = marker;
                let (field, arn) = iam::attribute(kind, &name);
                values.attrs.insert(format!("{key}.{field}"), arn);
                name
            }
            "AWS::SSM::Parameter" => {
                let hash = digest_text(format!("{}\0{key}", record.id).as_bytes());
                let generated = format!("CFN-{key}-{}", &hash[..12]);
                let name = plan::parameter(p, &generated)?;
                values
                    .attrs
                    .insert(format!("{key}.Value"), p["Value"].text().into());
                name
            }
            #[cfg(all(
                feature = "python",
                any(not(target_family = "wasm"), feature = "browser-stack")
            ))]
            "AWS::Lambda::Function" => {
                let f = crate::lambda::source::compile(
                    host,
                    &record.region,
                    &record.name,
                    &record.id,
                    key,
                    &properties,
                )
                .map_err(|e| Error(e.0, e.1))?;
                values.attrs.insert(
                    format!("{key}.Arn"),
                    crate::lambda::store::arn(&record.region, &f.name),
                );
                f.name
            }
            "AWS::Logs::LogGroup" => {
                let name = super::logs::compile(record, key, &properties)?;
                let arn = super::logs::arn(&record.region, &name);
                values
                    .attrs
                    .insert(format!("{key}.Arn"), format!("{arn}:*"));
                name
            }
            "AWS::S3::Bucket" => {
                let name = s3::compile(host, &record.name, &record.id, key, p)?;
                values
                    .attrs
                    .insert(format!("{key}.Arn"), format!("arn:aws:s3:::{name}"));
                name
            }
            _ => {
                return Err(Error(
                    "NotImplemented",
                    format!("Unsupported resource type: {kind}"),
                ));
            }
        };
        let reference = if let Some(waf_ref) = waf_ref {
            waf_ref
        } else if kind == "AWS::ApiGateway::Stage" {
            properties["StageName"]
                .as_str()
                .ok_or_else(internal)?
                .to_owned()
        } else {
            physical.clone()
        };
        values.refs.insert(key.clone(), reference);
        let resource = Resource {
            logical_id: key.clone(),
            kind: kind.into(),
            physical_id: physical,
            properties,
            retain: entry
                .get("DeletionPolicy")
                .is_some_and(|v| v.text() == "Retain"),
            native_iam,
            ..Default::default()
        };
        if kind == iam::ROLE {
            declared.push(resource.clone());
        }
        if plan.enabled[key] {
            record.resources.push(resource);
        }
    }
    iam_compile::roles(record, declared, capability)?;
    #[cfg(feature = "stack-rds")]
    super::rds::check(record)?;
    #[cfg(all(feature = "python", not(target_family = "wasm")))]
    if record.deferred.is_some() {
        super::custom::outputs(
            record,
            &plan,
            template
                .get("Outputs")
                .and_then(Value::object)
                .unwrap_or(&empty),
            values,
        )?;
        record.status = "CREATE_IN_PROGRESS".into();
        return Ok(());
    }
    record.outputs = plan.outputs(
        template
            .get("Outputs")
            .and_then(Value::object)
            .unwrap_or(&empty),
        values,
    )?;
    Ok(())
}

/// The two database-backed lookups (SSM parameters and ECS revisions) are
/// available together only when compiling inside a live CreateStack transaction.
pub(super) fn template(
    live: Option<Live<'_, '_>>,
    host: &dyn Host,
    record: &mut Record,
    capabilities: &str,
) -> Result<()> {
    let region = record.region.as_str();
    let name = record.name.as_str();
    let t = yaml::parse(&record.template)?;
    super::check_template(&t)?;
    let id = id(host, region, name)?;
    let stamp = clock::timestamp(host).map_err(|_| internal())?;
    let refs = [
        ("AWS::Region", region),
        ("AWS::AccountId", "000000000000"),
        ("AWS::StackName", name),
        ("AWS::StackId", &id),
        ("AWS::Partition", "aws"),
        ("AWS::URLSuffix", "amazonaws.com"),
    ]
    .into_iter()
    .map(|(k, v)| (k.into(), v.into()))
    .collect();
    let mut values = Values::new(refs, Default::default());
    let empty = Object::new();
    let defs = t
        .get("Parameters")
        .and_then(Value::object)
        .unwrap_or(&empty);
    let params = parameters::check::<super::pattern::Regex>(defs, &record.parameters, true)?;
    conditions::check_rules(
        t.get("Rules").and_then(Value::object).unwrap_or(&empty),
        defs,
        &params,
        true,
    )?;
    bind(&mut values, &params)?;
    let keys = parameters::ssm_requests(defs, &params);
    let resolved = if let Some(live) = live {
        if !keys.is_empty() {
            authorize(live.1, "cloudformation:CreateStack", &id)?;
        }
        resolve(live, region, keys)?
    } else {
        super::instance::offline::resolve(&keys)?
    };
    bind(&mut values, &resolved)?;
    record.id = id;
    record.created = format!("{}Z", &stamp[..19]);
    record.parameters = params;
    record.resolved_parameters = resolved;
    let live = live.map(|(tx, policy, _)| (tx, policy));
    provision(live, host, record, &t, &mut values, capabilities)
}

pub(super) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    machines: Option<&dyn Machines>,
    policy: &Snapshot,
    region: &str,
    form: &Form,
) -> Result<String> {
    let input = query::creation(form)?;
    let name = get(form, "StackName");
    let body = get(form, "TemplateBody");
    let mut request = serde_json::json!([body, input.parameters, input.tags, input.capabilities]);
    if let Some(link) = form.get("TemplateURL") {
        request
            .as_array_mut()
            .unwrap()
            .push(Json::String(link.clone()));
    }
    let encoded = crate::shared::wire::encode(&request);
    let digest = digest_text(encoded.as_bytes());
    let token = get(form, "ClientRequestToken");
    let reply = |id: &str| format!("<StackId>{}</StackId>", escape(id));
    if !token.is_empty()
        && let Ok(stacks) = records::load(tx, region, name)
        && let [existing] = stacks.as_slice()
        && existing.client_token == token
    {
        authorize(policy, "cloudformation:CreateStack", &existing.id)?;
        if existing.request_hash != digest {
            return Err(Error::validation(
                "ClientRequestToken was reused with a different request.",
            ));
        }
        return Ok(reply(&existing.id));
    }
    if form.contains_key("TemplateURL") {
        return Err(Error::validation(
            "TemplateURL must be the TemplateUrl of an unexpired template of the local Serverless Application Repository. Send any other template as an inline TemplateBody.",
        ));
    }
    let mut record = Record {
        name: name.into(),
        region: region.into(),
        template: body.into(),
        client_token: token.into(),
        request_hash: digest,
        tags: input.tags,
        parameters: input.parameters,
        ..Default::default()
    };
    template(
        Some((tx, policy, machines)),
        host,
        &mut record,
        &input.capabilities,
    )?;
    authorize(policy, "cloudformation:CreateStack", &record.id)?;
    super::machines::admit(machines, &mut record)?;
    crate::roles::cfn::admit(tx, &mut record)?;
    permissions(policy, &record, false)?;
    super::store::insert(tx, host, &mut record)?;
    Ok(reply(&record.id))
}
