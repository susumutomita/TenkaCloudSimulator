//! Web ACLs: the managed rules that the emulator lacks, and the settings of one that
//! the stack already has.
use super::{
    constant::constant,
    error::{Result, refuse},
    reads::{collect_call, references},
    template::Template,
    types::*,
    value::{
        Fields, FieldsMut, conditional, each_branch, each_item, is, is_null, object, results, words,
    },
    values::Values,
};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_rules::cfn::{Object, Value};

pub(super) const WAF_ID: &str = "Id";

/// One version of a managed rule group.
#[derive(Clone, Debug, Default, PartialEq, Eq, PartialOrd, Ord)]
pub struct RuleVersion {
    pub scope: String,
    pub vendor: String,
    pub name: String,
    pub version: String,
}

/// Visits the managed rule groups of a web ACL.
fn each_rule_group(properties: &mut Object, visit: &mut dyn FnMut(&mut Object)) {
    let Some(rules) = properties.at_mut("Rules") else {
        return;
    };
    results(rules, &mut |rule| {
        let Some(statement) = rule.at_mut("Statement") else {
            return;
        };
        each_branch(statement, &mut |statement| {
            if let Some(group) = statement.at_mut("ManagedRuleGroupStatement") {
                each_branch(group, &mut |group| {
                    group.fields_mut().into_iter().for_each(&mut *visit);
                });
            }
        });
    });
}

/// Refuses a request for a host such as localhost. The AWS Emulator shows a web ACL the
/// loopback address of the distribution as the host, so there this rule refuses every
/// request. In AWS the host is a name of the distribution, and the rule refuses none.
const LOCAL_HOST_RULE: &str = "Host_localhost_HEADER";

/// Whether the template states what this rule does.
fn states_local_hosts(rules: &Value, region: &str) -> bool {
    let mut stated = false;
    each_item(rules, &mut |rule| {
        let name = rule.at("Name");
        stated |=
            !is_null(name) && constant(name, region).is_none_or(|name| name == LOCAL_HOST_RULE);
    });
    stated
}

/// Adds the rule to a list that does not state it, and reports that.
fn count_rule(overrides: &mut Value, region: &str) -> bool {
    if conditional(overrides).is_some()
        && let Some(Value::Array(branches)) = overrides.at_mut("Fn::If")
        && let [_, holds, fails] = branches.as_mut_slice()
    {
        return count_rule(holds, region) | count_rule(fails, region);
    }
    let list = match overrides {
        Value::Array(_) if states_local_hosts(overrides, region) => return false,
        Value::Array(list) => std::mem::take(list),
        Value::Null => Vec::new(),
        ref value if is(value.at("Ref"), super::value::NO_VALUE) => Vec::new(),
        _ => return false,
    };
    let count = object([("Count", object([]))]);
    let rule = object([("Name", words(LOCAL_HOST_RULE)), ("ActionToUse", count)]);
    *overrides = Value::Array(list.into_iter().chain([rule]).collect());
    true
}

impl Template {
    /// Removes each constant version that `lacking` confirms from the rules of the web
    /// ACLs. A rule without a version uses the default one.
    pub fn drop_rule_versions(
        &mut self,
        selected: &[&str],
        mut lacking: impl FnMut(&RuleVersion) -> Result<bool>,
    ) -> Result<bool> {
        let mut changed = false;
        if !selected.contains(&WEB_ACL) {
            return Ok(false);
        }
        let region = self.region.clone();
        let constant = |value: &Value| constant(value, &region);
        self.change(&[WEB_ACL], |_, _, properties| {
            let scope = constant(properties.at("Scope")).unwrap_or_default();
            let mut result = Ok(());
            each_rule_group(properties, &mut |group| {
                let Some(version) = constant(group.at("Version")).filter(|_| result.is_ok()) else {
                    return;
                };
                let rule = RuleVersion {
                    scope: scope.clone(),
                    vendor: constant(group.at("VendorName")).unwrap_or_default(),
                    name: constant(group.at("Name")).unwrap_or_default(),
                    version,
                };
                match lacking(&rule) {
                    Ok(true) => {
                        group.remove("Version");
                        changed = true;
                    }
                    Ok(false) => {}
                    Err(error) => result = Err(error),
                }
            });
            result
        })?;
        Ok(changed)
    }

