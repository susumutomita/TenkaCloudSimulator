//! The responses of the methods that a REST API of the stack already has.
use super::{
    api_method::{INTEGRATION_RESPONSES, OWN_RESPONSES},
    error::{Result, refuse},
    gateway_stages::KeptStages,
    reads::references,
    render::Helper,
    template::{Template, join_errors},
    types::*,
    value::{
        Fields, NO_VALUE, conditional, each_item, is, is_computed, is_null, object, reference,
        words,
    },
    values::Values,
};
use tenka_sim_rules::cfn::{Object, Value};

/// What the helper of an API changes in a method, outside the integration and inside it.
fn response_properties(properties: &Value) -> Object {
    let lists = [
        (OWN_RESPONSES, properties),
        (INTEGRATION_RESPONSES, properties.at("Integration")),
    ];
    let lists = lists.map(|(name, place)| (name.to_owned(), place.at(name).clone()));
    lists
        .into_iter()
        .filter(|(_, list)| !is_null(list))
        .collect()
}

pub(super) fn referred(value: &Value) -> &str {
    value.at("Ref").text()
}

/// The logical ID of the REST API that a resource names with a reference.
pub(super) fn parent_api(properties: &Value) -> &str {
    referred(properties.at("RestApiId"))
}

pub(super) fn belongs_to_api(resource: &Value, kind: &str, api: &str) -> bool {
    is(resource.at("Type"), kind) && parent_api(resource.at("Properties")) == api
}

/// A change that the emulator refuses: another list of the responses of a method that
/// has some, or an integration that loses a response.
fn refuses_responses(kept: &Object, wanted: &Object) -> bool {
    let codes = |list| {
        let mut codes = Vec::new();
        each_item(list, &mut |item| codes.push(item.at("StatusCode")));
        codes
    };
    let (own, integration) = (kept.at(OWN_RESPONSES), kept.at(INTEGRATION_RESPONSES));
    if !codes(own).is_empty() && own != wanted.at(OWN_RESPONSES) {
        return true;
    }
    let left = codes(wanted.at(INTEGRATION_RESPONSES));
    codes(integration).iter().any(|code| !left.contains(code))
}

/// Only these settings can wait for the helper, which patches them on the same method
/// with UpdateIntegration.
fn is_changed_mapping(present: &Value, wanted: &Value) -> bool {
    if ["ResourceId", "HttpMethod"]
        .iter()
        .any(|name| present.at(name) != wanted.at(name))
    {
        return false;
    }
    let mut before = present.at("Integration").fields().clone();
    let mut after = wanted.at("Integration").fields().clone();
    if is_null(before.at("Type")) || is_null(after.at("Type")) {
        return false;
    }
    before.remove(INTEGRATION_RESPONSES);
    after.remove(INTEGRATION_RESPONSES);
    if before == after {
        return false;
    }
    for name in ["RequestTemplates", "PassthroughBehavior"] {
        before.remove(name);
        after.remove(name);
    }
    before == after
}

/// The properties of the helper that an API of the stack has.
pub(super) fn helper_of<'a>(was: &'a Values, api: &str) -> Option<&'a Value> {
    let helper = was.resource(&format!("{api}{METHOD_RESPONSES_SUFFIX}"));
    let helps =
        is(helper.at("Type"), METHOD_RESPONSES_TYPE) && is(was.resource(api).at("Type"), REST_API);
    Some(helper.at("Properties")).filter(|properties| helps && properties.object().is_some())
}

impl Values {
    /// A method, stage or deployment only if its condition allows CloudFormation to
    /// create it.
    pub(super) fn gateway_resource(&self, id: &str) -> Result<Option<&Value>> {
        let resource = self.resource(id);
        if let Value::String(name) = resource.at("Condition") {
            match self.condition(name) {
                None => return refuse(format!("cannot resolve condition {name} for {id}")),
                Some(false) => return Ok(None),
                Some(true) => {}
            }
        }
        Ok(Some(resource).filter(|resource| resource.object().is_some()))
    }
}

