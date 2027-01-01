//! Lets a template take the place of the one that the stack has.
use super::{
    adapt::{decides_mfa, is_omittable, retains, states},
    custom::SOFTWARE_TOKEN,
    error::{Error, Result, refuse},
    seal::SEAL_PROPERTY,
    template::{Template, parse},
    types::*,
    value::{Fields, FieldsMut, is_absent, object, string, words},
};
use tenka_sim_rules::cfn::{Object, Value};

/// The types that `succeed` looks at.
const SUCCEEDING: [&str; 5] = [POOL, DEPLOYMENT_TYPE, WEB_ACL, TABLE, REST_API];

/// A resource of both templates.
struct Pair<'a> {
    id: &'a str,
    kind: &'a str,
    before: &'a Value,
    properties: &'a Object,
    /// Tenka does the work of this type.
    owned: bool,
}

impl Template {
    /// Whether an update needs `succeed`.
    pub fn succeeds(&self) -> bool {
        self.generates()
            || self.selected(&SUCCEEDING).iter().any(|(id, kind)| {
                *kind != POOL || !decides_mfa(self.resource(id).at("Properties").fields())
            })
    }

    /// A prepared template with a resource whose work an update can undo.
    pub fn managed(&self) -> bool {
        self.selected(&UNDOABLE)
            .iter()
            .any(|(id, _)| is_sealed(self.resource(id)))
    }

    /// Prepares a template to take the place of `present`, which the stack has now:
    ///   - A pool that states no MFA policy any more keeps the one of its helper. The
    ///     emulator resets a policy that an update leaves out, so a template that only
    ///     can leave it out is refused.
    ///   - A bucket deployment changes its owner only if both templates keep the files
    ///     of a deployment that ends. The end of the old one could otherwise delete the
    ///     files of the new one.
    ///   - A web ACL, a table or a REST API with a helper stays with Tenka. The
    ///     emulator does not know what the helper changed.
    pub fn succeed(&mut self, present: &[u8], selected: &[&str]) -> Result {
        // Tenka owns nothing in a template that it cannot read.
        let (old, mut unread) = match parse(present, &self.region) {
            Ok(old) => (old, None),
            Err(error) => (parse(br#"{"Resources":{}}"#, &self.region)?, Some(error)),
        };
        if self.generates() {
            old.each(&UNDOABLE, |id, kind, resource| {
                let helper = HELPERS.iter().find(|(helper, _)| *helper == kind);
                let suffix = helper.map_or("", |(_, suffix)| suffix);
                let id = id.strip_suffix(suffix).unwrap_or(id);
                if is_sealed(resource) && *self.resource(id) == Value::Null {
                    return refuse(format!("the template generates resources with a function, and {id} could be one of them, without what Tenka did for it. State it under its own name, or generate no resource in this update"));
                }
                Ok(())
            })?;
        }
        let mut policies = Vec::new();
        self.each(&SUCCEEDING, |id, kind, resource| {
            let pair = Pair {
                id,
                kind,
                before: old.resource(id),
                properties: resource.at("Properties").fields(),
                owned: selected.contains(&kind),
            };
            if kind == DEPLOYMENT_TYPE
                && pair.owned
                && let Some(unread) = unread.take()
            {
                return Err(unread.within("cannot read the present template of the stack"));
            }
            if pair.before.at("Type").text() != kind {
                return Ok(());
            }
            match kind {
                POOL => {
                    let whole = matches!(resource.at("Properties"), Value::Null | Value::Object(_));
                    if let Some(mode) = pair.policy(&old, whole)? {
                        policies.push((id.to_owned(), mode));
                    }
                    Ok(())
                }
                DEPLOYMENT_TYPE => pair.check_deployment(),
                _ => pair.check_helper(&old, selected),
            }
        })?;
        for (id, mode) in policies {
            self.state_policy(&id, mode);
        }
        Ok(())
    }

    fn state_policy(&mut self, id: &str, mode: String) {
        let Some(resource) = self.resource_mut(id).and_then(FieldsMut::fields_mut) else {
            return;
        };
        let properties = resource.entry("Properties".into()).or_insert(Value::Null);
        if *properties == Value::Null {
            *properties = object([]);
        }
        if let Some(properties) = properties.fields_mut() {
            properties.insert("MfaConfiguration".into(), Value::String(mode));
            let factors = Value::Array(vec![words(SOFTWARE_TOKEN)]);
            properties.insert("EnabledMfas".into(), factors);
        }
    }
}

fn is_sealed(resource: &Value) -> bool {
    states(resource.at("Properties").fields(), SEAL_PROPERTY)
}

impl Pair<'_> {
    fn check_helper(&self, old: &Template, selected: &[&str]) -> Result {
        let (helper, suffix, noun, given) = match self.kind {
            TABLE => (TABLE_INDEXES_TYPE, TABLE_INDEXES_SUFFIX, "table", TABLE),
            REST_API => (
                METHOD_RESPONSES_TYPE,
                METHOD_RESPONSES_SUFFIX,
                "API",
                METHOD_RESPONSES_TYPE,
            ),
            kind => (
                WEB_ACL_SETTINGS_TYPE,
                WEB_ACL_SETTINGS_SUFFIX,
                "web ACL",
                kind,
            ),
        };
        if !selected.contains(&given) && old.kind(&format!("{}{suffix}", self.id)) == helper {
            return refuse(format!(
                "tenka changed the settings of this {noun}, so the emulator does not know them. Give {given} to tenka in the policy again, or remove the {noun}"
            ));
        }
        Ok(())
    }

    fn check_deployment(&self) -> Result {
        let before = self.before.at("Properties").fields();
        if self.owned != is_sealed(self.before) && !(retains(before) && retains(self.properties)) {
            return refuse(
                "this bucket deployment changes its owner, and its end could delete the new files. Update the stack with RetainOnDelete set to true under the earlier policy first",
            );
        }
        Ok(())
    }

    /// The MFA mode that the pool keeps, if the template states no policy any more.
    fn policy(&self, old: &Template, whole: bool) -> Result<Option<String>> {
        let helper = old.resource(&format!("{}{MFA_SUFFIX}", self.id));
        if helper.at("Type").text() != MFA_TYPE || decides_mfa(self.properties) || !whole {
            return Ok(None);
        }
        let mode = self.properties.at("MfaConfiguration");
        if !is_absent(mode) || !is_absent(self.properties.at("EnabledMfas")) {
            let name = if is_omittable(mode) {
                "MfaConfiguration"
            } else {
                "EnabledMfas"
            };
            return refuse(format!(
                "the template leaves out {name} of this user pool, at least under a condition, and the update could reset its MFA policy. State MfaConfiguration and EnabledMfas without AWS::NoValue, or the MfaConfiguration OFF to end the policy"
            ));
        }
        let mode = string(helper.at("Properties").at("MfaConfiguration"));
        match mode.filter(|_| self.owned) {
            Some(mode) => Ok(Some(mode.to_owned())),
            None => Err(Error::Text("the template no longer states the MFA policy of this user pool, and the update would reset it. State MfaConfiguration and EnabledMfas, or the MfaConfiguration OFF to end the policy".into())),
        }
    }
}
