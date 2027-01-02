use super::*;
use crate::Route;

#[derive(Default)]
struct Decisions {
    calls: Vec<String>,
    outcomes: std::collections::VecDeque<&'static str>,
}
impl Policy for Decisions {
    fn decide(&mut self, principal: &str, action: &str, resource: &str) -> Result<String, Failure> {
        assert_eq!(principal, "caller");
        self.calls.push(format!("{action} {resource}"));
        Ok(self.outcomes.pop_front().unwrap_or("allowed").to_owned())
    }
    fn snapshot_actions(
        &mut self,
        principal: &str,
        checks: &[(&str, &str)],
    ) -> Result<Vec<String>, Failure> {
        self.calls.push("snapshot".into());
        checks
            .iter()
            .map(|(action, resource)| self.decide(principal, action, resource))
            .collect()
    }
    fn snapshot(
        &mut self,
        principal: &str,
        action: &str,
        resources: &[&str],
    ) -> Result<Vec<String>, Failure> {
        resources
            .iter()
            .map(|resource| self.decide(principal, action, resource))
            .collect()
    }
}

fn check(
    model: &str,
    name: &str,
    input: &[u8],
    outcomes: &[&'static str],
    test: impl FnOnce(&mut Checks<'_>),
) -> Vec<String> {
    let service = crate::load(model).unwrap();
    let Route::Declared { spec, .. } = service.route(name) else {
        panic!("missing operation")
    };
    let call = Context {
        service: &service,
        name,
        spec,
        request: &http::Request::new(vec![]),
        principal: "caller",
        endpoint: "region",
        region: "region".into(),
        caller_region: "region".into(),
        request_id: "id",
    };
    let mut decisions = Decisions {
        outcomes: outcomes.iter().copied().collect(),
        ..Default::default()
    };
    let input = crate::raw::json_object(input).unwrap();
    test(&mut Checks::new(&call, &input, "account", &mut decisions));
    decisions.calls
}
fn row(arn: &str) -> Row {
    Row {
        arn: arn.into(),
        ..Default::default()
    }
}

#[test]
fn chain_skips_repeats_and_stops_on_denial() {
    let calls = check(
        "qbusiness",
        "GetIndex",
        b"{}",
        &["allowed", "implicitDeny"],
        |q| {
            let e = q
                .target("target", Some(&row("parent")), Some(&row("root")))
                .unwrap_err();
            assert_eq!(e.fault.kind, "denied");
            assert_eq!(e.fault.message, "IAM evaluation: implicitDeny");
            assert_eq!(q.decision.as_deref(), Some("implicitDeny"));
        },
    );
    assert_eq!(
        calls,
        ["qbusiness:GetIndex root", "qbusiness:GetIndex parent"]
    );
    let calls = check("qbusiness", "CreateDataSource", b"{}", &[], |q| {
        assert_eq!(
            q.target("child", None, None).unwrap_err().fault.kind,
            "internal"
        );
        q.target("child", Some(&row("parent")), Some(&row("root")))
            .unwrap();
    });
    assert_eq!(
        calls,
        [
            "qbusiness:CreateDataSource root",
            "qbusiness:CreateDataSource parent"
        ]
    );
}

#[test]
fn role_order_and_advisory_checks() {
    let calls = check(
        "redshift-serverless",
        "CreateNamespace",
        br#"{"iamRoles":["b","b","a"]}"#,
        &["allowed", "explicitDeny"],
        |q| {
            assert!(q.pass_roles().is_err());
            assert!(q.passed.is_empty());
        },
    );
    assert_eq!(calls, ["iam:PassRole b", "iam:PassRole b"]);
    let calls = check(
        "dlm",
        "CreateLifecyclePolicy",
        br#"{"ExecutionRoleArn":"role"}"#,
        &["explicitDeny"],
        |q| {
            q.pass_roles().unwrap();
            assert!(!q.passed["role"]);
            assert!(q.decision.is_none());
        },
    );
    assert_eq!(calls, ["iam:PassRole role"]);
}

#[test]
fn action_scope_and_missing_resolvers() {
    let calls = check("budgets", "CreateBudget", b"{}", &[], |q| {
        q.authorize("budget").unwrap()
    });
    assert_eq!(calls, ["budgets:ModifyBudget budget"]);
    let calls = check(
        "entityresolution",
        "CreateMatchingWorkflow",
        br#"{"roleArn":"role"}"#,
        &[],
        |q| q.authorize("arn").unwrap(),
    );
    assert_eq!(
        calls,
        [
            "entityresolution:CreateMatchingWorkflow *",
            "iam:PassRole role"
        ]
    );
    let calls = check("securityagent", "BatchGetAgentSpaces", b"{}", &[], |q| {
        assert_eq!(q.authorize("arn").unwrap_err().fault.kind, "unimplemented")
    });
    assert!(calls.is_empty());
}

#[test]
fn dual_identity_and_snapshot() {
    for (decisions, expected) in [
        (["boundaryDeny", "allowed"], "allowed"),
        (["allowed", "explicitDeny"], "explicitDeny"),
        (["implicitDeny", "boundaryDeny"], "implicitDeny"),
    ] {
        let calls = check("account", "GetAlternateContact", b"{}", &decisions, |q| {
            assert_eq!(q.authorize("legacy").is_ok(), expected == "allowed");
            assert_eq!(q.decision.as_deref(), Some(expected));
        });
        assert_eq!(
            calls,
            [
                "account:GetAlternateContact arn:aws:account::account:account",
                "account:GetAlternateContact legacy"
            ]
        );
    }
}

#[test]
fn pcs_requires_verified_parent_and_canonical_child() {
    let calls = check("pcs", "GetQueue", b"{}", &[], |q| {
        let mut parent = Row {
            service: "pcs".into(),
            region: "region".into(),
            kind: "cluster".into(),
            id: "c".into(),
            ..row("arn:aws:pcs:region:account:cluster/c")
        };
        let flat = "arn:aws:pcs:region:account:queue/child";
        assert!(q.target(flat, Some(&parent), None).is_err());
        parent.document = Fields::from([
            ("id".into(), Raw::String(parent.id.clone())),
            ("arn".into(), Raw::String(parent.arn.clone())),
        ]);
        q.target(flat, Some(&parent), None).unwrap();
    });
    assert_eq!(
        calls,
        [
            "pcs:GetQueue arn:aws:pcs:region:account:cluster/c",
            "pcs:GetQueue arn:aws:pcs:region:account:cluster/c/queue/child"
        ]
    );
}

#[test]
fn incident_record_tag_check_follows_automation_roles() {
    let calls=check("ssm-incidents","UpdateResponsePlan",br#"{"arn":"arn:aws:ssm-incidents::account:response-plan/test","actions":[{"ssmAutomation":{"roleArn":"role"}}],"incidentTemplateTags":{"team":"A"}}"#,&["allowed","explicit-deny"],|q|{
 assert_eq!(q.pass_roles().unwrap_err().fault.kind,"denied");
 });
    assert_eq!(
        calls,
        [
            "iam:PassRole role",
            "ssm-incidents:TagResource arn:aws:ssm-incidents::account:incident-record/test/*"
        ]
    );
    assert!(
        check(
            "ssm-incidents",
            "UpdateResponsePlan",
            br#"{"incidentTemplateTags":{}}"#,
            &[],
            |q| q.pass_roles().unwrap()
        )
        .is_empty()
    );
}

#[test]
fn msk_creation_checks_cluster_configuration_and_tags_in_one_snapshot() {
    let mut cluster = row("cluster");
    cluster.tags.insert("team".into(), "local".into());
    cluster.document = crate::raw::json_object(
        br#"{"CurrentBrokerSoftwareInfo":{"ConfigurationArn":"configuration"}}"#,
    )
    .unwrap();
    let calls = check(
        "kafka",
        "CreateCluster",
        b"{}",
        &["allowed", "allowed", "implicitDeny"],
        |auth| {
            let error = auth.msk_create(&cluster).unwrap_err();
            assert_eq!(error.fault.kind, "denied");
            assert_eq!(auth.decision.as_deref(), Some("implicitDeny"));
        },
    );
    assert_eq!(
        calls,
        [
            "snapshot",
            "kafka:CreateCluster cluster",
            "kafka:CreateCluster configuration",
            "kafka:TagResource cluster"
        ]
    );
}

#[test]
fn rtb_links_use_the_modeled_iam_target() {
    for (name, target) in [
        ("CreateLink", "*"),
        ("ListLinks", "*"),
        ("AcceptLink", "link"),
        ("GetLink", "link"),
    ] {
        let calls = check("rtbfabric", name, b"{}", &["implicitDeny"], |auth| {
            let error = auth.authorize("link").unwrap_err();
            assert_eq!(error.fault.kind, "denied");
        });
        assert_eq!(calls, [format!("rtbfabric:{name} {target}")]);
    }
}

#[test]
fn swf_domain_forms_use_one_snapshot_and_denies_win() {
    let calls = check(
        "swf",
        "DescribeDomain",
        br#"{"name":"sample"}"#,
        &["allowed", "explicitDeny"],
        |a| {
            assert!(a.swf_domain("sample").is_err());
            assert_eq!(a.decision.as_deref(), Some("explicitDeny"));
        },
    );
    assert_eq!(calls.len(), 2);
    check(
        "swf",
        "DescribeDomain",
        br#"{"name":"sample"}"#,
        &["implicitDeny", "allowed"],
        |a| a.swf_domain("sample").unwrap(),
    );
    let list = check(
        "swf",
        "ListDomains",
        br#"{"registrationStatus":"REGISTERED"}"#,
        &["implicitDeny", "implicitDeny", "allowed"],
        |a| a.swf_domain("*").unwrap(),
    );
    assert_eq!(list.len(), 3);
    assert!(list[2].ends_with(":domain/*"));
}
