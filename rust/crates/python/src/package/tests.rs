use super::*;
use crate::tree::{Files, Node};
use std::sync::Arc;

fn bundle(files: &[(&str, &[u8])]) -> Vec<u8> {
    let mut writer = ZipWriter::new(Cursor::new(Vec::new()));
    for (name, bytes) in files {
        if name.ends_with('/') {
            writer
                .add_directory(*name, SimpleFileOptions::default())
                .unwrap()
        } else {
            add(&mut writer, name, bytes).unwrap()
        }
    }
    writer.finish().unwrap().into_inner()
}
const HANDLER: &str = "index.handler";

#[test]
fn module_names_and_code_bounds() {
    let zip = bundle(&[("index.py", b"source")]);
    assert!(validate_code(&zip, HANDLER).is_ok());
    for name in [
        "index",
        "index.",
        "1file.run",
        "index.0",
        "../index.handler",
        "é.run",
        "x..h",
        "a.h\n",
    ] {
        assert_eq!(
            validate_code(&zip, name).unwrap_err().to_string(),
            BAD_INPUT,
            "{name}"
        );
    }
    assert_eq!(
        validate_code(&zip, "missing.handler")
            .unwrap_err()
            .to_string(),
        "Handler module is missing from the ZIP"
    );
    assert_eq!(
        validate_code(&[], HANDLER).unwrap_err().to_string(),
        BAD_INPUT
    );
    assert_eq!(
        validate_code(&[1; 3], HANDLER).unwrap_err().to_string(),
        INVALID
    );
    assert_eq!(
        validate_code(&vec![0; MAX_CODE_BYTES + 1], HANDLER)
            .unwrap_err()
            .to_string(),
        BAD_INPUT
    );
    let data = vec![b'x'; MAX_EXPANDED_BYTES];
    let zip = bundle(&[("index.py", &data)]);
    assert!(validate_code(&zip, HANDLER).is_ok());
    let large = bundle(&[("index.py", &data), ("other.py", b"x")]);
    assert_eq!(
        validate_code(&large, HANDLER).unwrap_err().to_string(),
        LIMIT
    );
}

#[test]
fn paths_metadata_and_symlinks() {
    for (name, accepted) in [
        ("requirements.txt", true),
        ("pkg/requirements.txt", true),
        ("pkg.dist-info/METADATA", true),
        ("x/a.dist-info/a/b", true),
        ("p/雪.py", true),
        ("demo.so", false),
        ("demo.dist-info", false),
        ("requirements.txt/data.bin", false),
        ("../index.py", false),
        ("/index.py", false),
        ("a\\index.py", false),
        ("a/./x.py", false),
        ("a//x.py", false),
        ("index.py/", false),
    ] {
        let zip = bundle(&[("index.py", b""), (name, b"")]);
        assert_eq!(validate_code(&zip, HANDLER).is_ok(), accepted, "{name}");
    }
    let mut writer = ZipWriter::new(Cursor::new(Vec::new()));
    writer
        .add_symlink("index.py", "x.py", SimpleFileOptions::default())
        .unwrap();
    let zip = writer.finish().unwrap().into_inner();
    assert_eq!(validate_code(&zip, HANDLER).unwrap_err().to_string(), PATH);
    assert_eq!(
        with_module(&zip, "extra.py", b"", "extra.run")
            .unwrap_err()
            .to_string(),
        PATH
    );
}

#[test]
fn duplicate_names_and_archive_count() {
    let mut zip = bundle(&[("index.py", b""), ("other.py", b"")]);
    for i in 0..=zip.len() - 8 {
        if &zip[i..i + 8] == b"other.py" {
            zip[i..i + 8].copy_from_slice(b"index.py");
        }
    }
    assert_eq!(validate_code(&zip, HANDLER).unwrap_err().to_string(), PATH);
    let mut writer = ZipWriter::new(Cursor::new(Vec::new()));
    for i in 0..64 {
        add(&mut writer, &format!("m{i}.py"), b"").unwrap()
    }
    let zip = writer.finish().unwrap().into_inner();
    assert!(validate_code(&zip, "m0.h").is_ok());
    assert_eq!(
        with_module(&zip, "index.py", b"", HANDLER)
            .unwrap_err()
            .to_string(),
        LIMIT
    );
}

#[test]
fn additional_module_preserves_nested_sources_and_metadata() {
    let code = bundle(&[
        ("pkg/", b""),
        ("pkg/module.py", b"original"),
        ("requirements.txt", b"x"),
    ]);
    validate_code(&code, "pkg.module._handle2").unwrap();
    let updated = with_module(&code, "index.py", b"trusted", HANDLER).unwrap();
    let files = Files([
        Arc::new(validate_code(&updated, HANDLER).unwrap().tree()),
        Arc::new(Tree::default()),
    ]);
    for (path, body) in [
        ("pkg/module.py", "original"),
        ("requirements.txt", "x"),
        ("index.py", "trusted"),
    ] {
        let Some(Node::File(content)) = files.find(&format!("var/task/{path}")) else {
            panic!("{path}")
        };
        assert_eq!(&*content, body.as_bytes());
    }
    assert_eq!(
        with_module(&updated, "index.py", b"duplicate", HANDLER)
            .unwrap_err()
            .to_string(),
        PATH
    );
}

