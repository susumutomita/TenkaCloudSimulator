//! The rules of policies, and the decision about one package.
use super::{
    fields, invalid, items,
    packages::{Identity, Package},
    texts,
};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields, raw::Raw, value::Failure};

/// The ratings in their order. Any rating is higher than `Untriaged`, which is
/// the severity only when no vulnerability has one.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, PartialOrd, Ord)]
pub(super) enum Severity {
    #[default]
    Unknown,
    Untriaged,
    Low,
    Medium,
    High,
    Critical,
}
impl Severity {
    pub(super) fn read(text: &str) -> Option<Self> {
        Some(match text {
            "UNTRIAGED" => Self::Untriaged,
            "LOW" => Self::Low,
            "MEDIUM" => Self::Medium,
            "HIGH" => Self::High,
            "CRITICAL" => Self::Critical,
            _ => return None,
        })
    }
}

/// What the operator's file says about one package version. Without a record
/// nothing is known, and only `PACKAGE_IDENTITY` can match.
#[derive(Debug, Default)]
pub(super) struct Facts {
    pub ids: Vec<String>,
    pub severity: Severity,
    pub kev: bool,
    pub malicious: bool,
}

#[derive(Debug)]
pub(super) enum Condition {
    Package(Identity),
    Kev,
    /// Reserved for the policies that the service manages.
    Malicious,
    Equals(Severity),
    Differs(Severity),
    AtLeast(Severity),
    Among(Vec<Severity>),
}

impl Condition {
    /// One condition of a customer rule. `path` names it in a refusal.
    pub(super) fn read(path: &str, condition: &Fields) -> Result<Self, Failure> {
        let (signal, operator) = (text(condition, "signal"), text(condition, "operator"));
        let value = fields(condition, "value");
        let sent = value.last_key_value().map_or("", |(name, _)| name.as_str());
        let severity = || {
            let severity = text(value, sent);
            if severity == "UNTRIAGED" && operator != "EQUALS" {
                return Err(invalid(
                    &format!("{path}/value/severity"),
                    format!("UNTRIAGED is not valid with the operator {operator}."),
                ));
            }
            Ok(Severity::read(severity).unwrap_or_default())
        };
        match (signal, operator, sent) {
            ("PACKAGE_IDENTITY", "MATCHES", "packageIdentity") => {
                Identity::read(&format!("{path}/value/{sent}"), fields(value, sent))
                    .map(Self::Package)
            }
            ("KEV", "PRESENT", "") => Ok(Self::Kev),
            ("INSPECTOR_SEVERITY", "EQUALS", "severity") => severity().map(Self::Equals),
            ("INSPECTOR_SEVERITY", "AT_LEAST", "severity") => severity().map(Self::AtLeast),
            ("INSPECTOR_SEVERITY", "NOT_EQUALS", "severity") => severity().map(Self::Differs),
            ("INSPECTOR_SEVERITY", "IN", "stringSet") => {
                let mut set = Vec::new();
                for one in texts(value, sent) {
                    match Severity::read(one) {
                        Some(one) if !set.contains(&one) => set.push(one),
                        _ => {
                            return Err(invalid(
                                &format!("{path}/value/stringSet"),
                                "The set must hold different values of LOW, MEDIUM, HIGH, CRITICAL and UNTRIAGED.",
                            ));
                        }
                    }
                }
                Ok(Self::Among(set))
            }
            _ => Err(invalid(
                path,
                format!(
                    "The signal {signal}, operator {operator}, and condition value variant are incompatible."
                ),
            )),
        }
    }

    /// Whether the package has what the condition asks for. A package without a
    /// rating never matches a condition about severity.
    fn met(&self, package: &Package, facts: &Facts) -> bool {
        let rated = facts.severity != Severity::Unknown;
        match self {
            Self::Package(identity) => identity.covers(package),
            Self::Kev => facts.kev,
            Self::Malicious => facts.malicious,
            Self::Equals(wanted) => rated && facts.severity == *wanted,
            Self::Differs(wanted) => rated && facts.severity != *wanted,
            Self::AtLeast(wanted) => rated && facts.severity >= *wanted,
            Self::Among(set) => rated && set.contains(&facts.severity),
        }
    }
}

/// The enforcement modes by strength.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
pub(super) enum Mode {
    None,
    Audit,
    Enforce,
}
impl Mode {
    fn read(text: &str) -> Self {
        match text {
            "ENFORCE" => Self::Enforce,
            "AUDIT" => Self::Audit,
            _ => Self::None,
        }
    }
    pub(super) fn name(self) -> &'static str {
        match self {
            Self::None => "NONE",
            Self::Audit => "AUDIT",
            Self::Enforce => "ENFORCE",
        }
    }
}

