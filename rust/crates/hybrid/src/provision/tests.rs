//! The expected values are those of the Go version for the same inputs.
use super::{
    deployment::{Object, parse_bucket_deployment},
    zip::{Archive, Writer},
    *,
};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;

const STACK: &str = include_str!("tests/stack.yaml");
const REGION: &str = "us-east-1";
const ARN: &str = "arn:aws:cloudformation:us-east-1:000000000000:stack/Web/1";

fn digest(bytes: &[u8]) -> String {
    let digest = Sha256::digest(bytes);
    digest.iter().map(|byte| format!("{byte:02x}")).collect()
}

fn one(name: &str, value: &str) -> BTreeMap<String, String> {
    BTreeMap::from([(name.into(), value.into())])
}

/// The steps of the callers, in their order. Returns the resources that ask Tenka for
/// work, and the template for the emulator.
fn prepare(source: &str, present: &[u8], selected: &[&str]) -> Result<(Vec<String>, Vec<u8>)> {
    let mut stack = parse(source.as_bytes(), REGION)?;
    let before = parse(present, REGION).ok();
    if before.is_some() {
        stack.succeed(present, selected)?;
    }
    let values = |of: &Template| of.values(&BTreeMap::new(), &[]).in_account("000000000000");
    let mut custom = stack.custom(selected)?;
    let replacements = stack.external(selected).into_iter();
    let replacements = replacements.map(|arn| (arn.clone(), format!("local:{arn}")));
    let replacements = replacements.collect();
    let layers = stack.compat_layers(selected).into_iter();
    let layers = layers.map(|name| (name.clone(), format!("arn:layer:{name}")));
    let layers = layers.collect();
    let mut functions = stack.image_functions(selected, &values(&stack))?;
    for function in &mut functions {
        if let Some(before) = &before {
            function.keep(before);
        }
        if function.pin.image.is_empty() {
            function.pin.name.clone_from(&function.uri);
            function.pin.image = format!("{}@sha256:1", function.uri);
        }
    }
    stack.adapt(selected, &layers);
    for function in &functions {
        function.stand_in(&mut stack, "arn:egress");
    }
    stack.adapt_state_machines(selected, || Ok("arn:activity".into()))?;
    stack.trust_builder(selected, || Ok("arn:builder".into()))?;
    stack.drop_rule_versions(selected, |rule| Ok(rule.version != "Version_1.0"))?;
    stack.count_local_hosts(selected);
    let now = values(&stack);
    stack.type_projects(selected, || Ok(now.clone()))?;
    if let Some(before) = &before {
        let was = before.values(&BTreeMap::new(), &[]);
        let arns = || Ok(one("Gate", "arn:x:Gate"));
        custom.extend(stack.keep_web_acls(&values(&stack), &was, arns)?);
        custom.extend(stack.keep_indexes(&values(&stack), &was, &one("Table", "id-table"))?);
        custom.extend(stack.keep_responses(&values(&stack), &was)?);
    }
    let text = stack.render(selected, &replacements, &custom, "arn:topic", ARN, "key")?;
    Ok((custom, text))
}

#[test]
fn a_stack_and_its_update_have_the_text_of_go() {
    let changed = STACK
        .replace("IndexName: teams", "IndexName: owners")
        .replace("StatusCode: \"204\"", "StatusCode: \"200\"")
        .replace("MaxCapacity: 4", "MaxCapacity: 8");
    let all = TYPES;
    // The emulator of this one creates methods itself. Tenka changes only their responses.
    let methods = all.iter().copied().filter(|kind| *kind != types::METHOD);
    let methods: Vec<_> = methods.collect();
    let own = ["Pool", "Deploy", "GateLogs", "Url"];
    for (selected, created, updated, more) in [
        (
            &all[..],
            "eecaf32f031ae1653e7b01bd4759c4ae681d333cc6132efc57684d0f922b5278",
            "52a398f8bc684300bd7d5bac9a36fce0ea6dd50f8ea955a5a150a933b2e5775f",
            &["Options", "Table"][..],
        ),
        (
            &methods[..],
            "32f51c5c7c5083d39d425c1f2c1d8b233e1b385a7c8d97961bf4f46df0ce0e60",
            "e419c318dacd21a27c03cf4201460abe89f363292a0eea5b9fc23e7ae6496487",
            &["Api", "Table"],
        ),
    ] {
        let (_, present) = prepare(STACK, b"", selected).unwrap();
        assert_eq!(digest(&present), created);
        assert_eq!(original(&present, "key").unwrap(), STACK.as_bytes());
        assert_eq!(original(&present, "another key"), None);
        let (mut custom, next) = prepare(&changed, &present, selected).unwrap();
        assert_eq!(digest(&next), updated);
        let mut expected = [&own, more].concat();
        expected.sort_unstable();
        custom.sort_unstable();
        assert_eq!(custom, expected);
    }
}