#[test]
fn program_preserves_argument_shape_and_source_bytes() {
    let mut p = Program {
        source: "print('雪')".into(),
        argv: None,
    };
    assert_eq!(p.invocation().unwrap().event, b"null");
    p.argv = Some(vec![]);
    assert_eq!(p.invocation().unwrap().event, b"[]");
    p.argv = Some(vec!["-c".into(), "<>&\u{2028}".into()]);
    let b = p.invocation().unwrap();
    assert_eq!(b.event, br#"["-c","\u003c\u003e\u0026\u2028"]"#);
    let package = validate_code(&b.code, &b.handler).unwrap();
    assert_eq!(package.entries[0].content.as_deref(), Some(RUN_PROGRAM));
    assert_eq!(package.entries[1].name, "script.py");
    assert_eq!(
        package.entries[1].content.as_deref(),
        Some(p.source.as_bytes())
    );
}

#[test]
fn streamed_zip_checks_the_second_crc() {
    let mut zip = bundle(&[("index.py", b"source")]);
    let start = archive(&zip).unwrap().central_directory_start() as usize;
    let crc = zip[start + 16..start + 20].to_vec();
    // A non-seekable writer emits the descriptor before the central directory.
    zip[6] |= 8;
    zip[start + 8] |= 8;
    let footer = zip.len() - 22;
    zip[footer + 16..footer + 20].copy_from_slice(&((start + 16) as u32).to_le_bytes());
    let mut descriptor = b"PK\x07\x08".to_vec();
    descriptor.extend_from_slice(&crc);
    descriptor.extend_from_slice(&zip[start + 20..start + 28]);
    zip.splice(start..start, descriptor);
    validate_code(&zip, HANDLER).unwrap();
    zip[start + 4] ^= 1;
    assert_eq!(
        validate_code(&zip, HANDLER).unwrap_err().to_string(),
        "zip: checksum error"
    );
}

#[test]
fn browser_frame_preserves_guest_files_and_large_event_numbers() -> anyhow::Result<()> {
    use std::{collections::BTreeMap, time::Duration};
    let zip = bundle(&[("other/", b""), ("index.py", b"pass")]);
    let package = validate_code(&zip, HANDLER)?;
    let encoded = encode(
        &package,
        Frame {
            handler: HANDLER,
            event: br#"{"number":18446744073709551617}"#,
            modules: Some(&BTreeMap::from([("sdk.py".into(), b"local".to_vec())])),
            context: &BTreeMap::from([("function_name".into(), "hello".into())]),
            environment: &BTreeMap::from([("MODE".into(), "test".into())]),
            timeout: Duration::from_secs(10),
            answer: Duration::from_millis(130),
        },
    )?;
    let task = crate::frame::decode(&encoded)?;
    let files = Files([Arc::default(), Arc::new(task.tree)]);
    assert!(matches!(files.find("var/task/index.py"),Some(Node::File(f)) if &*f==b"pass"));
    assert!(matches!(
        files.find("var/task/other"),
        Some(Node::Directory)
    ));
    assert!(matches!(files.find("simulator/modules/sdk.py"),Some(Node::File(f)) if &*f==b"local"));
    assert_eq!(task.timeout, Duration::from_secs(10));
    assert_eq!(task.answer, Some(Duration::from_millis(130)));
    assert_eq!(task.environment, ["MODE=test"]);
    assert!(task.capabilities);
    let line = std::str::from_utf8(&task.stdin)?;
    assert!(line.contains("18446744073709551617"));
    assert!(line.contains(r#""function_name":"hello""#));
    Ok(())
}

#[test]
fn browser_execution_distinguishes_protocol_failures_and_guest_exceptions() -> anyhow::Result<()> {
    use crate::{Execution, Termination};
    let frame = crate::frame::encode(Execution {
        payload: br#"{"errorType":"ValueError"}"#.to_vec(),
        function_error: true,
        logs: vec![0xff; 65536],
        log_end: vec![3; 65536],
        log_tail: vec![4; 4096],
        stopped: None,
    })?;
    let run = decode(&frame)?;
    assert!(run.function_error);
    assert_eq!(run.payload, br#"{"errorType":"ValueError"}"#);
    assert_eq!(run.logs, vec![0xff; 65536]);
    assert_eq!(run.log_end, vec![3; 65536]);
    assert_eq!(run.log_tail, vec![4; 4096]);
    assert!(run.stopped.is_none());
    for reason in [
        Termination::Deadline,
        Termination::Exit(-2),
        Termination::Trap("interpreter stopped".into()),
        Termination::Cancelled,
        Termination::Protocol,
    ] {
        let expected = format!("{reason:?}");
        let frame = crate::frame::encode(Execution {
            stopped: Some(reason),
            ..Default::default()
        })?;
        assert_eq!(format!("{:?}", decode(&frame)?.stopped.unwrap()), expected);
    }
    for invalid in [
        Execution::default(),
        Execution {
            log_tail: vec![0; 4097],
            stopped: Some(Termination::Overflow),
            ..Default::default()
        },
        Execution {
            payload: b"not JSON".to_vec(),
            ..Default::default()
        },
    ] {
        assert!(decode(&crate::frame::encode(invalid)?).is_err());
    }
    Ok(())
}
