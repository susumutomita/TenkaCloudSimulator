use super::*;

#[tokio::test(start_paused = true)]
async fn original_bound_precedes_clamp_and_admission_checks_expiry() {
    let now = Instant::now();
    let expiry = now + Duration::from_secs(12);
    let root = Context::until(expiry);
    let requested = now + MAX_PASSIVE_LIFETIME;
    let check = |d| deadline(Some(&root), Some(d), now);
    assert_eq!(check(requested), Ok(expiry));
    assert_eq!(
        check(requested + Duration::from_nanos(1)),
        Err(Error::Config)
    );
    assert_eq!(check(now), Err(Error::Deadline));
    assert_eq!(
        deadline(Some(&root), Some(requested), expiry),
        Err(Error::Deadline)
    );
    let lease = root.child(check(now + DEFAULT_BATTLE_LIFETIME).unwrap());
    tokio::time::advance(Duration::from_secs(12)).await;
    assert!(lease.is_cancelled());
    assert_eq!(check(requested), Err(Error::Deadline));
}

#[tokio::test(start_paused = true)]
async fn invalid_inputs_and_cancellation_precedence() {
    let now = Instant::now();
    let root = Context::default();
    let limit = now + DEFAULT_BATTLE_LIFETIME;
    assert_eq!(deadline(None, Some(limit), now), Err(Error::Config));
    assert_eq!(deadline(Some(&root), Some(limit), now), Ok(limit));
    root.cancel();
    assert_eq!(deadline(Some(&root), None, now), Err(Error::Config));
    assert_eq!(deadline(Some(&root), Some(now), now), Err(Error::Cancelled));
}
