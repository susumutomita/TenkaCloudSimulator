//! Amplify stores configuration only. Auto-created branches inherit the same limits.
use crate::{
    Service,
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
use serde_json::Value;

pub(super) fn handles(service: &Service, name: &str, spec: &Value) -> bool {
    if service.definition().model != "amplify" || spec["Kind"] != "create" {
        return false;
    }
    let (resource, check) = match name {
        "CreateApp" => ("app", "amplify.CreateApp.check"),
        "CreateBranch" => ("branch", "amplify.CreateBranch.check"),
        _ => return false,
    };
    spec["Resource"] == resource
        && spec["Check"] == check
        && spec.as_object().is_some_and(|fields| {
            fields
                .iter()
                .all(|(key, value)| key == "Check" || !service.is_callback(value))
        })
}

pub(super) fn validate(mut input: &Fields) -> Result<(), Failure> {
    let message = loop {
        if input.contains_key("basicAuthCredentials") {
            break "Basic-auth credentials are not stored by the simulator.";
        }
        if input.get("enableBasicAuth") == Some(&Raw::Bool(true)) {
            break "Basic authentication requires hosting, which the simulator does not provide.";
        }
        match input.get("autoBranchCreationConfig") {
            Some(Raw::Object(nested)) => input = nested,
            _ => return Ok(()),
        }
    };
    Err(Failure {
        fault: Fault::invalid(message),
        code: Some("BadRequestException".into()),
        fields: Fields::new(),
    })
}

#[cfg(all(test, any(feature = "all-services", feature = "service-amplify")))]
#[test]
fn create_app_and_branch_preserve_configuration() {
    use super::{Entropy, Policy, Tables, store};
    use crate::{dispatch::Dispatcher, route::Index};
    use serde_json::json;

    struct Fixture;
    impl Entropy for Fixture {
        fn fill(&mut self, bytes: &mut [u8]) -> anyhow::Result<()> {
            bytes.fill(1);
            Ok(())
        }
    }
    impl Policy for Fixture {
        fn decide(&mut self, _: &str, action: &str, _: &str) -> Result<String, Failure> {
            assert!(matches!(
                action,
                "amplify:CreateApp" | "amplify:CreateBranch"
            ));
            Ok("allowed".into())
        }
    }

    let index = Index::new(vec![crate::load("amplify").unwrap()]).unwrap();
    let dispatcher = Dispatcher {
        index: &index,
        regions: &["us-east-1".into()],
        default_principal: "user",
    };
    let db = store::testing::db();
    let create = |path: &str, input: Value| {
        let request = http::Request::post(path)
            .header("x-simulator-service", "amplify")
            .header("content-type", "application/json")
            .body(serde_json::to_vec(&input).unwrap())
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
                now: time::OffsetDateTime::UNIX_EPOCH,
                entropy: &mut Fixture,
                policy: &mut Fixture,
                audit: &mut |_, _| {},
            },
        );
        assert_eq!(
            response.status(),
            200,
            "{path}: {:?}",
            String::from_utf8_lossy(response.body())
        );
        serde_json::from_slice::<Value>(response.body()).unwrap()
    };
    let app = create(
        "/apps",
        json!({"name":"site","autoBranchCreationConfig":{"stage":"BETA","enableBasicAuth":false}}),
    );
    let id = app["app"]["appId"].as_str().unwrap();
    assert_eq!(app["app"]["autoBranchCreationConfig"]["stage"], "BETA");
    let branch = create(
        &format!("/apps/{id}/branches"),
        json!({"branchName":"main","displayName":"Main","stage":"PRODUCTION"}),
    );
    let arn = branch["branch"]["branchArn"].as_str().unwrap();
    let row = store::read::find_arn(&db, "amplify", arn).unwrap();
    assert_eq!(row.parent, id);
    assert_eq!(row.document["displayName"], Raw::String("Main".into()));
    assert_eq!(row.document["stage"], Raw::String("PRODUCTION".into()));
}
