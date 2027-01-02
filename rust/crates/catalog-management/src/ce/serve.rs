//! The registered operations of Cost Explorer. Reports answer
//! DataUnavailableException unless the operator gave local S3 bytes a price.
use super::{Fault, ReportError, Reports, Session};

use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, refuse, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault as Refusal, Raw},
    references::Result,
    value::{Failure, stamp},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    ("ce.GetCostAndUsage.handle", Hook::Handle(report)),
    ("ce.GetCostForecast.handle", Hook::Handle(report)),
    ("ce.GetDimensionValues.handle", Hook::Handle(report)),
    ("ce.GetTags.handle", Hook::Handle(report)),
    (
        "ce.CreateCostCategoryDefinition.check",
        Hook::Timed(|input, now| Ok(category(input, now)?)),
    ),
    (
        "ce.UpdateCostCategoryDefinition.check",
        Hook::Timed(|input, now| Ok(category(input, now)?)),
    ),
    ("ce.CreateAnomalyMonitor.check", Hook::Listed(monitor, None)),
    (
        "ce.CreateAnomalySubscription.check",
        Hook::Listed(subscription, None),
    ),
    (
        "ce.UpdateAnomalySubscription.check",
        Hook::Listed(subscription, None),
    ),
];

fn report(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    attach::plainly(
        q,
        input,
        |call| {
            Reports {
                account: call.account,
                now: OffsetDateTime::parse(call.now, &Rfc3339)
                    .map_err(|_| Fault::Storage)?
                    .unix_timestamp(),
                enabled: call.operator.byte_day_price > 0,
                session: Some(Session {
                    principal: call.principal,
                    page_key: &call.operator.key,
                }),
                allow: call.allow,
            }
            .query(call.tx, call.operation, call.input)
        },
        refusal,
    )
}

fn refusal(error: ReportError) -> Option<Failure> {
    let (code, message) = match error {
        // CE does not list ValidationException, so the wire code comes from the fault kind.
        ReportError::InvalidPeriod(message) => {
            return Some(attach::fault("validation", "ValidationException", message));
        }
        ReportError::RequestChanged => (
            "RequestChangedException",
            "The Cost Explorer query or its measured data changed between pages.",
        ),
        ReportError::Service(Fault::Missing) => (
            "ResourceNotFoundException",
            "The specified local billing view does not exist.",
        ),
        ReportError::Service(Fault::InvalidToken) => (
            "InvalidNextTokenException",
            "The Cost Explorer page token is not valid for this query.",
        ),
        ReportError::Service(Fault::Unavailable) => (
            "DataUnavailableException",
            "The requested local Cost Explorer observations are unavailable.",
        ),
        ReportError::Service(Fault::Invalid | Fault::Unsupported | Fault::Limit) => (
            "ValidationException",
            "The simulator answers daily reports of its own S3 usage only. Check the period, metrics, filters and groups.",
        ),
        ReportError::Service(
            Fault::Denied
            | Fault::Duplicate
            | Fault::DuplicateThreshold
            | Fault::DuplicateSubscriber
            | Fault::Storage,
        ) => return None,
    };
    Some(refuse(code, message))
}

type Checked = std::result::Result<(), Refusal>;

fn category(input: &mut Fields, now: OffsetDateTime) -> Checked {
    match input.get("EffectiveStart") {
        Some(Raw::String(start)) => {
            let first = (start.ends_with("-01T00:00:00Z") || start.ends_with("-01T00:00:00.000Z"))
                && OffsetDateTime::parse(start, &Rfc3339).is_ok();
            if !first {
                return Err(Refusal::invalid(
                    "EffectiveStart must be the first day of a month at 00:00:00 UTC.",
                ));
            }
        }
        _ => {
            let month = &stamp::format(now)[..7];
            input.insert(
                "EffectiveStart".into(),
                Raw::String(format!("{month}-01T00:00:00Z")),
            );
        }
    }
    if input.contains_key("Name") && !(1..=50).contains(&text(input, "Name").len()) {
        return Err(Refusal::invalid("Name must be 1 to 50 characters."));
    }
    let rules = match input.get("Rules") {
        Some(Raw::Array(rules)) if !rules.is_empty() => rules,
        _ => {
            return Err(Refusal::invalid("A cost category needs at least one rule."));
        }
    };
    for rule in rules {
        let Raw::Object(rule) = rule else { continue };
        let (value, inherited) = (
            rule.contains_key("Value"),
            rule.contains_key("InheritedValue"),
        );
        if text(rule, "Type") == "INHERITED_VALUE" {
            if !inherited || value {
                return Err(Refusal::invalid(
                    "An INHERITED_VALUE rule needs InheritedValue and no Value.",
                ));
            }
        } else if !value || inherited {
            return Err(Refusal::invalid(
                "A REGULAR rule needs Value and no InheritedValue.",
            ));
        }
    }
    Ok(())
}

