use super::*;

#[test]
fn absent_service_answers_both_registered_routes_before_method_checks() {
    for path in [
        ROOT,
        CHANNEL,
        "/_simulator/v1/%63loudshell",
        "/_simulator/v1/cloudshell?x=1",
    ] {
        for method in ["GET", "POST", "DELETE", "PUT"] {
            let req = Request::builder()
                .method(method)
                .uri(path)
                .body(vec![])
                .unwrap();
            let reply = unavailable(&req).unwrap();
            assert_eq!(reply.status(), 501);
            assert_eq!(reply.headers()["content-type"], "text/plain; charset=utf-8");
            assert_eq!(
                reply.body(),
                b"CloudShell needs a virtual machine. Start the simulator with a battle bundle.\n"
            );
        }
    }
    for path in [
        "/_simulator/v1/cloudshell/",
        "/_simulator/v1/cloudshell%2Fchannel",
        "/_simulator/v1/cloudshells",
        "/_simulator/v1/cloudshell/channel/x",
    ] {
        assert!(unavailable(&Request::get(path).body(vec![]).unwrap()).is_none());
    }
}

#[test]
fn console_scope_only_admits_unsigned_same_page_actions() {
    use tenka_sim_rules::handoff::{Route, Scope, Target};
    for target in [
        Target::CloudShell(true),
        Target::ParameterName("/clue".into()),
        Target::InstanceId("i-12345678".into()),
    ] {
        let scope = Scope {
            region: "us-east-1".into(),
            target,
        };
        let allowed = |method, path, origin, query, signed| {
            scope.allows(Route {
                method,
                path,
                query,
                signed,
                origin,
                duplicate: false,
                service: &[],
                content: &[],
                target: &[],
                region: &[],
                credentials: false,
            })
        };
        assert!(allowed("GET", ROOT, false, false, false));
        for (method, path) in [("POST", ROOT), ("DELETE", ROOT), ("GET", CHANNEL)] {
            assert!(allowed(method, path, true, false, false));
            assert!(!allowed(method, path, false, false, false));
            assert!(!allowed(method, path, true, true, false));
            assert!(!allowed(method, path, true, false, true));
        }
        assert!(!allowed("POST", CHANNEL, true, false, false));
        assert!(!allowed(
            "GET",
            "/_simulator/v1/%63loudshell",
            true,
            false,
            false
        ));
    }
}

#[cfg(all(
    feature = "aws-ssm",
    feature = "vm",
    any(target_os = "linux", target_os = "macos")
))]
mod enabled {
    use super::super::configured::*;
    use super::*;
    use serde_json::json;
    use tenka_sim_aws::cloudshell::{Error, Status};

    #[test]
    fn control_methods_and_status_json_match_console_contract() {
        for (method, expected) in [
            ("GET", Operation::Status),
            ("POST", Operation::Open),
            ("DELETE", Operation::Stop),
        ] {
            let mut req = Request::builder()
                .method(method)
                .uri(ROOT)
                .body(vec![])
                .unwrap();
            let reply = route(
                &mut req,
                |op| {
                    assert_eq!(op, expected);
                    Ok(Status {
                        environment_id: "env".into(),
                        region: "us-east-1".into(),
                        status: "RUNNING".into(),
                        reason: String::new(),
                        signed_in: true,
                    })
                },
                |_| unreachable!(),
            )
            .unwrap();
            assert_eq!(reply.status(), 200);
            assert_eq!(reply.headers()["content-type"], "application/json");
            assert_eq!(
                reply.body(),
                br#"{"EnvironmentId":"env","Region":"us-east-1","Status":"RUNNING","SignedIn":true}
"#
            );
        }
        let mut req = Request::put(ROOT).body(vec![]).unwrap();
        let reply = route(&mut req, |_| unreachable!(), |_| unreachable!()).unwrap();
        assert_eq!(reply.status(), 405);
        assert_eq!(reply.headers()["allow"], "GET, POST, DELETE");
        assert!(reply.body().is_empty());
    }

    #[test]
    fn failures_keep_their_code_and_do_not_expose_internal_details() {
        for (failure, status, message) in [
            (
                Error::Busy,
                423,
                "CloudShell is open with another role or in another region. Close its page, then try again.",
            ),
            (
                Error::Visit,
                403,
                "a console sign-in of a participant is required",
            ),
            (
                Error::Denied("missing cloudshell:CreateEnvironment".into()),
                403,
                "missing cloudshell:CreateEnvironment",
            ),
            (Error::NotRunning, 409, "CloudShell is unavailable"),
        ] {
            let mut req = Request::post(ROOT).body(vec![]).unwrap();
            let reply = route(&mut req, |_| Err(failure), |_| unreachable!()).unwrap();
            assert_eq!(reply.status(), status);
            assert_eq!(reply.body(), format!("{message}\n").as_bytes());
        }
    }

    #[test]
    fn validated_upgrade_precedes_opening_and_peer_selection() {
        let valid = || {
            Request::get(CHANNEL)
                .header("origin", "http://localhost")
                .header("connection", "Upgrade")
                .header("upgrade", "websocket")
                .header("sec-websocket-key", "dGhlIHNhbXBsZSBub25jZQ==")
                .header("sec-websocket-version", "13")
                .body(vec![])
                .unwrap()
        };
        let reply = route(
            &mut valid(),
            |_| unreachable!(),
            |_| Response::builder().status(101).body(vec![]).unwrap(),
        )
        .unwrap();
        assert_eq!(reply.status(), 101);
        for name in [
            "origin",
            "connection",
            "sec-websocket-key",
            "sec-websocket-version",
        ] {
            let mut req = valid();
            req.headers_mut().remove(name);
            let reply = route(&mut req, |_| unreachable!(), |_| unreachable!()).unwrap();
            assert_eq!(reply.status(), 400);
            assert_eq!(reply.body(), b"Unsupported terminal upgrade\n");
        }
        let mut req = valid();
        req.headers_mut()
            .append("origin", "http://localhost".parse().unwrap());
        assert_eq!(
            route(&mut req, |_| unreachable!(), |_| unreachable!())
                .unwrap()
                .status(),
            400
        );
        let mut req = valid();
        req.headers_mut()
            .insert("sec-websocket-protocol", "other".parse().unwrap());
        assert_eq!(
            route(&mut req, |_| unreachable!(), |_| unreachable!())
                .unwrap()
                .body(),
            b"Unsupported terminal subprotocol\n"
        );
        for (token, rows, cols, ok) in [
            ("", 0, 80, false),
            ("", 24, 0, false),
            ("", 1, 1, true),
            ("", 300, 500, true),
            ("", 301, 80, false),
            ("", 24, 501, false),
            ("unused", 24, 80, false),
        ] {
            assert_eq!(valid_opening(token, rows, cols), ok);
        }
    }

    #[test]
    fn capability_requires_both_authenticated_handoff_and_runtime() {
        let mut c = json!({"services":{}});
        advertise(&mut c);
        assert_eq!(c, json!({"services":{}}));
        c["consoleHandoff"] = json!({"version":1,"services":["ssm-parameter","ec2-instance"]});
        advertise(&mut c);
        assert_eq!(
            c["consoleHandoff"]["services"],
            json!(["ssm-parameter", "ec2-instance", "cloudshell"])
        );
        assert_eq!(c["services"], json!({}));
        c["consoleScope"] = json!({"region":"us-east-1","cloudShell":true});
        advertise(&mut c);
        assert_eq!(c["services"]["cloudshell"], json!({"console":true}));
        assert_eq!(c["consoleHandoff"]["services"].as_array().unwrap().len(), 3);
    }
}
