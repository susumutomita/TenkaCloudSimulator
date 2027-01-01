//! The official audit checks and what the supported ones judge. Names,
//! severities, reason codes and thresholds are those of the audit check pages
//! of the AWS IoT Device Defender Developer Guide.
use super::super::{moment, object, words};
use super::policies;
use rusqlite::{Connection, params};
use tenka_sim_aws_catalog::{
    attach::text,
    dispatch::Fields,
    raw::Raw,
    references::Result,
    store::{Error::Database, read},
    value::stamp,
};
use time::{Duration, OffsetDateTime};

pub(super) enum Rule {
    Policies,
    Expiry,
    Age,
    /// The check cannot be enabled, for this reason.
    Refused(&'static str),
}

pub(super) struct Check {
    pub name: &'static str,
    pub severity: &'static str,
    pub resource: &'static str,
    /// The setting that changes the days of the check.
    pub threshold: &'static str,
    days: i64,
    pub rule: Rule,
}

const fn refused(name: &'static str, reason: &'static str) -> Check {
    Check {
        name,
        severity: "",
        resource: "",
        threshold: "",
        days: 0,
        rule: Rule::Refused(reason),
    }
}

const NO_REVOCATION_LIST: &str = "it reads no certificate revocation list of an issuer";
const NO_CA: &str = "no CA certificate can be registered";
const NO_ROLE_ALIAS: &str = "no role alias can be created";
const NO_COGNITO: &str = "Amazon Cognito identity pools are not audited";

pub(super) const CHECKS: &[Check] = &[
    Check {
        name: "IOT_POLICY_OVERLY_PERMISSIVE_CHECK",
        severity: "CRITICAL",
        resource: "IOT_POLICY",
        threshold: "",
        days: 0,
        rule: Rule::Policies,
    },
    Check {
        name: "DEVICE_CERTIFICATE_EXPIRING_CHECK",
        severity: "MEDIUM",
        resource: "DEVICE_CERTIFICATE",
        threshold: "CERT_EXPIRATION_THRESHOLD_IN_DAYS",
        days: 30,
        rule: Rule::Expiry,
    },
    Check {
        name: "DEVICE_CERTIFICATE_AGE_CHECK",
        severity: "LOW",
        resource: "DEVICE_CERTIFICATE",
        threshold: "CERT_AGE_THRESHOLD_IN_DAYS",
        days: 365,
        rule: Rule::Age,
    },
    refused(
        "IOT_POLICY_POTENTIAL_MISCONFIGURATION_CHECK",
        "its rules are not implemented",
    ),
    refused(
        "DEVICE_CERTIFICATE_KEY_QUALITY_CHECK",
        "it holds no list of known weak keys",
    ),
    refused(
        "DEVICE_CERTIFICATE_SHARED_CHECK",
        "no device connects with a certificate",
    ),
    refused(
        "CONFLICTING_CLIENT_IDS_CHECK",
        "the client IDs of MQTT connections are not recorded",
    ),
    refused(
        "REVOKED_DEVICE_CERTIFICATE_STILL_ACTIVE_CHECK",
        NO_REVOCATION_LIST,
    ),
    refused(
        "INTERMEDIATE_CA_REVOKED_FOR_ACTIVE_DEVICE_CERTIFICATES_CHECK",
        NO_REVOCATION_LIST,
    ),
    refused("REVOKED_CA_CERTIFICATE_STILL_ACTIVE_CHECK", NO_CA),
    refused("CA_CERTIFICATE_EXPIRING_CHECK", NO_CA),
    refused("CA_CERTIFICATE_KEY_QUALITY_CHECK", NO_CA),
    refused("IOT_ROLE_ALIAS_OVERLY_PERMISSIVE_CHECK", NO_ROLE_ALIAS),
    refused(
        "IOT_ROLE_ALIAS_ALLOWS_ACCESS_TO_UNUSED_SERVICES_CHECK",
        NO_ROLE_ALIAS,
    ),
    refused(
        "AUTHENTICATED_COGNITO_ROLE_OVERLY_PERMISSIVE_CHECK",
        NO_COGNITO,
    ),
    refused(
        "UNAUTHENTICATED_COGNITO_ROLE_OVERLY_PERMISSIVE_CHECK",
        NO_COGNITO,
    ),
    refused("LOGGING_DISABLED_CHECK", "AWS IoT logging does not exist"),
];

pub(super) fn check(name: &str) -> Option<&'static Check> {
    CHECKS.iter().find(|check| check.name == name)
}

/// A check as an audit runs it.
pub(super) struct Setup {
    pub check: &'static Check,
    pub days: i64,
}

