use super::*;
use crate::{
    Route,
    authorize::{Checks, Policy},
    dispatch::Context,
    generate::{Entropy, Environment},
};
use serde_json::json;

struct Fixed;
impl Entropy for Fixed {
    fn fill(&mut self, bytes: &mut [u8]) -> anyhow::Result<()> {
        bytes.fill(0);
        Ok(())
    }
}
impl Policy for Fixed {
    fn decide(&mut self, _: &str, _: &str, _: &str) -> std::result::Result<String, Failure> {
        panic!("unexpected IAM check")
    }
}

fn run(
    model: &str,
    name: &str,
    input: &[u8],
    test: impl FnOnce(&mut Lookup<'_, '_, '_, '_>, &Value),
) {
    let service = crate::load(model).unwrap();
    let Route::Declared { spec, .. } = service.route(name) else {
        panic!("missing operation")
    };
    let resource = service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == spec["Resource"])
        .unwrap();
    let call = Context {
        service: &service,
        name,
        spec,
        request: &http::Request::new(vec![]),
        principal: "caller",
        endpoint: "region",
        region: "region".into(),
        caller_region: "region".into(),
        request_id: "rid",
    };
    let input = crate::raw::json_object(input).unwrap();
    let mut policy = Fixed;
    let mut auth = Checks::new(&call, &input, "account", &mut policy);
    let mut env = Environment {
        region: "region",
        account: "account",
        principal: "caller",
        now: time::OffsetDateTime::UNIX_EPOCH,
        entropy: &mut Fixed,
    };
    let db = store::testing::db();
    test(
        &mut Lookup {
            rds: Default::default(),
            call: &call,
            input: &input,
            env: &mut env,
            auth: &mut auth,
            db: &db,
            owner: None,
            ancestor: None,
        },
        resource,
    );
}

fn string(s: &str) -> Raw {
    Raw::String(s.into())
}
const NOW: &str = "1970-01-01T00:00:00Z";

#[test]
fn defaults_preserve_supplied_but_server_generators_win() {
    run("rds","CreateDBInstance",br#"{"DBInstanceIdentifier":"db","EnableIAMDatabaseAuthentication":true,"Tags":[{"Key":"k","Value":"v"}]}"#,|q,res|{
 let mut res=res.clone();
 res["Generate"]["DBInstanceIdentifier"]=json!("other");
 res["Generate"]["IAMDatabaseAuthenticationEnabled"]=json!("$name");
 res["Generate"]["DBInstanceArn"]=json!("not-an-arn");
 let (r,p)=create(q,&res,0).unwrap();
 assert!(p.is_none());
 assert_eq!(r.document["DBInstanceIdentifier"],string("db"));
 assert_eq!(r.document["IAMDatabaseAuthenticationEnabled"],Raw::Bool(true));
 assert_eq!(r.document["DBInstanceArn"],string("arn:aws:rds:region:account:db:db"));
 assert_eq!(r.document["InstanceCreateTime"],string(NOW));
 assert_eq!(r.tags["k"],"v");
 assert!(!r.document.contains_key("Tags"));
 });
    run(
        "qbusiness",
        "CreateApplication",
        br#"{"clientToken":"once","status":"input","createdAt":"input"}"#,
        |q, res| {
            let (r, _) = create(q, res, 0).unwrap();
            assert!(!r.document.contains_key("clientToken"));
            assert_eq!(r.document["status"], string("input"));
            assert_eq!(r.document["createdAt"], string(NOW));
            assert_eq!(r.document["applicationId"], string(&r.id));
        },
    );
}

#[test]
fn ecs_revision_and_flattened_budget() {
    run(
        "ecs",
        "RegisterTaskDefinition",
        br#"{"family":"task"}"#,
        |q, res| {
            let (r, _) = create(q, res, 7).unwrap();
            assert_eq!(r.id, r.arn);
            assert_eq!(r.arn, "arn:aws:ecs:region:account:task-definition/task:7");
            assert_eq!(r.document["revision"], Raw::Number("7".into()));
        },
    );
    run(
        "budgets",
        "CreateBudget",
        br#"{"Budget":{"BudgetName":"b"},"AccountId":"account"}"#,
        |q, res| {
            let (r, _) = create(q, res, 0).unwrap();
            assert_eq!(r.name, "b");
            assert!(!r.document.contains_key("Budget"));
            assert!(!r.document.contains_key("AccountId"));
        },
    );
}

#[test]
fn replace_clears_or_resets_and_updates_timestamp() {
    run(
        "sesv2",
        "UpdateContactList",
        br#"{"ContactListName":"book"}"#,
        |q, res| {
            let mut res = res.clone();
            res["Generate"]["Description"] = json!("default");
            let row = Row {
                document: crate::raw::json_object(
                    br#"{"Topics":[],"Description":"old","CreatedTimestamp":"earlier"}"#,
                )
                .unwrap(),
                ..Row::default()
            };
            let candidate = update(q, &res, row, None).unwrap();
            assert!(!candidate.document.contains_key("Topics"));
            assert_eq!(candidate.document["Description"], string("default"));
            assert_eq!(candidate.document["CreatedTimestamp"], string("earlier"));
            assert_eq!(candidate.document["LastUpdatedTimestamp"], string(NOW));
        },
    );
}

#[test]
fn inactive_callbacks_and_missing_identity_refuse() {
    run("securityagent", "CreateApplication", b"{}", |q, res| {
        let Error::Modeled(e) = create(q, res, 0).unwrap_err() else {
            panic!()
        };
        assert_eq!(e.fault.kind, "unimplemented");
    });
    run("ecs", "RegisterTaskDefinition", b"{}", |q, res| {
        let Error::Modeled(e) = create(q, res, 0).unwrap_err() else {
            panic!()
        };
        assert_eq!(
            e.fault.message,
            "A name is required to identify this resource."
        );
    });
}

#[test]
fn touch_and_set_override_the_old_document() {
    run("appfabric", "ConnectAppAuthorization", b"{}", |q, res| {
        let old = Row {
            document: crate::raw::json_object(
                br#"{"status":"PendingConnect","updatedAt":"previous"}"#,
            )
            .unwrap(),
            ..Row::default()
        };
        let changed = update(q, res, old, None).unwrap();
        assert_eq!(changed.document["status"], string("Connected"));
        assert_eq!(changed.document["updatedAt"], string(NOW));
    });
}

#[test]
fn stale_token_precedes_member_validation_and_success_rotates() {
    let previous = || Row {
        document: Fields::from([("Version".into(), string("before"))]),
        ..Row::default()
    };
    run(
        "kinesisvideo",
        "UpdateStream",
        br#"{"CurrentVersion":"other","Unexpected":true}"#,
        |q, res| {
            let Error::Modeled(e) = update(q, res, previous(), None).unwrap_err() else {
                panic!()
            };
            assert_eq!(e.fault.kind, "stale");
        },
    );
    run(
        "kinesisvideo",
        "UpdateStream",
        br#"{"CurrentVersion":"before","DeviceName":"new"}"#,
        |q, res| {
            let changed = update(q, res, previous(), None).unwrap();
            assert_eq!(changed.document["DeviceName"], string("new"));
            assert_eq!(changed.document["Version"], string("00000000000000000000"));
        },
    );
}