/// Pair the monitor type with the members that it documents.
fn monitor(input: &mut Fields) -> Checked {
    let Some(Raw::Object(monitor)) = input.get("AnomalyMonitor") else {
        return Ok(());
    };
    let dimension = monitor.contains_key("MonitorDimension");
    match text(monitor, "MonitorType") {
        "DIMENSIONAL" if !dimension => Err(Refusal::invalid(
            "A DIMENSIONAL monitor needs MonitorDimension.",
        )),
        "CUSTOM" if dimension || !monitor.contains_key("MonitorSpecification") => {
            Err(Refusal::invalid(
                "A CUSTOM monitor needs MonitorSpecification and no MonitorDimension.",
            ))
        }
        _ => Ok(()),
    }
}

fn subscription(input: &mut Fields) -> Checked {
    match input.get("AnomalySubscription") {
        Some(Raw::Object(nested)) => members(nested),
        _ => members(input),
    }
}

/// `arn:<partition>:ce::<12 digits>:anomalymonitor/<UUID>`.
fn monitor_arn(arn: &str) -> bool {
    let parts = arn.strip_prefix("arn:").and_then(|rest| {
        let (partition, rest) = rest.split_once(":ce::")?;
        let (account, id) = rest.split_once(":anomalymonitor/")?;
        Some((partition, account, id))
    });
    parts.is_some_and(|(partition, account, id)| {
        !partition.is_empty()
            && partition
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b == b'-')
            && account.len() == 12
            && account.bytes().all(|b| b.is_ascii_digit())
            && id.len() == 36
            && id
                .bytes()
                .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b) || b == b'-')
    })
}

fn members(members: &Fields) -> Checked {
    if let Some(Raw::Array(monitors)) = members.get("MonitorArnList") {
        if monitors.is_empty() {
            return Err(Refusal::invalid(
                "A subscription needs at least one monitor.",
            ));
        }
        if !monitors
            .iter()
            .all(|m| matches!(m, Raw::String(arn) if monitor_arn(arn)))
        {
            return Err(Refusal::invalid(
                "MonitorArnList must hold anomaly monitor ARNs.",
            ));
        }
    }
    if let Some(Raw::Array(subscribers)) = members.get("Subscribers") {
        if subscribers.is_empty() {
            return Err(Refusal::invalid(
                "A subscription needs at least one subscriber.",
            ));
        }
        for subscriber in subscribers {
            let Raw::Object(subscriber) = subscriber else {
                continue;
            };
            let address = text(subscriber, "Address");
            match text(subscriber, "Type") {
                "EMAIL" if !address.contains('@') => {
                    return Err(Refusal::invalid(
                        "An EMAIL subscriber needs an email address.",
                    ));
                }
                "SNS" if !address.starts_with("arn:") => {
                    return Err(Refusal::invalid("An SNS subscriber needs a topic ARN."));
                }
                _ => {}
            }
        }
    }
    if members.contains_key("Threshold") && members.contains_key("ThresholdExpression") {
        return Err(Refusal::invalid(
            "Specify only one of Threshold and ThresholdExpression.",
        ));
    }
    Ok(())
}