/// An enabled check with the days that its setting gives.
pub(super) fn setup(name: &str, setting: Option<&Raw>) -> Option<Setup> {
    let Some(Raw::Object(setting)) = setting else {
        return None;
    };
    let check = check(name).filter(|check| !matches!(check.rule, Rule::Refused(_)))?;
    if setting.get("enabled") != Some(&Raw::Bool(true)) {
        return None;
    }
    let days = match setting.get("configuration") {
        Some(Raw::Object(thresholds)) => text(thresholds, check.threshold).parse().ok(),
        _ => None,
    };
    Some(Setup {
        check,
        days: days.unwrap_or(check.days),
    })
}

/// A resource that does not comply, and why.
pub(super) struct Finding {
    pub code: &'static str,
    pub reason: String,
    pub resource: Raw,
}

/// RFC 3339 without a fraction of a second.
fn second(time: OffsetDateTime) -> String {
    stamp::format(time.replace_nanosecond(0).unwrap_or(time))
}

type Judged = Option<(&'static str, String)>;

pub(super) fn expiry(now: OffsetDateTime, days: i64, until: OffsetDateTime) -> Judged {
    if until < now {
        let reason = format!("The certificate expired at {}.", second(until));
        return Some(("CERTIFICATE_PAST_EXPIRATION", reason));
    }
    (until <= now + Duration::days(days)).then(|| {
        let reason = format!(
            "The certificate expires at {}, within {days} days.",
            second(until)
        );
        ("CERTIFICATE_APPROACHING_EXPIRATION", reason)
    })
}

/// The age counts from when the certificate became ACTIVE.
pub(super) fn age(now: OffsetDateTime, days: i64, active: OffsetDateTime) -> Judged {
    (active <= now - Duration::days(days)).then(|| {
        let reason = format!(
            "The certificate has been ACTIVE since {}, for {days} days or more.",
            second(active)
        );
        ("CERTIFICATE_PAST_AGE_THRESHOLD", reason)
    })
}

/// Run a check. The result is how many resources it looked at, and those that
/// do not comply.
pub(super) fn run(
    db: &Connection,
    region: &str,
    account: &str,
    now: OffsetDateTime,
    setup: &Setup,
) -> Result<(i64, Vec<Finding>)> {
    let days = setup.days;
    match setup.check.rule {
        Rule::Policies => policies(db, region, account),
        Rule::Expiry => certificates(db, region, account, |until, _| expiry(now, days, until)),
        Rule::Age => certificates(db, region, account, |_, active| age(now, days, active)),
        Rule::Refused(_) => Ok((0, Vec::new())),
    }
}

/// Judge every ACTIVE certificate by its end and by when it became ACTIVE.
/// Only a change of status moves the second.
fn certificates(
    db: &Connection,
    region: &str,
    account: &str,
    judge: impl Fn(OffsetDateTime, OffsetDateTime) -> Judged,
) -> Result<(i64, Vec<Finding>)> {
    let mut statement = db
        .prepare("SELECT id,not_after,updated FROM aws_iot_certificates WHERE region=? AND status='ACTIVE' ORDER BY seq")
        .map_err(Database)?;
    let rows = statement
        .query_map(params![region], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, i64>(1)?,
                row.get::<_, i64>(2)?,
            ))
        })
        .map_err(Database)?;
    let (mut total, mut found) = (0, Vec::new());
    for row in rows {
        let (id, until, updated) = row.map_err(Database)?;
        total += 1;
        if let Some((code, reason)) = judge(moment(until)?, moment(updated)?) {
            let arn = format!("arn:aws:iot:{region}:{account}:cert/{id}");
            let resource = object([
                ("deviceCertificateId", words(id)),
                ("deviceCertificateArn", words(arn)),
            ]);
            found.push(Finding {
                code,
                reason,
                resource,
            });
        }
    }
    Ok((total, found))
}

fn policies(db: &Connection, region: &str, account: &str) -> Result<(i64, Vec<Finding>)> {
    let stored = read::list(db, "iot", region, "policy", "")?;
    let total = stored.len() as i64;
    let found = stored.into_iter().filter_map(|policy| {
        let of = |document: &Fields, member| text(document, member).to_owned();
        let broad = policies::broad(region, account, &of(&policy.document, "policyDocument"));
        (!broad.is_empty()).then(|| Finding {
            code: "ALLOWS_BROAD_ACCESS_TO_IOT_DATA_PLANE_ACTIONS",
            reason: format!("Simulator rule: an Allow statement gives {} on a resource whose wildcard covers every device.", broad.join(", ")),
            resource: object([(
                "policyVersionIdentifier",
                object([
                    ("policyVersionId", words(of(&policy.document, "defaultVersionId"))),
                    ("policyName", words(policy.name)),
                ]),
            )]),
        })
    });
    Ok((total, found.collect()))
}
