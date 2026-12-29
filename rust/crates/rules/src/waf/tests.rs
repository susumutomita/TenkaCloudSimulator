use super::*;
use alloc::vec;
use base64::{Engine, engine::general_purpose::STANDARD};

fn transform(priority: i64, kind: &str) -> Transformation {
    Transformation {
        priority,
        r#type: kind.into(),
    }
}
fn path(position: &str, search: &str) -> Statement {
    Statement {
        byte_match_statement: Some(ByteMatch {
            search_string: STANDARD.encode(search),
            positional_constraint: position.into(),
            field_to_match: Field {
                uri_path: Some(Empty {}),
                body: None,
            },
            text_transformations: vec![
                transform(2, "URL_DECODE"),
                transform(0, "NONE"),
                transform(1, "URL_DECODE"),
            ],
        }),
        ..Default::default()
    }
}
fn visibility() -> Visibility {
    Visibility {
        metric_name: "metric".into(),
        ..Default::default()
    }
}
fn rule(name: &str, priority: i64, statement: Statement) -> Rule {
    Rule {
        name: name.into(),
        priority,
        statement,
        action: Action {
            block: Some(Empty {}),
            ..Default::default()
        },
        visibility_config: visibility(),
    }
}
fn acl(rules: Vec<Rule>) -> WebAcl {
    WebAcl {
        name: "example".into(),
        default_action: Action {
            allow: Some(Empty {}),
            ..Default::default()
        },
        visibility_config: visibility(),
        rules,
        ..Default::default()
    }
}
fn rate(aggregate: &str, scope: Option<Statement>) -> Statement {
    Statement {
        rate_based_statement: Some(RateBased {
            limit: 10,
            aggregate_key_type: aggregate.into(),
            scope_down_statement: scope.map(Box::new),
            ..Default::default()
        }),
        ..Default::default()
    }
}
#[test]
fn validation_order_capacity_and_defaults() {
    let mut web = acl(vec![rule("rate", 0, rate("CONSTANT", None))]);
    web.tags.push(Tag {
        key: "AWS:test".into(),
        ..Default::default()
    });
    assert_eq!(
        web.validate("us-east-1").unwrap_err().1,
        "Invalid or duplicate tag."
    );
    web.tags.clear();
    assert_eq!(
        web.validate("us-east-1").unwrap_err().1,
        "AggregateKeyType CONSTANT requires a ScopeDownStatement."
    );
    web.rules[0].statement = rate("IP", Some(path("CONTAINS", "x")));
    web.validate("us-east-1").unwrap();
    assert_eq!(web.capacity, 32);
    let r = web.rules[0]
        .statement
        .rate_based_statement
        .as_ref()
        .unwrap();
    assert_eq!(r.evaluation_window_sec, Some(300));
    assert_eq!(r.slots(65), (35, 64));
    let mut nested = rate("IP", Some(rate("IP", None)));
    assert_eq!(
        nested.cost(0).unwrap_err().1,
        "A RateBasedStatement cannot be inside another statement."
    );
    assert!(path("CONTAINS_WORD", "not-word").cost(0).is_err());
}
#[test]
fn path_constraints_transform_each_pass_and_preserve_bad_escapes() {
    let request = Traffic {
        path: "/a_b+ab/%2561/%xz",
        ..Default::default()
    };
    for (kind, search, expected) in [
        ("EXACTLY", "/a_b ab/a/%xz", true),
        ("STARTS_WITH", "/a_b ", true),
        ("ENDS_WITH", "%xz", true),
        ("CONTAINS", "_b", true),
        ("CONTAINS_WORD", "a", true),
        ("CONTAINS_WORD", "b", false),
        ("CONTAINS_WORD", "xz", true),
    ] {
        let mut web = acl(vec![rule("path", 1, path(kind, search))]);
        web.validate("us-east-1").unwrap();
        let result = web
            .evaluate::<()>(request, |_| panic!(), |_, _, _| panic!())
            .unwrap();
        assert_eq!(result.action == "BLOCK", expected, "{kind} {search}");
    }
}
#[test]
fn body_truncates_before_inspection_and_short_circuits() {
    let data = vec![b'+'; 16385];
    for (balancer, handling, inspected, block) in [
        (true, "CONTINUE", 8192, true),
        (false, "CONTINUE", 16384, true),
        (false, "MATCH", 0, true),
        (true, "NO_MATCH", 0, false),
    ] {
        let body = Statement {
            sqli_match_statement: Some(SqliMatch {
                field_to_match: Field {
                    uri_path: None,
                    body: Some(Body {
                        oversize_handling: handling.into(),
                    }),
                },
                text_transformations: vec![transform(0, "URL_DECODE")],
                ..Default::default()
            }),
            ..Default::default()
        };
        let and = Statement {
            and_statement: Some(And {
                statements: vec![path("EXACTLY", "/"), body],
            }),
            ..Default::default()
        };
        let mut web = acl(vec![rule("check", 0, and)]);
        web.validate("us-east-1").unwrap();
        let mut size = 0;
        let result = web
            .evaluate::<()>(
                Traffic {
                    balancer,
                    body: &data,
                    path: "/",
                    client: None,
                },
                |bytes| {
                    size = bytes.len();
                    Ok(bytes.iter().all(|b| *b == b' '))
                },
                |_, _, _| panic!(),
            )
            .unwrap();
        assert_eq!(size, inspected);
        assert_eq!(result.action == "BLOCK", block);
    }
}
#[test]
fn priority_scope_and_previous_slots_decide_which_rules_count() {
    let mut first = rule("first", 0, path("STARTS_WITH", "/"));
    first.action = Action {
        count: Some(Empty {}),
        ..Default::default()
    };
    let mut web = acl(vec![
        rule("all", 2, rate("CONSTANT", Some(path("EXACTLY", "/")))),
        rule("client", 1, rate("IP", None)),
        first,
    ]);
    web.validate("us-east-1").unwrap();
    let mut request = Traffic {
        path: "/",
        client: Some("::ffff:192.0.2.10".parse().unwrap()),
        ..Default::default()
    };
    for seen in [10, 11] {
        let mut calls = Vec::new();
        let result = web
            .evaluate::<()>(
                request,
                |_| panic!(),
                |rule, key, _| {
                    calls.push((String::from(rule), String::from(key)));
                    Ok(seen)
                },
            )
            .unwrap();
        assert_eq!(result.counted_rules, ["first"]);
        assert_eq!(calls[0], ("client".into(), "192.0.2.10".into()));
        if seen == 10 {
            assert_eq!(calls[1], ("all".into(), String::new()));
            assert_eq!(result.terminating_rule_id, "Default_Action");
        } else {
            assert_eq!(calls.len(), 1);
            assert_eq!(result.terminating_rule_id, "client");
        }
    }
    request.client = None;
    assert_eq!(
        web.evaluate(request, |_| panic!(), |_, _, _| Err("failed")),
        Err("failed")
    );
    request.path = "/else";
    assert_eq!(
        web.evaluate::<()>(request, |_| panic!(), |_, _, _| panic!())
            .unwrap()
            .action,
        "ALLOW"
    );
}