    /// Lets `LOCAL_HOST_RULE` only count in the web ACLs of distributions, unless the
    /// template states what this rule does.
    pub fn count_local_hosts(&mut self, selected: &[&str]) -> bool {
        let mut changed = false;
        if !selected.contains(&WEB_ACL) {
            return false;
        }
        let region = self.region.clone();
        let is_constant = |value: &Value, text: &str| {
            constant(value, &region).is_some_and(|constant| constant == text)
        };
        for (id, _) in self.selected(&[WEB_ACL]) {
            let Some(properties) = self.properties_mut(&id) else {
                continue;
            };
            if !is_constant(properties.at("Scope"), "CLOUDFRONT") {
                continue;
            }
            each_rule_group(properties, &mut |group| {
                if is_constant(group.at("VendorName"), "AWS")
                    && is_constant(group.at("Name"), "AWSManagedRulesKnownBadInputsRuleSet")
                    && !states_local_hosts(group.at("ExcludedRules"), &region)
                {
                    let overrides = group.entry("RuleActionOverrides".into());
                    changed |= count_rule(overrides.or_insert(Value::Null), &region);
                }
            });
        }
        changed
    }

    /// Returns the web ACLs that need a helper for the update that leads from the
    /// template of `was` to this one, the one of `now`. `render` leaves such a web ACL
    /// the properties that the emulator knows, and the helper gets the new ones. The
    /// emulator compares results, so constants take the place of everything that the
    /// update could change. `arns` reads the ARNs of the WAF resources that the stack
    /// has now, by logical ID.
    pub fn keep_web_acls(
        &mut self,
        now: &Values,
        was: &Values,
        mut arns: impl FnMut() -> Result<BTreeMap<String, String>>,
    ) -> Result<Vec<String>> {
        let mut was = was.clone();
        let mut changed = Vec::new();
        for (id, _) in self.selected(&[WEB_ACL]) {
            let kept = self.keep_web_acl(&id, now, &mut was, &mut arns);
            if let Some(kept) = kept.map_err(|error| error.within(&id))? {
                if let Value::Object(kept) = kept {
                    self.kept.insert(id.clone(), kept);
                }
                changed.push(id);
            }
        }
        Ok(changed)
    }

    /// The properties that a web ACL keeps if it needs a helper.
    fn keep_web_acl(
        &self,
        id: &str,
        now: &Values,
        was: &mut Values,
        arns: &mut dyn FnMut() -> Result<BTreeMap<String, String>>,
    ) -> Result<Option<Value>> {
        let helper = format!("{id}{WEB_ACL_SETTINGS_SUFFIX}");
        let before = was.resource(id);
        if !is(before.at("Type"), WEB_ACL) {
            return Ok(None);
        }
        let properties = self.resource(id).at("Properties").fields().clone();
        let wanted = now.fixed(&Value::Object(properties));
        let kept = was.fixed(before.at("Properties"));
        let same = |name: &str| wanted.at(name) == kept.at(name);
        if !same("Name")
            || !same("Scope")
            || !is(was.resource(&helper).at("Type"), WEB_ACL_SETTINGS_TYPE)
                && wanted.object() == kept.object()
        {
            return Ok(None); // The emulator replaces it, or has nothing to do.
        }
        let known = match &was.arns {
            Some(known) => known,
            None => was.arns.insert(arns()?),
        };
        if known.get(id).is_none_or(String::is_empty) {
            return Ok(None); // A condition has kept it out of the stack until now.
        }
        if !same("Tags") {
            return refuse(
                "the simulator cannot change the Tags of a web ACL that exists. Keep them, or give the web ACL another Name",
            );
        }
        self.free(&helper)?;
        let kept = was.fixed(&Value::Object(kept.fields().clone()));
        for name in references(&kept) {
            if !is_null(was.resource(&name)) && is_null(self.resource(&name)) {
                return refuse(format!(
                    "the emulator still reads the resource {name} for the first settings of this web ACL. Keep {name} in the template, or give the web ACL another Name"
                ));
            }
        }
        Ok(Some(kept))
    }

    /// The DependsOn of a resource whose properties move to a helper. It still comes
    /// after the resources that they name, so that the emulator deletes it before them.
    pub(super) fn after(&self, resource: &Value) -> Vec<Value> {
        let mut names = depends_on(resource);
        let mut read = BTreeSet::new();
        collect_call(resource.at("Properties").fields(), &mut read);
        for name in read {
            let exists = !is_null(self.resource(&name));
            let name = Value::String(name);
            if exists && !names.contains(&name) {
                names.push(name);
            }
        }
        names
    }
}

/// The names in the DependsOn of a resource.
pub(super) fn depends_on(resource: &Value) -> Vec<Value> {
    match resource.at("DependsOn") {
        Value::Array(names) => names.clone(),
        name @ Value::String(_) => vec![name.clone()],
        _ => Vec::new(),
    }
}

/// Leaves out what identifies a web ACL and its tags. UpdateWebACL changes neither.
pub(super) fn settings(mut properties: Object) -> Value {
    for name in ["Name", "Scope", "Tags"] {
        properties.remove(name);
    }
    Value::Object(properties)
}
