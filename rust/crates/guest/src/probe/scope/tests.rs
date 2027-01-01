#![allow(
    clippy::disallowed_methods,
    reason = "synthetic finite caller lifetimes"
)]
use super::*;
use std::time::{Duration, Instant};

#[test]
fn immutable_registration_and_idempotent_concurrent_bind() {
    let scope = fixture();
    let alias = scope.registry.clone();
    let mut services = scope.services();
    assert_eq!(services[0].name, "health");
    services.reverse();
    std::thread::scope(|s| {
        for _ in 0..16 {
            s.spawn(|| {
                let other = alias.bind(scope.binding(), &services).unwrap();
                assert!(Arc::ptr_eq(&other.seal, &scope.seal));
            });
        }
    });
    services[0].path = "/healthz".into();
    assert!(matches!(
        alias.bind(scope.binding(), &services),
        Err(Error::Binding)
    ));
    let mut other = scope.binding();
    other.owner[0] = 9;
    assert!(matches!(
        alias.bind(other, &scope.services()),
        Err(Error::Binding)
    ));
    assert_eq!(scope.service("web").unwrap().path, "/");
}
#[test]
fn validation_before_retention() {
    let s = fixture();
    let reg = &s.registry;
    for name in ["", "bad/name", "é", "x y", &"a".repeat(65)] {
        assert!(!valid_name(name));
    }
    assert!(valid_name(&"A-0_".repeat(16)));
    let web = s.service("web").unwrap().clone();
    for bad in [
        vec![],
        vec![web.clone(); 9],
        vec![web.clone(); 2],
        vec![Service {
            port: 81,
            ..web.clone()
        }],
        vec![Service {
            path: "/other".into(),
            ..web.clone()
        }],
    ] {
        assert!(matches!(reg.bind(s.binding(), &bad), Err(Error::Config)));
    }
    assert!(matches!(
        reg.bind(Binding::default(), &s.services()),
        Err(Error::Config)
    ));
    assert!(matches!(s.start(None, [1; 16], "web"), Err(Error::Config)));
    assert!(matches!(
        s.start(Some(Deadline::Monotonic(Instant::now())), [1; 16], "web"),
        Err(Error::Deadline)
    ));
    assert!(s.snapshot([1; 16]).unwrap().is_none());
}
#[test]
fn immutable_target_ownership_and_discovery() {
    let s = fixture();
    let deadline = || Some(Deadline::Monotonic(Instant::now() + Duration::from_secs(2)));
    let first = s.start(deadline(), [1; 16], "web").unwrap();
    let duplicate = s.start(None, [1; 16], "web").unwrap();
    assert!(first.same(&duplicate));
    assert!(matches!(
        s.start(deadline(), [1; 16], "health"),
        Err(Error::Binding)
    ));
    assert!(s.registry.lookup([1; 16]).is_none());
    let ctx = crate::qga::Context::default();
    assert!(matches!(
        s.registry.start(&ctx, [1; 16], 80, "/"),
        Err(Error::Binding)
    ));
    s.registry.start(&ctx, [2; 16], 80, "/").unwrap();
    assert!(s.snapshot([2; 16]).unwrap().is_none());
    assert!(matches!(
        s.start(deadline(), [2; 16], "web"),
        Err(Error::Binding)
    ));
    assert!(s.wire_snapshot([3; 16]).unwrap().is_none());
}
