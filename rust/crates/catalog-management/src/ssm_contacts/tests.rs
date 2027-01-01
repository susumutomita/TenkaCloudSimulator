use super::{
    CHANNEL, CONTACT,
    plan::{self, State, Target},
};
use serde_json::{Value, json};
use tenka_sim_aws_catalog::{attach::document, dispatch::Fields, store::Row, value::Failure};

fn fields(value: &Value) -> Fields {
    document(value).unwrap_or_default()
}
fn contact(arn: &str, kind: &str, stages: Value) -> Row {
    Row {
        arn: arn.into(),
        document: fields(&json!({"Type": kind, "Plan": {"Stages": stages}})),
        kind: CONTACT.into(),
        ..Row::default()
    }
}
fn stage(minutes: i64, targets: &[Value]) -> Value {
    json!({"DurationInMinutes": minutes, "Targets": targets})
}
fn channel(arn: &str) -> Value {
    json!({"ChannelTargetInfo": {"ContactChannelId": arn}})
}
fn person(arn: &str, essential: bool) -> Value {
    json!({"ContactTargetInfo": {"ContactId": arn, "IsEssential": essential}})
}

#[test]
fn an_escalation_pages_its_contacts_until_an_essential_one_reads() -> Result<(), Failure> {
    let people = [
        contact(
            "a",
            "PERSONAL",
            json!([stage(1, &[channel("a1")]), stage(2, &[channel("a2")])]),
        ),
        contact("b", "PERSONAL", json!([stage(0, &[channel("b1")])])),
    ];
    let find = |arn: &str| Ok(people.iter().find(|person| person.arn == arn).cloned());
    let chain = contact(
        "chain",
        "ESCALATION",
        json!([
            stage(
                5,
                &[person("a", false), person("a", true), person("gone", true)]
            ),
            stage(5, &[person("b", false)])
        ]),
    );
    let mut state = State::planned::<Failure>(&chain, 1_000, find)?;
    assert_eq!((state.pages(), state.ends()), (3, 601_000));
    let first = state.due(1_000);
    assert_eq!(first.len(), 1);
    assert_eq!((first[0].step.channel.as_str(), first[0].stage), ("a1", 0));
    state.acknowledged("a", 2_000);
    assert_eq!((state.pages(), state.ends()), (0, 2_000));

    let mut document = fields(&json!({}));
    state.save(&mut document, 2_000)?;
    assert_eq!(State::load(&document), Some(state));
    assert!(plan::stopped(&document));
    Ok(())
}

#[test]
fn a_stage_names_a_target_once_and_only_targets_that_suit() {
    let twice = fields(&stage(1, &[person("a", false), person("a", true)]));
    assert_eq!(
        plan::targets(&twice),
        [Target {
            arn: "a",
            contact: true,
            essential: true
        }]
    );
    let own = Row {
        arn: "own".into(),
        kind: CHANNEL.into(),
        parent: "me".into(),
        ..Row::default()
    };
    let find = |arn: &str| Ok((arn == "own").then(|| own.clone()));
    let mut me = contact("me", "PERSONAL", json!([stage(1, &[channel("own")])]));
    me.id = "me".into();
    assert!(plan::check::<Failure>(&me, find).is_ok());
    me.id = "someone else".into();
    assert!(plan::check::<Failure>(&me, find).is_err());
}

#[test]
fn an_address_has_the_form_of_its_channel() {
    let valid = |kind: &str, address: &str| {
        let fields = fields(&json!({"DeliveryAddress": {"SimpleAddress": address}}));
        plan::address(kind, fields.get("DeliveryAddress")).is_ok()
    };
    assert!(valid("SMS", "+12345678") && valid("VOICE", "+123456789012345"));
    assert!(valid("EMAIL", "a@b") && valid("EMAIL", "a\u{b}@b"));
    for (kind, address) in [
        ("SMS", "+1234567"),
        ("SMS", "+02345678"),
        ("SMS", "12345678"),
        ("VOICE", "+1234567890123456"),
        ("EMAIL", "a@b@c"),
        ("EMAIL", "a b@c"),
        ("EMAIL", "@c"),
    ] {
        assert!(!valid(kind, address), "{kind} {address}");
    }
}
