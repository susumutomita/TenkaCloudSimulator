//! Numbers and booleans of build projects.
use super::{
    error::{Result, refuse},
    json::folded,
    template::Template,
    types::PROJECT,
    value::is_null,
    values::Values,
};
use tenka_sim_rules::cfn::{Object, Value};

/// The properties of a project that are numbers, at any depth.
const NUMBERS: [&str; 10] = [
    "AutoRetryLimit",
    "ConcurrentBuildLimit",
    "Disk",
    "GitCloneDepth",
    "MaximumBuildsAllowed",
    "Memory",
    "QueuedTimeoutInMinutes",
    "TimeoutInMins",
    "TimeoutInMinutes",
    "VCpu",
];
/// The ones that are booleans.
const FLAGS: [&str; 10] = [
    "BadgeEnabled",
    "CombineArtifacts",
    "EncryptionDisabled",
    "ExcludeMatchedPattern",
    "FetchSubmodules",
    "InsecureSsl",
    "OverrideArtifactName",
    "PrivilegedMode",
    "ReportBuildStatus",
    "Webhook",
];

impl Template {
    /// Whether `type_projects` needs the values of the parameters.
    pub fn untyped_projects(&self, selected: &[&str]) -> bool {
        let untyped = || refuse("a build project has a number or boolean as text");
        self.clone().type_projects(selected, untyped).is_err()
    }

    /// States the numbers and booleans of build projects as such. In AWS a text will do,
    /// such as the one that Ref returns for a parameter, but the AWS Emulator refuses
    /// it. A value that is unknown before the stack exists stays. `values` is asked for
    /// only if a project has such a text.
    pub fn type_projects(
        &mut self,
        selected: &[&str],
        values: impl FnMut() -> Result<Values>,
    ) -> Result<bool> {
        let mut projects = Projects {
            values,
            known: None,
            changed: false,
        };
        if selected.contains(&PROJECT) {
            self.change(&[PROJECT], |_, _, properties| projects.members(properties))?;
        }
        Ok(projects.changed)
    }
}

struct Projects<F> {
    values: F,
    known: Option<Values>,
    changed: bool,
}

impl<F: FnMut() -> Result<Values>> Projects<F> {
    fn visit(&mut self, value: &mut Value) -> Result {
        match value {
            Value::Array(items) => items.iter_mut().try_for_each(|item| self.visit(item)),
            Value::Object(members) => self.members(members),
            _ => Ok(()),
        }
    }

    fn members(&mut self, members: &mut Object) -> Result {
        for (name, value) in members {
            let name = name.as_str();
            if !NUMBERS.contains(&name) && !FLAGS.contains(&name) {
                self.visit(value)?;
            } else if !is_null(value) && !matches!(value, Value::Number(_) | Value::Bool(_)) {
                let known = match &self.known {
                    Some(known) => known,
                    None => self.known.insert((self.values)()?),
                };
                let typed = known.typed(value, NUMBERS.contains(&name));
                if let Some(typed) = typed {
                    *value = typed;
                    self.changed = true;
                }
            }
        }
        Ok(())
    }
}

impl Values {
    fn typed(&self, value: &Value, number: bool) -> Option<Value> {
        let settled = self.settle(value).filter(|settled| settled.stated)?;
        let text = self.text(settled.value)?;
        if number {
            return text.parse::<i64>().is_ok().then_some(Value::Number(text));
        }
        let on = folded(&text, "true");
        (on || folded(&text, "false")).then_some(Value::Bool(on))
    }
}
