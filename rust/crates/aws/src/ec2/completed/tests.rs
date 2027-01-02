use super::*;
mod fixture;
use fixture::*;

#[test]
fn both_public_and_private_require_the_original_ready_stack() {
    for public in [false, true] {
        let mut f = fixture(public);
        f.verify().unwrap();
        for (sql, restore) in [
            (
                "UPDATE aws_cfn_stacks SET document=replace(document,'CREATE_COMPLETE','CREATE_IN_PROGRESS')",
                "UPDATE aws_cfn_stacks SET document=replace(document,'CREATE_IN_PROGRESS','CREATE_COMPLETE')",
            ),
            (
                "UPDATE aws_cfn_ownership SET namespace='other'",
                "UPDATE aws_cfn_ownership SET namespace='ec2-instance:us-east-1'",
            ),
            (
                "UPDATE aws_ec2_instance_runtime SET state='launch_pending'",
                "UPDATE aws_ec2_instance_runtime SET state='ready'",
            ),
            (
                "UPDATE aws_ec2_instance_runtime SET plan=plan || '!'",
                "UPDATE aws_ec2_instance_runtime SET plan=substr(plan,1,length(plan)-1)",
            ),
            (
                "UPDATE aws_ec2_guest_leases SET lease='different'",
                "UPDATE aws_ec2_guest_leases SET lease='active'",
            ),
            (
                "UPDATE aws_cfn_stacks SET document=replace(document,'Machine','Other')",
                "UPDATE aws_cfn_stacks SET document=replace(document,'Other','Machine')",
            ),
            (
                "UPDATE aws_cfn_stacks SET document=json_insert(document,'$.Resources[#]',json_extract(document,'$.Resources[0]'))",
                "UPDATE aws_cfn_stacks SET document=json_remove(document,'$.Resources[1]')",
            ),
        ] {
            f.change(sql);
            assert!(f.verify().is_err(), "{sql}");
            f.change(restore);
            f.verify().unwrap();
        }
        let alias = Arc::new(());
        f.attempt_runtime = alias;
        assert!(f.verify().is_err());
        f.attempt_runtime = f.runtime.clone();
        f.revoked = true;
        assert!(f.verify().is_err());
        f.revoked = false;
        f.verify().unwrap();
        f.ctx.cancel();
        assert!(f.verify().is_err());
    }
}

#[tokio::test]
async fn retained_nic_survives_ingress_removal_but_never_stale_generation() {
    let f = fixture(false);
    f.verify().unwrap();
    let actor = f.registry.actor("us-east-1", "stack");
    actor
        .revoke_ingress(&f.ctx, |scopes| {
            assert_eq!(scopes.len(), 1);
            let mut s = f.snapshot.lock().unwrap();
            s.seal = "b".repeat(64);
            s.ingress.clear();
            Ok(((), vec![s.clone()]))
        })
        .await
        .unwrap();
    assert!(f.source.nic.config.nic.service_ports.contains(&22));
    f.verify().unwrap();
    f.snapshot.lock().unwrap().seal = "c".repeat(64);
    assert!(f.verify().is_err());
    f.snapshot.lock().unwrap().seal = "b".repeat(64);
    f.snapshot.lock().unwrap().vpc_id = "other".into();
    assert!(f.verify().is_err());
}

#[test]
fn check_uses_retained_peer_under_fence_and_rechecks_liveness() {
    let f = fixture(true);
    let mut seen = false;
    let result = verify(
        &f.ctx,
        &f.db,
        &f.source,
        &f,
        Some(&mut |owner, snapshot, peer| {
            assert_eq!(owner.instance, f.plan.data().instance_id);
            assert_eq!(peer, Ipv4Addr::new(10, 0, 1, 4));
            assert!(snapshot.public_route);
            assert!(f.db.try_lock().is_ok());
            seen = true;
            f.source.network.close();
            Ok(())
        }),
    );
    assert!(seen && result.is_err());
}

#[test]
fn a_different_receipt_or_backend_and_changed_nic_fail_closed() {
    let mut f = fixture(false);
    let alias = Arc::new((*f.source).clone());
    assert!(verify(&f.ctx, &f.db, &alias, &f, None).is_err());
    let saved = f.network.clone();
    f.network = Arc::new(f.registry.actor("us-east-1", "stack").isolated(|| {}));
    assert!(f.verify().is_err());
    f.network = saved;
    f.verify().unwrap();
    Arc::make_mut(&mut f.source).nic.binding.backend_incarnation = [8; 32];
    assert!(f.verify().is_err());
}

#[test]
fn policy_generation_and_completion_of_live_lookup_are_mandatory() {
    struct NoAttempt;
    impl Live<Source> for NoAttempt {
        type Runtime = ();
        fn with_attempt(
            &self,
            _: &Owner,
            _: impl FnOnce(Retained<'_, Self::Runtime, Source>) -> Result<()>,
        ) -> Result<()> {
            Ok(())
        }
    }
    let mut f = fixture(true);
    assert!(verify(&f.ctx, &f.db, &f.source, &NoAttempt, None).is_err());
    f.verify().unwrap();
    Arc::make_mut(&mut f.source).issued.policy_generation = "0".repeat(64);
    assert!(
        verify(
            &f.ctx,
            &f.db,
            &f.source,
            &f,
            Some(&mut |_, _, _| panic!("stale policy reached peer check"))
        )
        .is_err()
    );
}
