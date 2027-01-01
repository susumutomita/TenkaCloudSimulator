//! Which deployment each stage of a REST API with a helper has for the emulator.
use super::{
    error::{Result, refuse},
    method_responses::{belongs_to_api, helper_of, parent_api, referred},
    template::Template,
    types::{GATEWAY_DEPLOYMENT, GATEWAY_STAGE},
    value::{
        Fields, FieldsMut, NO_VALUE, attribute_of, is_computed, is_null, object, reference, words,
    },
    values::Values,
};
use sha2::{Digest, Sha256};
use std::collections::BTreeSet;
use tenka_sim_rules::cfn::{Object, Value};

/// What the emulator still sees of the stages of an API with a helper.
#[derive(Clone, Default)]
pub(super) struct KeptStages {
    /// What the helper gets for each of them, by logical ID.
    pub stages: Object,
    /// The resources that only the emulator still needs.
    pub deployments: Object,
    /// The deployments in the caller's template.
    pub snapshots: Object,
    /// The last generation issued, even if its deployments are gone.
    pub generation: String,
}

impl Values {
    /// The logical ID of the deployment that a stage names, or "" for a stage without.
    fn stage_deployment(&self, api: &str, properties: &Value) -> Result<String> {
        let target = self.fixed(properties.at("DeploymentId"));
        if is_null(&target) || referred(&target) == NO_VALUE {
            return Ok(String::new());
        }
        let id = match attribute_of(&target) {
            (id, "DeploymentId") => id,
            _ => referred(&target),
        };
        let deployment = self.gateway_resource(id)?;
        if deployment.is_none_or(|found| !belongs_to_api(found, GATEWAY_DEPLOYMENT, api)) {
            return refuse(
                "tenka cannot resolve DeploymentId to a deployment of this REST API. Use Ref or Fn::GetAtt with DeploymentId",
            );
        }
        Ok(id.to_owned())
    }
}

/// The update of one API.
struct Update<'a> {
    template: &'a Template,
    api: &'a str,
    now: &'a Values,
    was: &'a Values,
    /// The deployments that the helper of the stack knows.
    previous: Option<&'a Object>,
    /// The deployments of an earlier helper, which described copies only on stages. Keep
    /// serving those copies when an existing stack receives its first update with this
    /// format.
    legacy: BTreeSet<String>,
    /// The generation of a deployment that this update adds.
    next: String,
}

impl Template {
    /// Pins each stage to its first deployment for CloudFormation. The helper runs last:
    /// making a deployment depend on it lets the emulator delete the old deployment and
    /// its stage before it finishes the update.
    pub(super) fn keep_stages(
        &self,
        api: &str,
        now: &Values,
        was: &Values,
    ) -> (KeptStages, Result) {
        let helped = helper_of(was, api).unwrap_or(&Value::Null);
        let last = helped.at("Generation").text();
        let previous = helped.at("Deployments").object();
        let mut legacy = BTreeSet::new();
        if previous.is_none() {
            let stages = was.fixed(helped.at("Stages"));
            let names = stages.fields().values();
            legacy.extend(names.map(|stage| referred(stage.at("Deployment")).to_owned()));
        }
        // Advance only when adding a deployment. Hashing the set of current deployments
        // alone would repeat a key after removing and adding one twice.
        let digest = Sha256::digest(last);
        let update = Update {
            template: self,
            api,
            now,
            was,
            previous,
            legacy,
            next: digest[..12]
                .iter()
                .map(|byte| format!("{byte:02x}"))
                .collect(),
        };
        let mut kept = KeptStages {
            generation: last.into(),
            ..KeptStages::default()
        };
        let result = self.each(
            &[GATEWAY_DEPLOYMENT, GATEWAY_STAGE],
            |id, kind, resource| {
                let properties = resource.at("Properties");
                if parent_api(properties) != api || now.gateway_resource(id)?.is_none() {
                    return Ok(());
                }
                let before = was.gateway_resource(id)?;
                let before = before.filter(|before| belongs_to_api(before, kind, api));
                if kind == GATEWAY_DEPLOYMENT {
                    update.snapshot(id, properties, before.is_some(), &mut kept)
                } else {
                    update.pin(id, properties, before, &mut kept)
                }
            },
        );
        (kept, result)
    }
}

impl Update<'_> {
    fn snapshot(
        &self,
        id: &str,
        properties: &Value,
        existed: bool,
        kept: &mut KeptStages,
    ) -> Result {
        if !is_null(properties.at("StageName")) {
            return refuse(
                "tenka cannot change the responses of methods for a stage that a deployment creates. Give the stage a resource of its own",
            );
        }
        // Count only deployments in the caller's template. A pinned deployment can
        // disappear and return with the same physical ID many times.
        let mut entry = Object::from([("Id".to_owned(), reference(id))]);
        let prior = self
            .previous
            .map(|previous| self.was.fixed(previous.at(id)));
        let returns = prior.as_ref().is_some_and(|prior| is_null(prior.at("Id")));
        let snapshot = prior.as_ref().map(|prior| prior.at("Snapshot"));
        if !existed || returns {
            kept.generation.clone_from(&self.next);
            entry.insert("Snapshot".into(), words(&*self.next));
        } else if let Some(snapshot) = snapshot.filter(|snapshot| !is_null(snapshot)) {
            entry.insert("Snapshot".into(), snapshot.clone());
        } else if self.legacy.contains(id) {
            entry.insert("Snapshot".into(), words("legacy"));
        }
        kept.snapshots.insert(id.into(), Value::Object(entry));
        Ok(())
    }

    fn pin(
        &self,
        id: &str,
        properties: &Value,
        before: Option<&Value>,
        kept: &mut KeptStages,
    ) -> Result {
        let (template, api) = (self.template, self.api);
        let canary = self.now.fixed(properties.at("CanarySetting"));
        if !is_null(canary.at("DeploymentId"))
            || is_computed(&canary) && referred(&canary) != NO_VALUE
        {
            return refuse(
                "tenka cannot change method responses for a stage with a CanarySetting deployment",
            );
        }
        let next = self.now.stage_deployment(api, properties)?;
        if next.is_empty() {
            return Ok(());
        }
        let mut first = next.clone();
        if let Some(before) = before {
            let name = self.was.stage_deployment(api, before.at("Properties"))?;
            if !name.is_empty() {
                first = name;
            }
        }
        let mut own = object([("StageName", reference(id)), ("First", reference(&first))]);
        if first == next {
            kept.stages.insert(id.into(), own);
            return Ok(());
        }
        if let Some(own) = own.fields_mut() {
            own.insert("Deployment".into(), reference(&next));
        }
        kept.stages.insert(id.into(), own);
        // A condition can remove the first deployment without freeing its name.
        let declared = template.resource(&first);
        if !is_null(template.document.at("Parameters").at(&first))
            || declared.object().is_some() && !belongs_to_api(declared, GATEWAY_DEPLOYMENT, api)
        {
            return refuse(format!(
                "the emulator still needs logical ID {first} for the first deployment of {id}"
            ));
        }
        if self.now.gateway_resource(&first)?.is_some() {
            return Ok(());
        }
        let mut deployment = self.was.fixed(self.was.resource(&first));
        if let Some(members) = deployment.fields_mut() {
            members.remove("DependsOn");
            members.remove("Condition"); // The stage of the stack had it, so it held.
        }
        template.check_kept(self.was, &deployment, &format!("first deployment {first}"))?;
        kept.deployments.insert(first, deployment);
        Ok(())
    }
}