impl Template {
    /// Returns the REST APIs whose helper changes the responses of methods, for the
    /// update that leads from the template of `was` to this one, the one of `now`.
    /// `render` leaves such a method the responses that it has for the emulator, and the
    /// helper gets the new ones. The helper stays until the API ends.
    pub fn keep_responses(&mut self, now: &Values, was: &Values) -> Result<Vec<String>> {
        let apis = self.selected(&[REST_API]).into_iter().map(|(id, _)| id);
        let mut changed: Vec<_> = apis.filter(|id| helper_of(was, id).is_some()).collect();
        let mut results = vec![Ok(())];
        for (id, _) in self.selected(&[METHOD]) {
            match self.hold_method(&id, now, was) {
                Ok(None) => {}
                Ok(Some(api)) if changed.contains(&api) => {}
                Ok(Some(api)) => changed.push(api),
                Err(error) => {
                    results.push(Err(error.within(id)));
                    break;
                }
            }
        }
        for api in &changed {
            results.push(self.free(&format!("{api}{METHOD_RESPONSES_SUFFIX}")));
            let (stages, result) = self.keep_stages(api, now, was);
            self.gateways.insert(api.clone(), stages);
            results.push(result);
        }
        join_errors(results)?;
        Ok(changed)
    }

    /// Remembers what a method keeps, and returns its API if the helper is needed.
    fn hold_method(&mut self, id: &str, now: &Values, was: &Values) -> Result<Option<String>> {
        let before = was.resource(id);
        let properties = self.resource(id).at("Properties");
        let api = parent_api(properties).to_owned();
        if !belongs_to_api(before, METHOD, &api) || self.kind(&api) != REST_API {
            return Ok(None); // The emulator creates it, or nobody can tell whose API it is.
        }
        let present = was.fixed(before.at("Properties"));
        let wanted = now.fixed(properties);
        let kept = response_properties(&present);
        let methods = helper_of(was, &api).map(|helper| helper.at("Methods"));
        let managed = methods.is_some_and(|methods| !is_null(methods.at(id)));
        if !managed && !refuses_responses(&kept, &response_properties(&wanted)) {
            return Ok(None);
        }
        // Only an in-place update needs the method's original responses. A condition can
        // create or remove the method under the same ID.
        for values in [now, was] {
            if values.gateway_resource(id)?.is_none() {
                return Ok(None);
            }
        }
        if is_computed(present.at("Integration")) || is_computed(wanted.at("Integration")) {
            return refuse(
                "tenka cannot determine Integration for a method whose responses it manages",
            );
        }
        let kept = Value::Object(kept);
        self.check_kept(was, &kept, &format!("first responses of {id}"))?;
        // Select only the outer branch. Leave references inside it for CloudFormation.
        let mut integration = properties.at("Integration");
        while let Some(branch) = now.branch(integration) {
            integration = branch;
        }
        let integration = integration.clone();
        if let Some(properties) = self.properties_mut(id) {
            if referred(&integration) == NO_VALUE {
                properties.remove("Integration");
            } else if properties.contains_key("Integration") {
                properties.insert("Integration".into(), integration);
            }
        }
        let mut own = Object::from([("Before".to_owned(), kept)]);
        // PutIntegration resets all integration responses, even on rollback before this
        // helper runs. Keep the native mapping unchanged and patch it with the responses
        // when the rest of the integration stays.
        if managed && is_changed_mapping(&present, &wanted) {
            let native = present.at("Integration");
            self.check_kept(was, native, &format!("integration of {id}"))?;
            own.insert("Integration".into(), native.clone());
        }
        self.kept.insert(id.into(), own);
        Ok(Some(api))
    }

    /// Checks the references that are left after evaluating the values of the stack.
    pub(super) fn check_kept(&self, was: &Values, value: &Value, what: &str) -> Result {
        for name in references(value) {
            for (section, kind) in [("Resources", "resource"), ("Parameters", "parameter")] {
                if !is_null(was.document.at(section).at(&name))
                    && is_null(self.document.at(section).at(&name))
                {
                    return refuse(format!(
                        "the emulator still reads the {kind} {name} for the {what}. Keep {name} in the template"
                    ));
                }
            }
        }
        match self.unknown_condition(value) {
            Some(name) => refuse(format!("cannot resolve condition {name} for the {what}")),
            None => Ok(()),
        }
    }