#[test]
fn period_validation_preserves_the_first_date_error_and_exclusive_end() {
    use super::{DAY, period};
    use serde_json::json;

    let today = time::macros::datetime!(2024-02-29 0:00 UTC).unix_timestamp();
    let check = |start: &str, end: &str, forecast| {
        period(&json!({"Start":start,"End":end}), today, forecast)
    };
    assert_eq!(
        check("2024-01-30", "2024-03-01", false),
        Ok((today - 30 * DAY, today + DAY))
    );
    assert_eq!(
        check("2024-02-29", "2024-03-07", true),
        Ok((today, today + 7 * DAY))
    );
    let start_error = "TimePeriod.Start must be a UTC date.";
    let end_error = "TimePeriod.End must be an exclusive later UTC date.";
    let window = "Cost Explorer reads the last 31 UTC days including today.";
    let forecast_window =
        "Local forecasts accept UNBLENDED_COST, DAILY and one to seven days starting today.";
    for (start, end, forecast, expected) in [
        ("2023-02-29", "2024-02-30", false, start_error),
        ("10000-01-01", "2024-02-29", false, start_error),
        ("2024-02-29", "2024-03-01T00:00:00Z", false, end_error),
        ("2024-02-29", "2024-02-29", false, end_error),
        ("2024-01-29", "2024-01-28", false, end_error),
        ("0000-01-01", "9999-12-31", false, window),
        ("2024-01-29", "2024-03-01", false, window),
        ("2024-02-29", "2024-03-02", false, window),
        ("2024-02-28", "2024-03-01", true, forecast_window),
        ("2024-02-29", "2024-03-08", true, forecast_window),
    ] {
        let failure = refusal(check(start, end, forecast).unwrap_err()).unwrap();
        assert_eq!(failure.fault.kind, "validation");
        assert_eq!(failure.code.as_deref(), Some("ValidationException"));
        assert_eq!(failure.fault.message, expected, "{start} to {end}");
    }
}

#[test]
fn historical_period_errors_on_the_json_wire() {
    use http::Request;
    use serde_json::{Value, json};
    use tenka_sim_aws_catalog::{
        authorize::Policy, dispatch::Dispatcher, generate::Entropy, load, route::Index,
        table::Tables,
    };

    struct Caller;
    impl Policy for Caller {
        fn decide(&mut self, _: &str, _: &str, _: &str) -> std::result::Result<String, Failure> {
            Ok("allowed".into())
        }
    }
    struct NoEntropy;
    impl Entropy for NoEntropy {
        fn fill(&mut self, _: &mut [u8]) -> anyhow::Result<()> {
            panic!("period validation never generates identifiers")
        }
    }

    let service = load("ce")
        .unwrap()
        .with_service_checks()
        .attach(crate::hooks("ce"))
        .unwrap();
    let index = Index::new(vec![service]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "practice",
    };
    let db = rusqlite::Connection::open_in_memory().unwrap();
    for (operation, mut input) in [
        (
            "GetCostAndUsage",
            json!({"Granularity":"DAILY","Metrics":["UsageQuantity"]}),
        ),
        ("GetDimensionValues", json!({"Dimension":"SERVICE"})),
        ("GetTags", json!({})),
    ] {
        // With no local price configured a valid period reaches the existing
        // unavailable-data response, while a stale period fails before it.
        for (start, code, key, message) in [
            (
                "2024-01-30",
                "DataUnavailableException",
                "Message",
                "The requested local Cost Explorer observations are unavailable.",
            ),
            (
                "2024-01-29",
                "ValidationException",
                "message",
                "Cost Explorer reads the last 31 UTC days including today.",
            ),
        ] {
            input["TimePeriod"] = json!({"Start":start,"End":"2024-03-01"});
            let request = Request::post("/")
                .header(
                    "x-amz-target",
                    format!("AWSInsightsIndexService.{operation}"),
                )
                .header("content-type", "application/x-amz-json-1.1")
                .body(input.to_string().into_bytes())
                .unwrap();
            let response = dispatcher.serve(
                &request,
                "rid",
                &mut Tables {
                    rds: Default::default(),
                    quota: None,
                    objects: None,
                    db: &db,
                    account: "000000000000",
                    now: time::macros::datetime!(2024-02-29 12:00 UTC),
                    entropy: &mut NoEntropy,
                    policy: &mut Caller,
                    audit: &mut |_, _| {},
                },
            );
            let body: Value = serde_json::from_slice(response.body()).unwrap();
            assert_eq!(response.status(), 400, "{operation} {start}: {body}");
            assert_eq!(
                response.headers()["x-amzn-errortype"],
                code,
                "{operation} {start}"
            );
            assert_eq!(
                body,
                json!({"__type":code,key:message}),
                "{operation} {start}"
            );
        }
    }
}
