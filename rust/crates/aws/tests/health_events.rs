#[path = "../src/health_events.rs"]
mod health;
use health::{Catalog, Error};
use serde_json::{Value, json};
const ACCOUNT: &str = "000000000000";
const OTHER: &str = "111111111111";
const ARN: &str = "arn:aws:health:us-east-1::event/EC2/AWS_X/test";
const FOREIGN: &str = "arn:aws:health:us-east-1::event/EC2/AWS_X/other";
const REGIONS: &[&str] = &["us-east-1"];
const DAY: i64 = 86_400_000;
fn sample() -> Value {
    let stamp = "1970-01-01T00:00:00Z";
    let entity = |id, name| json!({"awsAccountId":id,"entityValue":name,"statusCode":"IMPAIRED","lastUpdatedTime":stamp});
    json!({"eventTypes":[{"service":"EC2","code":"AWS_X","category":"issue","personas":["OPERATIONS"]}],
 "events":[{"arn":ARN,"startTime":"1970-01-01T00:00:00.0019Z","endTime":"1970-01-02T00:00:00Z","lastUpdatedTime":stamp,"eventScopeCode":"PUBLIC","metadata":{"test":"yes"},"entities":[entity(ACCOUNT,"one"),entity(OTHER,"two")]},
 {"arn":FOREIGN,"startTime":stamp,"lastUpdatedTime":stamp,"eventScopeCode":"ACCOUNT_SPECIFIC","affectedAccounts":[OTHER]}]})
}
fn load(f: &Value) -> Catalog {
    Catalog::load(f.to_string().as_bytes(), REGIONS).unwrap()
}
fn read(c: &Catalog, op: &str, body: Value) -> Result<Value, Error> {
    c.read(op, &body, ACCOUNT, 1, |a, _| a == format!("health:{op}"))
}
#[test]
fn rejects_invalid_input_as_a_whole() {
    let raw = sample().to_string();
    for invalid in [
        raw.replace(r#""test":"yes""#, r#""test":"yes","test":"no""#),
        raw.replace("eventTypes", "EventTypes"),
        raw.replace("1970-01-02T00:00:00Z", "1970-01-01T00:00:00.001Z"),
        raw.replace(OTHER, "bad"),
        raw.replace(FOREIGN, ARN),
        raw.replace("PUBLIC", "ACCOUNT_SPECIFIC"),
        format!("{raw}{{}}"),
        " ".repeat((1 << 20) + 1),
    ] {
        assert!(matches!(
            Catalog::load(invalid.as_bytes(), REGIONS),
            Err(Error::InvalidFixture)
        ));
    }
    assert!(Catalog::load(raw.as_bytes(), &["us-west-2"]).is_err());
}
#[test]
fn visibility_tracks_clock_and_file_only() {
    let c = load(&sample());
    let list = |now| {
        c.read("DescribeEvents", &json!({}), ACCOUNT, now, |_, r| r == "*")
            .unwrap()["events"]
            .clone()
    };
    for (t, status, updated) in [
        (0, "upcoming", 0.),
        (1, "open", 0.001),
        (DAY, "closed", 86400.),
        (91 * DAY - 1, "closed", 86400.),
    ] {
        let events = list(t);
        assert_eq!(events.as_array().unwrap().len(), 1);
        assert_eq!(events[0]["statusCode"], status);
        assert_eq!(events[0]["lastUpdatedTime"], updated);
    }
    assert_eq!(list(91 * DAY), json!([]));
    assert_eq!(
        read(&Catalog::default(), "DescribeEvents", json!({})).unwrap()["events"],
        json!([])
    );
    assert_eq!(
        read(&load(&sample()), "DescribeEvents", json!({})).unwrap()["events"],
        list(1)
    );
}
#[test]
fn named_reads_require_all_grants_and_never_mix_accounts() {
    let c = load(&sample());
    let arns = json!({"eventArns":[ARN,FOREIGN]});
    for (op, body) in [
        ("DescribeEventDetails", arns.clone()),
        ("DescribeAffectedEntities", json!({"filter":arns})),
    ] {
        let mut checked = Vec::new();
        assert_eq!(
            c.read(op, &body, ACCOUNT, 1, |_, r| {
                checked.push(r.to_owned());
                r == ARN
            }),
            Err(Error::AccessDeniedException)
        );
        assert_eq!(checked, [ARN, FOREIGN]);
    }
    let details = read(&c, "DescribeEventDetails", arns.clone()).unwrap();
    assert_eq!(details["failedSet"][0]["eventArn"], FOREIGN);
    assert_eq!(details["successfulSet"][0]["eventMetadata"]["test"], "yes");
    let entities = read(&c, "DescribeAffectedEntities", json!({"filter":arns})).unwrap();
    assert_eq!(entities["entities"].as_array().unwrap().len(), 1);
    assert_eq!(entities["entities"][0]["entityValue"], "one");
    assert_eq!(
        read(
            &c,
            "DescribeEvents",
            json!({"filter":{"entityValues":["two"]}})
        )
        .unwrap()["events"],
        json!([])
    );
    assert_eq!(
        read(&c, "DescribeEntityAggregates", arns).unwrap(),
        json!({"entityAggregates":[{"eventArn":ARN,"count":1,"statuses":{"IMPAIRED":1}}]})
    );
}
#[test]
fn filters_and_aggregates_use_the_same_visible_set() {
    let c = load(&sample());
    let filter = json!({"personas":["OPERATIONS"],"services":["EC2","RDS"],"startTimes":[{"from":0.001,"to":0.001}],"eventStatusCodes":["open"]});
    let count = read(
        &c,
        "DescribeEventAggregates",
        json!({"aggregateField":"eventTypeCategory","filter":filter}),
    )
    .unwrap();
    assert_eq!(
        count,
        json!({"eventAggregates":[{"aggregateValue":"issue","count":1}]})
    );
    assert_eq!(
        read(
            &c,
            "DescribeEventTypes",
            json!({"filter":{"services":["RDS"]}})
        )
        .unwrap()["eventTypes"],
        json!([])
    );
    for body in [
        json!({"maxResults":9}),
        json!({"filter":{"tags":[{}]}}),
        json!({"filter":{"startTimes":[{}]}}),
    ] {
        assert_eq!(
            read(&c, "DescribeEvents", body),
            Err(Error::ValidationException)
        );
    }
    assert_eq!(
        read(&c, "DescribeEvents", json!({"locale":"fr"})),
        Err(Error::UnsupportedLocale)
    );
    assert_eq!(
        read(&c, "DescribeEventsForOrganization", json!({})),
        Err(Error::UnknownOperationException)
    );
}
#[test]
fn pages_are_bound_to_file_and_query_but_survive_reload() {
    let mut f = sample();
    for i in 0..10 {
        let mut event = f["events"][0].clone();
        event["arn"] = json!(format!("{ARN}{i}"));
        f["events"].as_array_mut().unwrap().push(event);
    }
    let c = load(&f);
    let first = read(&c, "DescribeEvents", json!({"maxResults":10})).unwrap();
    let token = &first["nextToken"];
    let next = json!({"nextToken":token});
    assert_eq!(
        read(&load(&f), "DescribeEvents", next.clone()).unwrap()["events"][0]["arn"],
        format!("{ARN}9")
    );
    assert_eq!(
        read(&c, "DescribeEventTypes", next.clone()),
        Err(Error::InvalidPaginationToken)
    );
    assert_eq!(
        read(
            &c,
            "DescribeEvents",
            json!({"nextToken":token,"filter":{"services":["EC2"]}})
        ),
        Err(Error::InvalidPaginationToken)
    );
    f["events"][0]["description"] = json!("Changed");
    assert_eq!(
        read(&load(&f), "DescribeEvents", next),
        Err(Error::InvalidPaginationToken)
    );
}
