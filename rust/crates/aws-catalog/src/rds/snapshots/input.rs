use super::*;

fn refused(message: String) -> Failure {
    Failure {
        fault: Fault::invalid(message),
        code: Some("InvalidParameterValue".into()),
        fields: Fields::new(),
    }
}
pub fn check(op: &str, v: &mut Fields) -> std::result::Result<(), Failure> {
    if op == COPY {
        for key in ["KmsKeyId", "PreSignedUrl"] {
            if v.contains_key(key) {
                return Err(refused(format!(
                    "{key}: the simulator copies a DB cluster snapshot only within its Region and account, with its encryption settings."
                )));
            }
        }
        checks::lower(v, SOURCE);
        if let Some(Raw::String(name)) = v.get(TARGET) {
            if name.len() > 63
                || !name.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
                || !name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
                || name.ends_with('-')
                || name.contains("--")
            {
                return Err(Fault::invalid(format!("{TARGET} must be 1 to 63 letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens.")).into());
            }
            checks::lower(v, TARGET);
        }
        return checks::tags(v);
    }
    if op == POINT {
        if v.get("UseLatestRestorableTime") != Some(&Raw::Bool(true))
            || !matches!(v.get("RestoreToTime"), None | Some(Raw::Null))
        {
            return Err(Fault::invalid("The simulator restores only docdb clusters to a point in time and keeps no earlier state of them, so the latest restorable time, which is now, is the only one: set UseLatestRestorableTime to true and omit RestoreToTime.").into());
        }
        if let Some(Raw::String(kind)) = v.get("RestoreType")
            && !matches!(kind.as_str(), "full-copy" | "copy-on-write")
        {
            return Err(Fault::invalid("RestoreType must be full-copy or copy-on-write.").into());
        }
        if !v.contains_key("SourceDBClusterIdentifier") {
            return Err(Fault::invalid("SourceDBClusterIdentifier is required.").into());
        }
        checks::lower(v, "SourceDBClusterIdentifier");
    } else if op != RESTORE {
        return Err(internal());
    }
    if v.contains_key("KmsKeyId") {
        return Err(refused(
            "KmsKeyId: a restored DB cluster keeps the encryption settings of its source.".into(),
        ));
    }
    checks::lower(v, "SnapshotIdentifier");
    checks::apply("CreateDBCluster", v)
}
