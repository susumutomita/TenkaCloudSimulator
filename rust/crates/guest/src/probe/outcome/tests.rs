use super::*;
use std::cell::Cell;

#[derive(Default)]
struct State {
    revoked: Cell<bool>,
    closed: Cell<bool>,
    cancelled: Cell<bool>,
}
fn check(flag: &Cell<bool>, code: Error) -> Result<(), Error> {
    if flag.get() { Err(code) } else { Ok(()) }
}
impl Gate for State {
    fn shared(&self) -> Result<(), Error> {
        check(&self.closed, Error::Closed)
    }
    fn owner(&self) -> Result<(), Error> {
        check(&self.revoked, Error::Closed)
    }
    fn child(&self) -> Result<(), Error> {
        check(&self.cancelled, Error::Cancelled)
    }
    fn revoke(&self) {
        self.revoked.set(true)
    }
}

#[test]
fn cancellation_windows() {
    for before in [true, false] {
        for mode in [
            "exact",
            "wrap",
            "swallow",
            "independent",
            "twice",
            "shared",
            "owner",
            "generic",
            "write",
            "observation",
            "apply error",
        ] {
            let s = State::default();
            let kind = match mode {
                "generic" => Kind::Inbound,
                "write" => Kind::Outbound,
                "observation" => Kind::Observation,
                _ => Kind::LocalInjection,
            };
            let applied = Cell::new(false);
            let result = transaction(
                &s,
                kind,
                |callback| {
                    s.cancelled.set(before);
                    let result = callback();
                    match mode {
                        "wrap" => Err(Failure::new(Error::Cancelled)),
                        "swallow" => Ok(()),
                        "independent" => Err(Failure::new(Error::Io)),
                        "twice" => callback(),
                        "owner" => {
                            s.revoke();
                            result
                        }
                        "shared" => {
                            s.closed.set(true);
                            result
                        }
                        _ => result,
                    }
                },
                || {
                    applied.set(true);
                    s.cancelled.set(true);
                    if mode == "apply error" {
                        Err(Error::Io)
                    } else {
                        Ok(())
                    }
                },
            );
            assert!(result.is_err(), "{mode}");
            assert_eq!(applied.get(), !before);
            assert_eq!(
                s.revoked.get(),
                !(mode == "exact" || before && mode == "apply error"),
                "{mode} {before}"
            );
        }
    }
}
#[test]
fn after_success_and_stale_error() {
    let s = State::default();
    let local = Kind::LocalInjection;
    let e = transaction(
        &s,
        local,
        |f| {
            f()?;
            s.cancelled.set(true);
            Ok(())
        },
        || Ok(()),
    )
    .unwrap_err();
    assert!(e.contains(Error::Cancelled));
    assert!(!s.revoked.get());
    s.cancelled.set(false);
    let mut old = None;
    for repeated in [false, true] {
        s.cancelled.set(false);
        assert!(
            transaction(
                &s,
                local,
                |f| {
                    let err = f().unwrap_err();
                    Err(old.replace(err.clone()).unwrap_or(err))
                },
                || {
                    s.cancelled.set(true);
                    Ok(())
                }
            )
            .is_err()
        );
        assert_eq!(s.revoked.get(), repeated);
    }
}
#[test]
fn admission_omission_and_unwind() {
    let s = State::default();
    let kind = Kind::LocalInjection;
    assert!(
        transaction(
            &s,
            kind,
            |_| Err(Failure::new(Error::Io)),
            || unreachable!()
        )
        .is_err()
    );
    assert!(!s.revoked.get());
    assert!(transaction(&s, kind, |_| Ok(()), || unreachable!()).is_err());
    assert!(s.revoked.get());
    let s = State::default();
    let err = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
        transaction(&s, kind, |f| f(), || panic!("apply"))
    }));
    assert!(err.is_err() && s.revoked.get());
}

#[test]
fn invalid_callbacks_are_distinct_from_closure() {
    let s = State::default();
    let e = transaction(
        &s,
        Kind::LocalInjection,
        |callback| {
            callback()?;
            callback()
        },
        || Ok(()),
    )
    .unwrap_err();
    assert_eq!(e.causes(), &[Error::OwnedSession]);
    assert!(s.revoked.get());
}

#[test]
fn success_and_shared_admission() {
    let s = State::default();
    transaction(&s, Kind::LocalInjection, |f| f(), || Ok(())).unwrap();
    s.closed.set(true);
    let e = transaction(
        &s,
        Kind::LocalInjection,
        |_| unreachable!(),
        || unreachable!(),
    )
    .unwrap_err();
    assert_eq!(e.causes(), &[Error::Closed]);
    assert!(!s.revoked.get());
}
