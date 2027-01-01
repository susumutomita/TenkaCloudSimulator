use super::*;

const REGION: &str = "us-east-1";
const VOL: &str = "vol-00000001";
const SNAP: &str = "snap-00000001";
fn request() -> Volume {
    Volume {
        id: VOL.into(),
        zone: "us-east-1a".into(),
        size_gib: 50,
        region: REGION.into(),
        ..Default::default()
    }
}
fn shot() -> Snapshot {
    Snapshot {
        id: SNAP.into(),
        volume_id: VOL.into(),
        region: REGION.into(),
        ..Default::default()
    }
}

#[test]
fn replay_uses_pre_default_request_and_returns_current_volume() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    assert_eq!(
        encode(&request()),
        r#"{"Zone":"us-east-1a","Type":"","SizeGiB":50,"Lineage":"","Created":"0001-01-01T00:00:00Z","Tags":{}}"#
    );
    let v = create_volume(&tx, 120, request(), "token")?;
    assert_eq!(v.performance_iops(), 150);
    assert_eq!(v.created, "1970-01-01T00:00:00.12Z");
    assert_eq!(ec2_time(&v.created)?, "1970-01-01T00:00:00.120Z");
    let (before, after) = modify_volume(
        &tx,
        200,
        REGION,
        VOL,
        Change {
            kind: "gp3".into(),
            ..Default::default()
        },
    )?;
    assert_eq!((after.iops, after.throughput), (3000, 125));
    assert_eq!(
        after.modified.as_ref().unwrap().iops,
        before.performance_iops()
    );
    let mut retry = request();
    retry.id = "vol-00000002".into();
    let replay = create_volume(&tx, 300, retry.clone(), "token")?;
    assert_eq!(encode(&replay), encode(&after));
    assert_eq!(replay.id, VOL);
    retry.kind = "gp2".into();
    assert_eq!(
        create_volume(&tx, 300, retry, "token").unwrap_err().0,
        "IdempotentParameterMismatch"
    );
    for rejected in [
        Change {
            size_gib: 49,
            ..Default::default()
        },
        Change {
            iops: 25001,
            ..Default::default()
        },
        Change {
            throughput: 751,
            ..Default::default()
        },
    ] {
        assert_eq!(
            modify_volume(&tx, 300, REGION, VOL, rejected)
                .unwrap_err()
                .0,
            "InvalidParameterValue"
        );
    }
    assert_eq!(encode(&volumes(&tx, REGION)?[0]), encode(&after));
    Ok(())
}

#[test]
fn shared_blocks_survive_source_deletion_and_follow_lineage() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    create_volume(&tx, 10, request(), "")?;
    tx.execute(
        "INSERT INTO aws_ebs_blocks VALUES(zeroblob(32),zeroblob(?))",
        [BLOCK_BYTES],
    )?;
    tx.execute(
        "INSERT INTO aws_ebs_block_map VALUES(?,1,zeroblob(32),1)",
        [VOL],
    )?;
    let original = snapshot_volume(&tx, 20, shot())?;
    assert_eq!(original.blocks, 1);
    delete(&tx, 30, "volume", REGION, VOL)?;
    let second = copy_snapshot(
        &tx,
        40,
        Snapshot {
            id: "snap-00000002".into(),
            ..shot()
        },
        REGION,
        SNAP,
    )?;
    assert_eq!(second.lineage, VOL);
    let cross = copy_snapshot(
        &tx,
        50,
        Snapshot {
            id: "snap-00000003".into(),
            region: "us-west-2".into(),
            ..shot()
        },
        REGION,
        SNAP,
    )?;
    assert_eq!(cross.lineage, cross.id);
    assert_eq!(cross.volume_id, "vol-ffffffff");
    assert_eq!(snapshots(&tx, REGION, 60)?.len(), 2);
    let restored = create_volume(
        &tx,
        70,
        Volume {
            size_gib: 0,
            snapshot_id: SNAP.into(),
            ..request()
        },
        "",
    )?;
    assert_eq!(restored.size_gib, 50);
    for s in [original, second, cross] {
        delete(&tx, 80, "snapshot", &s.region, &s.id)?;
    }
    assert_eq!(count_blocks(&tx, VOL)?, 1);
    delete(&tx, 90, "volume", REGION, VOL)?;
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_ebs_blocks", [], |r| r
            .get::<_, i64>(0))?,
        0
    );
    Ok(())
}

#[test]
fn locked_archived_and_temporarily_restored_snapshots() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    create_volume(&tx, 0, request(), "")?;
    let mut s = snapshot_volume(&tx, 100, shot())?;
    s.lock = Some(protection::Lock {
        mode: "compliance".into(),
        created: stamp(0)?,
        days: 1,
        cool_off_end: stamp(500)?,
        ..Default::default()
    });
    s.tiering = Some(protection::Tiering {
        operation: "temporary-restore".into(),
        until: stamp(1000)?,
        ..Default::default()
    });
    update(&tx, SNAP, &s)?;
    assert_eq!(
        usable(&tx, REGION, SNAP, 499)?.lock_state,
        "compliance-cooloff"
    );
    assert_eq!(usable(&tx, REGION, SNAP, 500)?.lock_state, "compliance");
    assert_eq!(
        usable(&tx, REGION, SNAP, 1000).unwrap_err().0,
        "IncorrectState"
    );
    assert_eq!(
        delete(&tx, 86_400_099, "snapshot", REGION, SNAP)
            .unwrap_err()
            .0,
        "IncorrectState"
    );
    delete(&tx, 86_400_100, "snapshot", REGION, SNAP)?;
    Ok(())
}

#[test]
fn retained_volumes_release_tokens_and_remain_taggable_until_expiry() -> Result<()> {
    let mut db = crate::schema::test_db().unwrap();
    let tx = db.transaction()?;
    let mut v = request();
    v.tags.insert("Team".into(), "A".into());
    create_volume(&tx, 0, v, "t")?;
    let rule = serde_json::json!({"ResourceType":"EBS_VOLUME","RetentionPeriod":{"RetentionPeriodValue":2},"ResourceTags":[{"ResourceTagKey":"Team","ResourceTagValue":"A"}]});
    tx.execute("INSERT INTO aws_catalog_resources VALUES('rbin',?,'rule','','rule','name','arn',?,'{}',1,1)",params![REGION,encode(&rule)])?;
    delete(&tx, 100, "volume", REGION, VOL)?;
    assert!(volumes(&tx, REGION)?.is_empty());
    create_volume(
        &tx,
        150,
        Volume {
            id: "vol-00000002".into(),
            ..request()
        },
        "t",
    )?;
    let exit = 2 * 86_400_000 + 100;
    change_tags(&tx, "volume", REGION, VOL, exit - 1, |tags| tags.clear())?;
    assert_eq!(
        change_tags(&tx, "volume", REGION, VOL, exit, |_| {})
            .unwrap_err()
            .0,
        "InvalidVolume.NotFound"
    );
    delete(&tx, exit, "volume", REGION, "vol-00000002")?;
    assert_eq!(
        tx.query_row("SELECT count(*) FROM aws_ebs_resources", [], |r| r
            .get::<_, i64>(0))?,
        0
    );
    Ok(())
}
