//! Writes the template that the emulator gets.
use super::{
    error::{Result, refuse},
    seal::{SEAL_PROPERTY, encode, request_seal, seal},
    template::{MAX_SOURCE, METADATA_KEY, Replacements, Template, arn_property, replace},
    types::*,
    value::{Fields, FieldsMut, is_null, object, reference, words},
    web_acl::{WAF_ID, settings},
};
use base64::{Engine, engine::general_purpose::STANDARD};
use std::sync::Arc;
use tenka_sim_rules::{
    aws::deflate::{self, Level},
    cfn::{Object, Value},
};

/// A resource that does a part of the work of another one.
pub(super) struct Helper {
    pub suffix: &'static str,
    pub kind: &'static str,
    pub properties: Value,
    /// The resources that come first.
    pub after: Option<Vec<Value>>,
}

impl Helper {
    pub fn new<const N: usize>(
        (kind, suffix): (&'static str, &'static str),
        properties: [(&str, Value); N],
    ) -> Self {
        Self {
            suffix,
            kind,
            properties: object(properties),
            after: None,
        }
    }
}

impl Template {
    /// Writes the template for the emulator. `custom` are the resources that `custom`,
    /// `keep_web_acls`, `keep_indexes` and `keep_responses` returned. `key` seals the
    /// result, so that `original` can trust its metadata.
    pub fn render(
        &mut self,
        selected: &[&str],
        replacements: &Replacements,
        custom: &[String],
        topic: &str,
        stack: &str,
        key: &str,
    ) -> Result<Vec<u8>> {
        self.place_arns(selected, replacements);
        let mut deploying = Vec::new();
        for id in custom {
            if self.takes_over(id, topic, stack, key, &mut deploying) {
                continue;
            }
            let Some(mut helper) = self.help(id, topic) else {
                continue;
            };
            let logical = format!("{id}{}", helper.suffix);
            if let Some(properties) = helper.properties.fields_mut() {
                let seal = request_seal(key, stack, helper.kind, &logical);
                properties.insert(SEAL_PROPERTY.into(), words(seal));
            }
            let mut added = Object::from([
                ("Type".to_owned(), words(helper.kind)),
                ("Properties".to_owned(), helper.properties),
            ]);
            if let Some(after) = helper.after {
                added.insert("DependsOn".into(), Value::Array(after));
            }
            let condition = self.resource(id).at("Condition");
            if !is_null(condition) {
                added.insert("Condition".into(), condition.clone());
            }
            self.insert(logical, Value::Object(added));
        }
        deploying.sort_unstable();
        deploying.dedup();
        self.lighten(&deploying);
        self.seal(key)
    }

    fn place_arns(&mut self, selected: &[&str], replacements: &Replacements) {
        let region = self.region.clone();
        for (id, kind) in self.selected(selected) {
            let Some((property, _)) = arn_property(kind) else {
                continue;
            };
            let properties = self.properties_mut(&id);
            if let Some(value) = properties.and_then(|members| members.at_mut(property)) {
                replace(value, &region, &mut |arn| replacements.get(arn).cloned());
            }
        }
    }

    /// Turns a resource into a custom resource with the same properties, if Tenka does
    /// all of its work.
    fn takes_over(
        &mut self,
        id: &str,
        topic: &str,
        stack: &str,
        key: &str,
        deploying: &mut Vec<String>,
    ) -> bool {
        let kind = match self.kind(id) {
            METHOD => METHOD_TYPE,
            URL => FUNCTION_URL_TYPE,
            LOGGING => WEB_ACL_LOGGING_TYPE,
            PIPELINE => PIPELINE_TYPE,
            RULE => NOTIFICATION_RULE_TYPE,
            DEPLOYMENT_TYPE => DEPLOYMENT_TYPE,
            _ => return false,
        };
        let properties = self.resource(id).at("Properties").fields();
        let function = self.deployment_function(properties).to_owned();
        if let Some(resource) = self.resource_mut(id).and_then(FieldsMut::fields_mut) {
            resource.insert("Type".into(), words(kind));
        }
        let Some(properties) = self.properties_mut(id) else {
            return true;
        };
        properties.insert("ServiceToken".into(), words(topic));
        let seal = request_seal(key, stack, kind, id);
        properties.insert(SEAL_PROPERTY.into(), words(seal));
        if kind == DEPLOYMENT_TYPE {
            // The function keeps its role, which limits what Tenka may do. The reference
            // also keeps both until the deployment is deleted.
            let named = [
                ("LogicalId", words(&*function)),
                ("Name", reference(&function)),
            ];
            properties.insert("TenkaFunction".into(), object(named));
            deploying.push(function);
        }
        true
    }

