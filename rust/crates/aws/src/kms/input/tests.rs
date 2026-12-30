use super::*;
use base64::engine::general_purpose::STANDARD;

fn reject(op: &str, data: &[u8]) {
    assert!(
        matches!(
            decode(data, op),
            Err(Error(
                "ValidationException",
                "Invalid or unsupported KMS request fields."
            ))
        ),
        "{op}"
    );
}

#[test]
fn exact_fields_unknown_operation_and_structural_errors() {
    assert!(matches!(
        decode(b"bad", "Unsupported"),
        Err(Error(
            "UnknownOperationException",
            "This KMS operation is not implemented."
        ))
    ));
    for data in [
        "null",
        "[]",
        "{} []",
        r#"{"keyId":"k"}"#,
        r#"{"KeyId":"k","Key\u0049d":"k"}"#,
        r#"{"KeyId":"k","GrantTokens":[null]}"#,
        r#"{"KeyId":"k","GrantTokens":[1]}"#,
        r#"{"KeyId":"\ud800"}"#,
        r#"{"KeyId":"\udfff"}"#,
        r#"{"KeyId":"k","Marker":"x"}"#,
        r#"{"KeyId":"k","GrantTokens":[[[[[[[[]]]]]]]]}"#,
    ] {
        reject("DescribeKey", data.as_bytes());
    }
    reject("DescribeKey", b"{\"KeyId\":\"\xff\"}");
    let r = decode(
        br#"{"KeyId":"\ud83d\ude00","GrantTokens":["t"]}"#,
        "DescribeKey",
    )
    .unwrap();
    assert_eq!(r.key_id, "😀");
    assert_eq!(r.grant_tokens, ["t"]);
}

#[test]
fn required_fields_and_bounds() {
    for op in [
        "DescribeKey",
        "ScheduleKeyDeletion",
        "CancelKeyDeletion",
        "GetKeyPolicy",
        "EnableKey",
        "DisableKey",
        "ListGrants",
        "RevokeGrant",
        "CreateGrant",
    ] {
        reject(op, b"{}");
        reject(op, br#"{"KeyId":""}"#);
        assert!(decode(br#"{"KeyId":"k"}"#, op).is_ok());
    }
    for op in ["CreateAlias", "UpdateAlias"] {
        reject(op, br#"{"AliasName":"a"}"#);
        assert_eq!(
            decode(br#"{"AliasName":"a","TargetKeyId":"k"}"#, op)
                .unwrap()
                .target_key_id,
            "k"
        );
    }
    reject("DeleteAlias", br#"{"AliasName":""}"#);
    assert!(decode(br#"{"AliasName":"a"}"#, "DeleteAlias").is_ok());
    reject("GetKeyPolicy", br#"{"KeyId":"k","PolicyName":"other"}"#);
    reject("CreateGrant", br#"{"KeyId":"k","Operations":[1]}"#);
    let grant = decode(
        br#"{"KeyId":"k","GranteePrincipal":"p","Operations":["DescribeKey"],"Name":"a"}"#,
        "CreateGrant",
    )
    .unwrap();
    assert_eq!(grant.operations, ["DescribeKey"]);
    assert_eq!(
        decode(br#"{"KeyId":"k"}"#, "ScheduleKeyDeletion")
            .unwrap()
            .pending_window_in_days,
        30
    );
    for n in [0, 6, 7, 30, 31] {
        let body = format!(r#"{{"KeyId":"k","PendingWindowInDays":{n}}}"#);
        assert_eq!(
            decode(body.as_bytes(), "ScheduleKeyDeletion").is_ok(),
            (7..=30).contains(&n)
        );
    }
    for (op, default, max) in [
        ("ListKeys", 100, 1000),
        ("ListAliases", 50, 100),
        ("ListGrants", 50, 100),
    ] {
        let mut body = if op == "ListGrants" {
            serde_json::json!({"KeyId":"k"})
        } else {
            serde_json::json!({})
        };
        assert_eq!(
            decode(body.to_string().as_bytes(), op).unwrap().limit,
            default
        );
        for n in [0, 1, max, max + 1] {
            body["Limit"] = n.into();
            assert_eq!(
                decode(body.to_string().as_bytes(), op).is_ok(),
                (1..=max).contains(&n)
            );
        }
    }
    reject("ListKeys", br#"{"Limit":1.0}"#);
    reject("ListAliases", br#"{"Marker":""}"#);
}

#[test]
fn key_settings_and_unicode_scalar_count() {
    for bad in [
        r#"{"Origin":"EXTERNAL"}"#,
        r#"{"KeySpec":""}"#,
        r#"{"KeyUsage":"SIGN_VERIFY"}"#,
        r#"{"MultiRegion":true}"#,
    ] {
        reject("CreateKey", bad.as_bytes());
    }
    for n in [8192, 8193] {
        let body = serde_json::json!({"KeySpec":"SYMMETRIC_DEFAULT","KeyUsage":"ENCRYPT_DECRYPT","Origin":"AWS_KMS","MultiRegion":false,"Description":"雪".repeat(n)});
        assert_eq!(
            decode(body.to_string().as_bytes(), "CreateKey").is_ok(),
            n == 8192
        );
    }
}

#[test]
fn blobs_are_padded_strings_and_context_size_uses_go_escaping() {
    for bad in [
        r#"{"CiphertextBlob":[1]}"#,
        r#"{"CiphertextBlob":"AQ"}"#,
        r#"{"CiphertextBlob":"AQ==","EncryptionContext":{"x":"","\u0078":"1"}}"#,
        r#"{"CiphertextBlob":"AQ==","EncryptionContext":{"x":false}}"#,
        r#"{"CiphertextBlob":"AQ==","EncryptionContext":{"":""}}"#,
        r#"{"CiphertextBlob":"AQ==","EncryptionAlgorithm":""}"#,
    ] {
        reject("Decrypt", bad.as_bytes());
    }
    let r = decode(
        br#"{"CiphertextBlob":"AR\r\n==","EncryptionContext":{"x":"","a":"<&>\u2028"}}"#,
        "Decrypt",
    )
    .unwrap();
    assert_eq!(r.ciphertext_blob, [1]);
    assert_eq!(
        context(&r.encryption_context).unwrap(),
        br#"{"a":"\u003c\u0026\u003e\u2028","x":""}"#
    );
    for (op, key, max) in [
        ("Encrypt", "Plaintext", 4096),
        ("Decrypt", "CiphertextBlob", 6144),
    ] {
        for n in [0, 1, max, max + 1] {
            let body = serde_json::json!({"KeyId":"k",(key):STANDARD.encode(vec![0;n])});
            assert_eq!(
                decode(body.to_string().as_bytes(), op).is_ok(),
                (1..=max).contains(&n)
            );
        }
    }
    for n in [100, 101] {
        let fields = (0..n).map(|i| (i.to_string(), String::new())).collect();
        assert_eq!(context(&fields).is_ok(), n == 100);
    }
    let mut fields = BTreeMap::from([("k".to_string(), "<".repeat(1364))]);
    assert_eq!(context(&fields).unwrap().len(), 8192);
    fields.get_mut("k").unwrap().push('a');
    assert!(context(&fields).is_err());
}
