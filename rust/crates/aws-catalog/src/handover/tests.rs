use super::*;

fn admin<'a>(members: &'a [&'a str], value: &'a str) -> HandedOver<'a> {
    HandedOver {
        service: COGNITO,
        operation: "AdminCreateUser",
        members,
        value,
    }
}

#[test]
fn startup_contract_is_available_without_a_catalog_service() {
    check_handed_over().unwrap();
    check(&[]).unwrap();
    let tenant = "02a94351-0532-4f1f-b1bd-d7362471dd30";
    let member = "ae64c6ed-b921-462c-98c9-d620c2b3e7cd";
    let (domain, email) = identity(tenant, member).unwrap();
    assert_eq!(domain, "tenant-d7362471dd30.entra.invalid");
    assert_eq!(email, format!("user-{member}@{domain}"));
    assert!(identity(&tenant.to_uppercase(), member).is_err());
    assert!(identity(tenant, &member.replace("-462c", "-562c")).is_err());
}

#[test]
fn list_elements_are_checked_as_strings_or_nested_structures() {
    fn id(s: &str) -> HandedOver<'_> {
        HandedOver {
            service: COGNITO,
            operation: "CreateIdentityProvider",
            members: &["IdpIdentifiers"],
            value: s,
        }
    }
    let exact = "a".repeat(40);
    check(&[
        id(&exact),
        id("abc\t"),
        admin(&["Username"], &"名".repeat(128)),
    ])
    .unwrap();
    let over = "b".repeat(41);
    assert_eq!(
        check(&[id(&over)]).unwrap_err().to_string(),
        format!(
            "the simulator makes \"{over}\", which AWS refuses: cognito-idp CreateIdentityProvider.IdpIdentifiers must be at most 40 characters."
        )
    );
    for value in ["名", "a\x0b", "\u{a0}"] {
        assert!(check(&[id(value)]).is_err());
    }
    let long = "名".repeat(2049);
    let path = &["UserAttributes", "Value"];
    check(&[admin(path, &"名".repeat(2048))]).unwrap();
    assert_eq!(
        check(&[admin(path, &long)]).unwrap_err().to_string(),
        format!(
            "the simulator makes \"{long}\", which AWS refuses: cognito-idp AdminCreateUser.UserAttributes.Value must be at most 2048 characters."
        )
    );
}

#[test]
fn first_invalid_contract_path_is_reported() {
    let unknown = HandedOver {
        service: "absent",
        ..admin(&[], "")
    };
    assert_eq!(
        check(&[unknown]).unwrap_err().to_string(),
        "catalog model absent is not embedded"
    );
    let op = HandedOver {
        operation: "Missing",
        ..admin(&[], "")
    };
    assert_eq!(
        check(&[op]).unwrap_err().to_string(),
        "catalog contract cognito-idp has no operation Missing"
    );
    assert_eq!(
        check(&[admin(&["UserAttributes", "Wrong"], ""), admin(&["Bad"], "")])
            .unwrap_err()
            .to_string(),
        "cognito-idp AdminCreateUser.UserAttributes has no member Wrong"
    );
    assert_eq!(
        check(&[admin(&["UserAttributes"], "")])
            .unwrap_err()
            .to_string(),
        "cognito-idp AdminCreateUser.UserAttributes is no string"
    );
    assert_eq!(
        check(&[admin(&["Username"], "a\n\"")])
            .unwrap_err()
            .to_string(),
        r#"the simulator makes "a\n\"", which AWS refuses: cognito-idp AdminCreateUser.Username does not match the official pattern."#
    );
}

#[test]
fn go_contract_classes_do_not_depend_on_enabled_services() {
    assert!(check(&[admin(&["UserPoolId"], "ª_0")]).is_err());
    check(&[
        admin(&["TemporaryPassword"], "a\x0b"),
        admin(&["UserPoolId"], "a_0"),
    ])
    .unwrap();
    assert!(check(&[admin(&["TemporaryPassword"], "a\t")]).is_err());
}