    fn take(&mut self, id: &str, property: &str) -> Value {
        let properties = self.properties_mut(id);
        let taken = properties.and_then(|members| members.remove(property));
        taken.unwrap_or(Value::Null)
    }

    /// Moves what the emulator cannot do for a resource to a helper.
    fn help(&mut self, id: &str, topic: &str) -> Option<Helper> {
        let topic = ("ServiceToken", words(topic));
        Some(match self.kind(id) {
            POOL => {
                let mode = self.take(id, "MfaConfiguration");
                self.take(id, "EnabledMfas");
                let properties = [
                    topic,
                    ("UserPoolId", reference(id)),
                    ("MfaConfiguration", mode),
                    // An update of the pool resets its MFA policy. Repeat the pool's
                    // properties so that any change to them also updates this resource.
                    ("Pool", self.resource(id).at("Properties").clone()),
                ];
                Helper::new((MFA_TYPE, MFA_SUFFIX), properties)
            }
            TARGET_TYPE => {
                let tags = self.take(id, "Tags");
                let properties = [topic, ("Target", reference(id)), ("Tags", tags)];
                Helper::new((TAGS_TYPE, TAGS_SUFFIX), properties)
            }
            DISTRIBUTION => {
                self.redirect(id, "DomainName", &format!("{id}{DOMAIN_SUFFIX}"));
                let properties = [topic, ("DistributionId", reference(id))];
                let mut helper = Helper::new((DOMAIN_TYPE, DOMAIN_SUFFIX), properties);
                // With other origins, the distribution can have another name.
                let config = self.resource(id).at("Properties").at("DistributionConfig");
                if let (origins, Some(properties)) =
                    (config.at("Origins"), helper.properties.fields_mut())
                    && !is_null(origins)
                {
                    properties.insert("Origins".into(), origins.clone());
                }
                helper
            }
            kind if WAF.contains(&kind) => {
                self.redirect(id, WAF_ID, &format!("{id}{WAF_ID_SUFFIX}"));
                let properties = [topic, ("Reference", reference(id))];
                Helper::new((WAF_ID_TYPE, WAF_ID_SUFFIX), properties)
            }
            WEB_ACL => self.move_settings(id, topic),
            TABLE => self.move_indexes(id, topic),
            REST_API => self.move_responses(id, topic),
            _ => return None,
        })
    }

    /// Leaves a web ACL the properties that the emulator knows.
    fn move_settings(&mut self, id: &str, topic: (&str, Value)) -> Helper {
        let after = self.after(self.resource(id));
        let kept = self.kept.get(id).cloned();
        let before = kept.clone().map_or(Value::Null, settings);
        let new = self.resource(id).at("Properties").object().cloned();
        let new = new.map_or(Value::Null, settings);
        if let Some(resource) = self.resource_mut(id).and_then(FieldsMut::fields_mut) {
            if !after.is_empty() {
                resource.insert("DependsOn".into(), Value::Array(after));
            }
            let kept = kept.map_or(Value::Null, Value::Object);
            resource.insert("Properties".into(), kept);
        }
        let arn = Value::Array(vec![words(id), words("Arn")]);
        let properties = [
            topic,
            ("WebACLArn", object([("Fn::GetAtt", arn)])),
            ("Settings", new),
            // The rollback of the first change deletes this resource. The web ACL then
            // gets these settings again.
            ("Before", before),
        ];
        Helper::new((WEB_ACL_SETTINGS_TYPE, WEB_ACL_SETTINGS_SUFFIX), properties)
    }

    /// Writes the template with its source.
    fn seal(&mut self, key: &str) -> Result<Vec<u8>> {
        let source = words(STANDARD.encode(gzip(&self.source)));
        let document = Arc::make_mut(&mut self.document);
        if document.at("Metadata").object().is_none() {
            document.insert("Metadata".into(), object([]));
        }
        let mut record = |members: Value| {
            if let Some(Value::Object(metadata)) = document.get_mut("Metadata") {
                metadata.insert(METADATA_KEY.into(), members);
            }
            encode(document)
        };
        let unsealed = record(object([("Source", source.clone())]))?;
        let seal = words(seal(&unsealed, key));
        let output = record(object([("Source", source), ("Seal", seal)]))?;
        if output.len() > MAX_SOURCE {
            return refuse(format!("the prepared template exceeds {MAX_SOURCE} bytes"));
        }
        Ok(output)
    }
}

/// Packs a text as Go's `gzip.Writer` does, without a name and a time. The result is a
/// part of the template, so CloudFormation compares it.
fn gzip(source: &[u8]) -> Vec<u8> {
    let mut packed = vec![0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff];
    packed.extend(deflate::compress(source, Level::Default));
    packed.extend(crc32fast::hash(source).to_le_bytes());
    packed.extend((source.len() as u32).to_le_bytes());
    packed
}