#[test]
fn a_policy_can_ask_about_a_resource_before_it_exists() {
    let stack = parse(STACK.as_bytes(), REGION).unwrap();
    let values = stack.values(&BTreeMap::new(), &[]);
    let subjects = stack.subjects(&values, ARN, &one("team", "a")).unwrap();
    let find = |id: &str| subjects.iter().find(|subject| subject.id == id).unwrap();
    assert_eq!(find("Image").passed_to, "lambda.amazonaws.com");
    assert_eq!(find("Image").asks, ["ecr"]);
    assert_eq!(find("Gate").path, "regional/webacl/gate/");
    let tags = &find("Table").tags;
    assert!(tags.complete && tags.values["team"] == "a");
    assert_eq!(tags.open, ["aws:cloudformation:stack-id"]);
}

#[test]
fn yaml_reads_as_in_go() {
    let plain = "Resources: {R: {Type: AWS::IAM::Role, Properties: {A: 2001-01-01, B: 0x1F, C: 1_0, \
        D: !GetAtt a.b.c, E: !Sub [x, {}], F: ~, G: yes, H: 010, I: 1e3, J: !If [C, 1, 2], \
        K: !Condition C, L: !!str 5, M: 1.50, N: 12345678901234567890123, O: é<&>}}}";
    let mut stack = parse(plain.as_bytes(), REGION).unwrap();
    let text = stack.render(&[], &BTreeMap::new(), &[], "", "S", "k");
    let text = String::from_utf8(text.unwrap()).unwrap();
    let properties = r#""Properties":{"A":"2001-01-01","B":"0x1F","C":"1_0","D":{"Fn::GetAtt":["a","b.c"]},"E":{"Fn::Sub":["x",{}]},"F":null,"G":"yes","H":"010","I":"1e3","J":{"Fn::If":["C",1,2]},"K":{"Condition":"C"},"L":"5","M":"1.50","N":"12345678901234567890123","O":"\u00e9<&>"}"#;
    assert!(text.contains(properties), "{text}");
    let unsupported = "unsupported JSON or YAML in a template that Tenka may prepare: ";
    for (source, reason) in [
        (
            "a: b: c",
            "yaml: mapping values are not allowed in this context",
        ),
        ("a: 'x", "yaml: found unexpected end of stream"),
        (
            "Resources:\n\t- a",
            "yaml: line 2: found character that cannot start any token",
        ),
        ("Resources: {R: *x}", "yaml: unknown anchor 'x' referenced"),
        (
            "Resources: {R: {Type: AWS::IAM::Role}}\n---\nx: 1",
            "more than one document",
        ),
    ] {
        let error = parse(source.as_bytes(), REGION).err().unwrap();
        assert!(error.is_unsupported());
        assert_eq!(error.to_string(), format!("{unsupported}{reason}"));
    }
    let error = parse(b"a: 1\na: 2\nResources: {}", REGION).err().unwrap();
    assert!(error.is_duplicate());
}

#[test]
fn a_method_has_only_what_tenka_applies() {
    let base = r#"{"ServiceToken":"t","TenkaSeal":"s","RestApiId":"a","ResourceId":"b","HttpMethod":"GET","AuthorizationType":"NONE","ApiKeyRequired":"true","Integration":{"Type":"MOCK"}}"#;
    let method = parse_method(base.as_bytes()).unwrap();
    assert!(method.api_key_required);
    assert_eq!(method.integration.passthrough_behavior, "WHEN_NO_MATCH");
    for (from, to, reason) in [
        (
            "\"NONE\"",
            "\"NONE\",\"Uri\":\"x\"",
            "invalid or unsupported API method property Uri",
        ),
        (
            "\"b\"",
            "\"b/c\"",
            "invalid resolved RestApiId or ResourceId",
        ),
        (
            "MOCK",
            "HTTP",
            "the method needs an integration of type MOCK",
        ),
        (
            "\"GET\"",
            "\"GET\",\"MethodResponses\":[{\"StatusCode\":200}]",
            "each response needs a unique StatusCode string from 100 to 599",
        ),
    ] {
        let error = parse_method(base.replace(from, to).as_bytes()).unwrap_err();
        assert_eq!(error.to_string(), reason);
    }
}