    fn unknown_condition<'a>(&self, value: &'a Value) -> Option<&'a str> {
        if let Some([name, ..]) = conditional(value)
            && is_null(self.document.at("Conditions").at(name.text()))
        {
            return Some(name.text());
        }
        match value {
            Value::Array(items) => items.iter().find_map(|item| self.unknown_condition(item)),
            Value::Object(members) => {
                let mut members = members.values();
                members.find_map(|item| self.unknown_condition(item))
            }
            _ => None,
        }
    }

    /// Moves the responses of the methods of an API to its helper, which works after
    /// everything that CloudFormation changes in the API.
    pub(super) fn move_responses(&mut self, api: &str, topic: (&str, Value)) -> Helper {
        let gateway = self.gateways.get(api).cloned().unwrap_or_default();
        let (mut methods, mut stages, mut deployments) =
            (Object::new(), Object::new(), Object::new());
        let mut after = Vec::new();
        for (id, kind) in self.selected(&[METHOD, GATEWAY_DEPLOYMENT, GATEWAY_STAGE]) {
            if parent_api(self.resource(&id).at("Properties")) != api {
                continue;
            }
            after.push(words(&*id));
            let (place, own) = match kind {
                METHOD => (&mut methods, self.move_method(&id)),
                GATEWAY_DEPLOYMENT => (&mut deployments, gateway.snapshots.get(&id).cloned()),
                _ => (&mut stages, self.pin_stage(&id, &gateway)),
            };
            let Some(mut own) = own else {
                continue;
            };
            let condition = self.resource(&id).at("Condition");
            if !is_null(condition) {
                let branches = vec![condition.clone(), own, reference(NO_VALUE)];
                own = object([("Fn::If", Value::Array(branches))]);
            }
            place.insert(id, own);
        }
        for (id, deployment) in gateway.deployments {
            self.insert(id, deployment);
        }
        let properties = [
            topic,
            ("RestApiId", reference(api)),
            ("Methods", Value::Object(methods)),
            ("Stages", Value::Object(stages)),
            ("Deployments", Value::Object(deployments)),
            ("Generation", words(gateway.generation)),
        ];
        let mut helper = Helper::new((METHOD_RESPONSES_TYPE, METHOD_RESPONSES_SUFFIX), properties);
        helper.after = Some(after);
        helper
    }

    fn pin_stage(&mut self, id: &str, gateway: &KeptStages) -> Option<Value> {
        let own = gateway.stages.get(id)?;
        let first = own.at("First").clone();
        self.properties_mut(id)?
            .insert("DeploymentId".into(), first);
        Some(own.clone())
    }

    /// Gives a method the responses that it has for the emulator, and returns what the
    /// helper gets for it.
    fn move_method(&mut self, id: &str) -> Option<Value> {
        let kept = self.kept.get(id)?.clone();
        let before = kept.at("Before").fields();
        let wanted = response_properties(self.resource(id).at("Properties"));
        let properties = self.properties_mut(id)?;
        let mut own = Object::new();
        for name in ["ResourceId", "HttpMethod"] {
            own.insert(name.into(), properties.at(name).clone());
        }
        own.insert("Wanted".into(), Value::Object(wanted));
        // The rollback of the first change takes the method out of the helper. It then
        // gets these responses again.
        own.insert("Before".into(), Value::Object(before.clone()));
        properties.remove(OWN_RESPONSES);
        if let Some(list) = before.get(OWN_RESPONSES) {
            properties.insert(OWN_RESPONSES.into(), list.clone());
        }
        if let Some(Value::Object(integration)) = properties.get_mut("Integration") {
            integration.remove(INTEGRATION_RESPONSES);
            // A change of the integration takes its responses back to the first ones, so
            // it must also update the helper.
            own.insert("Integration".into(), Value::Object(integration.clone()));
            if let Value::Object(native) = kept.at("Integration") {
                integration.clone_from(native);
            } else if let Some(list) = before.get(INTEGRATION_RESPONSES) {
                integration.insert(INTEGRATION_RESPONSES.into(), list.clone());
            }
        }
        Some(Value::Object(own))
    }
}