#[derive(Debug)]
pub(super) struct Rule {
    pub id: String,
    pub mode: Mode,
    /// All of them must hold.
    pub when: Vec<Condition>,
}

impl Rule {
    /// The rules of a policy. `path` names the policy in a refusal.
    pub(super) fn all(path: &str, policy: &Fields) -> Result<Vec<Self>, Failure> {
        let mut rules: Vec<Self> = Vec::new();
        for (at, rule) in items(policy, "rules").iter().enumerate() {
            let path = format!("{path}/rules/{at}");
            let Raw::Object(rule) = rule else { continue };
            let id = text(rule, "ruleId");
            if rules.iter().any(|other| other.id == id) {
                return Err(invalid(
                    &format!("{path}/ruleId"),
                    format!("The rule ID '{id}' is used twice."),
                ));
            }
            let mut when = Vec::new();
            for (at, condition) in items(fields(rule, "denyWhen"), "allOf").iter().enumerate() {
                let Raw::Object(condition) = condition else {
                    continue;
                };
                when.push(Condition::read(
                    &format!("{path}/denyWhen/allOf/{at}"),
                    condition,
                )?);
            }
            rules.push(Self {
                id: id.into(),
                mode: Mode::read(text(rule, "enforcementMode")),
                when,
            });
        }
        Ok(rules)
    }
}

/// A policy as a decision reads it. The baseline is one more policy: it has the
/// one rule that customer policies cannot have.
pub(super) struct Policy {
    pub arn: String,
    pub baseline: bool,
    pub rules: Vec<Rule>,
}

impl Policy {
    /// The documented service-managed policy, with its one rule.
    pub(super) fn baseline(arn: String) -> Self {
        let rule = Rule {
            id: "malicious-package".into(),
            mode: Mode::Enforce,
            when: vec![Condition::Malicious],
        };
        Self {
            arn,
            baseline: true,
            rules: vec![rule],
        }
    }
}

/// An active policy exception.
pub(super) struct Exception {
    pub arn: String,
    pub policy: String,
    pub rules: Vec<String>,
    pub package: Identity,
}

pub(super) struct Verdict {
    pub mode: Mode,
    pub reason: &'static str,
    pub evidence: Vec<Value>,
}

/// Decide about one package. Every rule is evaluated on its own; an exception
/// takes only the rules it names out of the decision, and only for the packages
/// it names. The evidence keeps a match that an exception suppressed, so that
/// the record says why the package was allowed.
pub(super) fn evaluate(
    package: &Package,
    facts: &Facts,
    policies: &[Policy],
    exceptions: &[Exception],
) -> Verdict {
    let mut out = Verdict {
        mode: Mode::None,
        reason: "NO_DENY_MATCH",
        evidence: Vec::new(),
    };
    let mut suppressed = vec![Vec::new(); exceptions.len()];
    for policy in policies {
        for rule in &policy.rules {
            let met = |condition: &Condition| condition.met(package, facts);
            if rule.when.is_empty() || !rule.when.iter().all(met) {
                continue;
            }
            out.evidence.push(if policy.baseline {
                json!({"mandatoryBaseline": {"baselineArn": policy.arn, "vulnerabilityIds": facts.ids}})
            } else {
                json!({"policyRuleMatch": {"policyArn": policy.arn, "ruleId": rule.id, "enforcementMode": rule.mode.name()}})
            });
            let mut lifted = false;
            for (exception, suppressed) in exceptions.iter().zip(&mut suppressed) {
                if exception.policy == policy.arn
                    && exception.rules.contains(&rule.id)
                    && exception.package.covers(package)
                {
                    suppressed.push(rule.id.clone());
                    lifted = true;
                }
            }
            if lifted {
                continue;
            }
            out.mode = out.mode.max(rule.mode);
            if policy.baseline {
                out.reason = "MALICIOUS_PACKAGE";
            } else if out.reason == "NO_DENY_MATCH" {
                out.reason = "POLICY_RULE_MATCHED";
            }
        }
    }
    for (exception, rules) in exceptions.iter().zip(suppressed) {
        if !rules.is_empty() {
            out.evidence.push(json!({"policyException": {"exceptionArn": exception.arn, "policyArn": exception.policy, "ruleIds": rules}}));
        }
    }
    out
}