/// The digest of its archive names the version of a layer.
#[test]
fn the_layers_have_the_bytes_of_go() {
    for (name, expected) in [
        (
            NODE_LAYER,
            "eb89db0463602fae3978d33135442e85be5c3b56c15692c29ebfd89bbd3adea7",
        ),
        (
            EGRESS_LAYER,
            "5c0e223e91b21426290ba327fed5b1f70866b0e4c3ee1ae91d555fd908fcab62",
        ),
        (
            "tenka-python-compat",
            "32f84c1099d90eeaa275e3e4d431e441049cf329a37ff45de1832fe1d5afebd5",
        ),
    ] {
        assert_eq!(digest(&compat_layer(name).unwrap().unwrap()), expected);
    }
    let layer = |version: &str| {
        let mut layer = Writer::default();
        let info = format!("python/pydantic_core-{version}.dist-info/METADATA");
        layer.create(info.as_bytes(), b"").unwrap();
        let native = b"python/pydantic_core/_pydantic_core.cpython-313-x86_64-linux-gnu.so";
        layer.create(native, b"native").unwrap();
        layer.finish()
    };
    let known = layer("2.50.4");
    let changed = portable_layer(&known).unwrap();
    assert_eq!(
        digest(&changed),
        "1e5fd2c751e7730f9903ff298864a4f5c283289288936c0787237df810e028d4"
    );
    assert_eq!(
        portable_layer(&layer("1.0")).unwrap_err().to_string(),
        "the layer has the versions [\"1.0\"] of pydantic_core in \"python/\", but TenkaCloud Simulator can only replace the versions 2.50.4 and 2.50.5"
    );
}

#[test]
fn a_bucket_deployment_writes_the_files_of_cdk() {
    let mut source = Writer::default();
    for (name, content) in [
        ("index.html", "<a href=\"<<url>>\">"),
        ("app/main.js", "x"),
        ("app/main.js.map", "{}"),
    ] {
        source.create(name.as_bytes(), content.as_bytes()).unwrap();
    }
    let source = source.finish();
    let properties = r#"{"SourceBucketNames":["a"],"SourceObjectKeys":["b.zip"],"DestinationBucketName":"site","DestinationBucketKeyPrefix":"web","Prune":"true","Exclude":["*.map"],"SourceMarkers":[{"<<url>>":"https://a.example/?b&c"}],"SystemMetadata":{"cache-control":"no-cache"},"UserMetadata":{"team":"a"}}"#;
    let work = parse_bucket_deployment(properties.as_bytes()).unwrap();
    assert_eq!(work.place(), "site/web/");
    assert_eq!(work.distribution_paths, ["/web/*"]);
    let files = work.files(&|| Ok(()), &[source]).unwrap();
    assert_eq!(
        files.keys().collect::<Vec<_>>(),
        ["app/main.js", "index.html"]
    );
    assert_eq!(files["index.html"], b"<a href=\"https://a.example/?b&c\">");
    let object = |key: &str| Object {
        key: key.into(),
        size: "1".into(),
        ..Object::default()
    };
    let present = ["web/index.html", "web/old.js", "web/old.map", "other"].map(object);
    let stale = work.stale(&|| Ok(()), &present, &files).unwrap();
    assert_eq!(stale, ["web/old.js"]);
    let headers = work.headers("app/main.js").unwrap();
    assert_eq!(headers["Content-Type"], "text/javascript");
    assert_eq!(headers["Cache-Control"], "no-cache");
    assert_eq!(headers["X-Amz-Meta-Team"], "a");
    for (from, to, reason) in [
        (
            "\"true\"",
            "\"True\"",
            "Prune: the value has the wrong type",
        ),
        ("\"site\"", "\"\"", "DestinationBucketName: missing"),
        ("b.zip", "", "SourceObjectKeys: a key is empty"),
    ] {
        let error = parse_bucket_deployment(properties.replace(from, to).as_bytes());
        let reason = format!("BucketDeployment failed: {reason}");
        assert_eq!(error.unwrap_err().to_string(), reason);
    }
}

#[test]
fn a_damaged_archive_is_refused() {
    let mut archive = Writer::default();
    archive.create(b"a", b"content").unwrap();
    let mut bytes = archive.finish();
    let read = |bytes: &[u8]| {
        let archive = Archive::new(bytes)?;
        archive.open(&archive.files[0])
    };
    assert_eq!(read(&bytes).unwrap(), b"content");
    assert_eq!(read(&bytes[..20]).unwrap_err(), "zip: not a valid zip file");
    let sum = bytes.windows(4).position(|part| part == [0x50, 0x4b, 7, 8]);
    bytes[sum.unwrap() + 4] ^= 1;
    assert_eq!(read(&bytes).unwrap_err(), "zip: checksum error");
}
