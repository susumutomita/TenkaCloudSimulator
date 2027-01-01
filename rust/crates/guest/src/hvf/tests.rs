use super::*;

const GENERATION: &str = "b42718a6-5b28-4f82-8d9c-cd91dfe925c1";
const FILES: Files<'static> = Files {
    executable: "/private/operator/qemu",
    firmware: "/private/operator/firmware.fd",
    writable_image: "/private/operator/candidate.qcow2",
};

#[test]
fn fixed_paused_disconnected_data() {
    let plan = admit("darwin", "arm64", FILES, GENERATION).unwrap();
    let mut initial = plan.invocation();
    assert_eq!(initial.executable, FILES.executable);
    assert!(initial.env.is_empty());
    let expected = format!(
        "-nodefaults -no-user-config -machine virt,accel=hvf -cpu host -m 512 -smp 1 -S -display none -monitor none -serial none -nic none -no-reboot -uuid {GENERATION} -bios {} -drive if=none,id=root,format=qcow2,file={} -device virtio-blk-pci,drive=root -chardev socket,id=control,fd=3 -mon chardev=control,mode=control",
        FILES.firmware, FILES.writable_image
    );
    assert_eq!(initial.args, expected.split(' ').collect::<Vec<_>>());
    initial.args.clear();
    assert_eq!(plan.invocation().args.join(" "), expected);
}

#[test]
fn only_qualified_inputs() {
    for (os, arch) in [
        ("linux", "arm64"),
        ("linux", "amd64"),
        ("darwin", "amd64"),
        ("", ""),
    ] {
        assert!(admit(os, arch, FILES, GENERATION).is_err());
    }
    for id in [
        "",
        &GENERATION.to_uppercase(),
        "00000000-0000-0000-0000-000000000000",
        &format!("{GENERATION},x=y"),
    ] {
        assert!(admit("darwin", "arm64", FILES, id).is_err());
        assert!(propose_supervisor(FILES.executable, id).is_err());
    }
    for path in [
        "", "relative", "/a/../b", "/a/./b", "//a", "/a/", "/a//b", "/a\0b", "/a\nb", "/a\rb",
    ] {
        assert!(propose_supervisor(path, GENERATION).is_err());
        assert!(
            admit(
                "darwin",
                "arm64",
                Files {
                    executable: path,
                    ..FILES
                },
                GENERATION
            )
            .is_err()
        );
    }
    for path in ["/a,b", FILES.executable, FILES.firmware] {
        assert!(
            admit(
                "darwin",
                "arm64",
                Files {
                    writable_image: path,
                    ..FILES
                },
                GENERATION
            )
            .is_err()
        );
    }
    for path in ["/a\tb", "/a\u{85}b", "/a\u{fffe}b", "/a\u{ffff}b"] {
        assert!(propose_supervisor(path, GENERATION).is_err());
    }
}

#[test]
fn supervisor_proposal_is_inactive_and_escaped() {
    let job = propose_supervisor("/private/a<&b>\"'", GENERATION).unwrap();
    assert_eq!(job.label(), format!("local.tenkacloud.battle.{GENERATION}"));
    let xml = String::from_utf8(job.plist()).unwrap();
    assert!(xml.contains("<string>/private/a&lt;&amp;b&gt;&#34;&#39;</string>"));
    assert_eq!(xml.matches("<string>").count(), 2);
    assert_eq!(xml.matches("<key>").count(), 6);
    for key in ["RunAtLoad", "KeepAlive", "AbandonProcessGroup"] {
        assert!(xml.contains(&format!("<key>{key}</key><false/>")));
    }
    assert!(xml.contains("<key>ExitTimeOut</key><integer>2</integer>"));
    assert!(!xml.contains("<true/>"));
    let mut data = job.plist();
    data[0] = 0;
    assert_eq!(job.plist(), xml.as_bytes());
}
