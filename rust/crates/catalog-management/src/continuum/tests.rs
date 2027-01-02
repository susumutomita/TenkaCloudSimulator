use super::{packages::*, *};
use serde_json::json;

fn read(value: serde_json::Value) -> Fields {
    attach::document(&value).unwrap()
}

#[test]
fn an_identity_covers_the_versions_of_its_ecosystem() {
    for (purl, identity, covered) in [
        (
            "pkg:npm/lodash@4.17.21",
            json!({"ecosystem": "npm", "name": "lodash", "versionRange": ">=4.0, <4.17.21"}),
            false,
        ),
        (
            "pkg:npm/lodash@4.17.21",
            json!({"ecosystem": "npm", "name": "lodash", "versionRange": ">4,<=4.17.21"}),
            true,
        ),
        (
            "pkg:npm/%40angular/core@17.0.0?a=b#c",
            json!({"ecosystem": "npm", "name": "@angular/core", "version": "17.0.0"}),
            true,
        ),
        (
            "pkg:pypi/Typing_Extensions@4.0rc1",
            json!({"ecosystem": "pypi", "name": "typing.extensions", "versionRange": "<4.0"}),
            true,
        ),
        (
            "pkg:golang/github.com/gin-gonic/gin@v1.9.1",
            json!({"ecosystem": "golang", "name": "github.com/Gin-Gonic/gin", "versionRange": "=1.9.1"}),
            true,
        ),
        (
            "pkg:nuget/Newtonsoft.Json@13.0.0.1",
            json!({"ecosystem": "nuget", "name": "newtonsoft.json", "versionRange": ">13"}),
            true,
        ),
        (
            "pkg:maven/org.apache/commons@1.0",
            json!({"ecosystem": "maven", "name": "org.apache:commons", "version": "1.0"}),
            true,
        ),
        (
            "pkg:gem/rails@7.1.0",
            json!({"ecosystem": "gem", "name": "rails", "version": "7.1"}),
            false,
        ),
        (
            "pkg:pypi/torch@2.0.0%2Bcpu",
            json!({"ecosystem": "pypi", "name": "torch", "version": "2.0.0"}),
            true,
        ),
        (
            "pkg:pypi/torch@2.0.0%2Bcpu",
            json!({"ecosystem": "pypi", "name": "torch", "versionRange": "=2.0.0+cu118"}),
            false,
        ),
        (
            "pkg:pypi/torch@2.0.0",
            json!({"ecosystem": "pypi", "name": "torch", "version": "2.0.0+cpu"}),
            false,
        ),
    ] {
        let package = Package::read(purl).unwrap();
        let identity = Identity::read("package", &read(identity)).unwrap();
        assert_eq!(identity.covers(&package), covered, "{purl} {identity:?}");
    }
    for purl in [
        "pkg:deb/debian/curl@7.0",
        "pkg:npm/lodash",
        "pkg:npm/lodash@",
        "pkg:npm/lodash@latest",
        "pkg:npm/a/b@1.0.0",
        "pkg:maven/commons@1.0",
        "pkg:pypi/%zz@1.0",
        "pkg:cargo/a@1.0.0.0",
        "pkg:npm/lodash@4.17.20@4.17.21",
        "pkg:npm/lodash@1",
        "pkg:npm/lodash@01.2.3",
        "pkg:pypi/foo%2Fbar@1.0",
        "pkg:gem/rails@7 1",
    ] {
        assert!(Package::read(purl).is_err(), "{purl}");
    }
}

#[test]
fn a_file_with_any_invalid_content_is_refused_whole() {
    let affected = |name: &str| format!(r#""affected":[{{"ecosystem":"npm","name":"{name}"}}]}}"#);
    for bad in [
        "{}".to_owned(),
        r#"{"vulnerabilities":[{"id":"A"}]}"#.into(),
        format!(r#"{{"vulnerabilities":[{{"id":"A","severity":"NONE",{}]}}"#, affected("a")),
        format!(r#"{{"vulnerabilities":[{{"id":"A","cvss":9,{}]}}"#, affected("a")),
        format!(r#"{{"vulnerabilities":[{{"id":"A",{},{{"id":"A",{}]}}"#, affected("a"), affected("b")),
        r#"{"vulnerabilities":[{"id":"A","affected":[{"ecosystem":"npm","name":"a","versionRange":"~1"}]}]}"#.into(),
    ] {
        assert!(check(bad.as_bytes()).is_err(), "{bad}");
    }
    let good = format!(
        r#"{{"vulnerabilities":[{{"id":"A","kev":true,{}]}}"#,
        affected("a")
    );
    check(good.as_bytes()).unwrap();
}

#[test]
fn an_expired_exception_is_hidden_after_its_retention() {
    let end = time::macros::datetime!(2026-11-06 12:00 UTC);
    let row = tenka_sim_aws_catalog::store::Row {
        kind: "exception".into(),
        document: read(json!({"exception": {"expiresAt": "2026-11-06T12:00:00Z"}})),
        ..Default::default()
    };
    let moment = time::Duration::milliseconds(1);
    assert!(stored::active(&row, end - moment).unwrap());
    assert!(!stored::active(&row, end).unwrap());
    let hidden = end + stored::RETENTION;
    assert!(!stored::over(&row, hidden - moment).unwrap());
    assert!(stored::over(&row, hidden).unwrap());
}

#[test]
fn old_decisions_make_room_for_new_ones() {
    let mut db = rusqlite::Connection::open_in_memory().unwrap();
    let schema = include_str!("../../../../generated/schema/default.sql");
    let table = schema
        .split_inclusive(";\n")
        .filter(|one| one.contains("aws_continuum_decisions"))
        .collect::<String>();
    db.execute_batch(&table).unwrap();
    for (rows, bytes, completed, kept) in [
        (decisions::KEPT + 5, 1, 2, decisions::KEPT),
        (1, decisions::BYTES, 2, 1),
        (3, 1, 1, 1),
    ] {
        let tx = db.transaction().unwrap();
        tx.execute(
            "INSERT INTO aws_continuum_decisions(region,id,token,purl,mode,reason,evidence,records,bytes,completed_ms)
             WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?1)
             SELECT 'us-east-1', ?2||'-'||?3||'-'||i, '', '', 'NONE', 'NO_DENY_MATCH', 'null', 0, ?2, ?3 FROM n",
            [rows, bytes, completed],
        )
        .unwrap();
        decisions::keep(&tx, "us-east-1", "t", &decisions::sample(), 1).unwrap();
        let held: i64 = tx
            .query_row("SELECT count(*) FROM aws_continuum_decisions", [], |row| {
                row.get(0)
            })
            .unwrap();
        assert_eq!(held, kept);
        tx.rollback().unwrap();
    }
}
