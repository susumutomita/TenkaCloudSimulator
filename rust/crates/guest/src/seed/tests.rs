use super::*;
use sha2::{Digest, Sha256};

fn nic(mac: &str, address: &str, gateway: &str) -> Ipv4Network {
    Ipv4Network {
        mac_address: mac.into(),
        address: address.into(),
        gateway: gateway.into(),
    }
}
fn test_network() -> Ipv4Network {
    nic("02:00:00:00:00:04", "10.0.0.4/24", "10.0.0.1")
}

fn digest(data: &[u8]) -> String {
    format!("{:x}", Sha256::digest(data))
}

// Decode independently from the root descriptor, walking Rock Ridge system
// entries and checking the two byte orders before following an extent.
fn files(image: &[u8]) -> Vec<(&str, &[u8])> {
    fn both(raw: &[u8]) -> usize {
        let n = u32::from_le_bytes(raw[..4].try_into().unwrap());
        assert_eq!(n, u32::from_be_bytes(raw[4..8].try_into().unwrap()));
        n as usize
    }
    let extent = |entry: &[u8]| {
        let start = both(&entry[2..]) * 2048;
        &image[start..start + both(&entry[10..])]
    };
    let pvd = &image[16 * 2048..];
    assert!(image[..16 * 2048].iter().all(|b| *b == 0));
    assert_eq!(&pvd[..7], b"\x01CD001\x01");
    assert_eq!(&pvd[40..46], b"cidata");
    assert_eq!(both(&pvd[80..]) * 2048, image.len());
    assert_eq!(&pvd[2048..2055], b"\xffCD001\x01");
    let mut dir = extent(&pvd[156..190]);
    let mut found = Vec::new();
    while dir[0] != 0 {
        let (entry, tail) = dir.split_at(dir[0] as usize);
        dir = tail;
        if entry[25] & 2 != 0 {
            continue;
        }
        let mut fields = &entry[(33 + entry[32] as usize).next_multiple_of(2)..];
        let mut name = None;
        while !fields.is_empty() {
            let (field, tail) = fields.split_at(fields[2] as usize);
            assert!(field.len() >= 4);
            if field.starts_with(b"NM") {
                name = Some(std::str::from_utf8(&field[5..]).unwrap());
            }
            fields = tail;
        }
        found.push((name.unwrap(), extent(entry)));
    }
    found
}

#[test]
fn go_nocloud_images_and_original_battle_scalar() -> Result<(), Error> {
    // First digest is fixed by Go TestBuildNoCloudImage. The network and
    // original fixture digests use the same guestseed package at 5876b379.
    let mut data = "#!/bin/sh\nprintf 'こんにちは\\n'\n".as_bytes().to_vec();
    let legacy = build("lease_012345", "guest-1", &data)?;
    assert_eq!(
        digest(&legacy),
        "ec4a922d52b4820bd5927db2e0b73371d9f7dbb1ce1ef480a88af1dd47f03344"
    );
    let metadata = b"instance-id: \"lease_012345\"\nlocal-hostname: \"guest-1\"\n".as_slice();
    assert_eq!(
        files(&legacy),
        [("meta-data", metadata), ("user-data", &data)]
    );
    data.extend([0, 255, 13, 10]);
    let image = build_with_network("lease_012345", "guest-1", &data, &test_network())?;
    assert_eq!(
        digest(&image),
        "a05c10edda0a699800c3da3b02645105d1ee7ca5787fc9585f00df565c930a29"
    );
    let network=b"version: 1\nconfig:\n  - type: physical\n    name: eth0\n    mac_address: \"02:00:00:00:00:04\"\n    mtu: 1500\n    subnets:\n      - type: static\n        control: auto\n        address: \"10.0.0.4/24\"\n        gateway: \"10.0.0.1\"\n";
    assert_eq!(
        files(&image),
        [
            ("meta-data", metadata),
            ("network-config", network),
            ("user-data", &data)
        ]
    );
    let source =
        include_str!("../../../../../test/fixtures/hello-world-battle-c1aaaa9/template.yaml");
    assert_eq!(
        digest(source.as_bytes()),
        "4de530625bd2a3c0b5a5881f511061709c94c9eb6884d8d6fd1037f3d9bc6bc5"
    );
    // Only the pinned literal scalar is copied, without evaluating !Sub.
    let raw = source
        .split_once("        Fn::Base64: !Sub |\n")
        .unwrap()
        .1
        .split_once("\nOutputs:")
        .unwrap()
        .0;
    let data = raw
        .lines()
        .map(|s| s.strip_prefix("          ").unwrap_or(s))
        .collect::<Vec<_>>()
        .join("\n")
        + "\n";
    let image = build_with_network("original-1", "guest", data.as_bytes(), &test_network())?;
    assert_eq!(
        digest(&image),
        "7a6bcafa02c0b90e911b5dd4964f9457ab5a803d1456f4afec3f10782260fadb"
    );
    assert_eq!(files(&image)[2].1, data.as_bytes());
    assert_eq!(
        digest(&build("original-1", "guest", data.as_bytes())?),
        "6e4ad80d7f86b3f81757e4408483e936bb0aa2c17da8685959eb2ab566e35646"
    );
    Ok(())
}

#[test]
fn sector_boundaries_and_identity_validation() -> Result<(), Error> {
    for network in [
        test_network(),
        nic("02:00:00:00:00:00", "10.255.255.254/16", "10.255.0.1"),
        nic("fe:ff:ff:ff:ff:ff", "172.16.0.1/28", "172.16.0.14"),
        nic("0a:11:22:33:44:55", "172.31.255.254/28", "172.31.255.241"),
        nic("06:11:22:33:44:55", "192.168.255.254/16", "192.168.0.1"),
    ] {
        for n in [1, 2047, 2048, 2049, 16384] {
            let data = vec![255; n];
            let image = build_with_network(&"a".repeat(128), &"h".repeat(63), &data, &network)?;
            assert!(image.len() <= 64 << 10);
            assert_eq!(files(&image)[2].1, data);
        }
    }
    for bad in [
        "",
        "../escape",
        "bad\nkey: value",
        "x\"",
        "_id",
        &"a".repeat(129),
    ] {
        assert_eq!(build(bad, "guest", b"x"), Err(Error::Identity));
    }
    for bad in ["", "-guest", "guest-", "A", "a.b", "g\n", &"a".repeat(64)] {
        assert_eq!(build("id", bad, b"x"), Err(Error::Identity));
    }
    for n in [0, 16385] {
        assert_eq!(
            build_with_network("id", "guest", &vec![0; n], &test_network()),
            Err(Error::UserData)
        );
    }
    assert_eq!(
        files(&build("true", "null", b"x")?)[0].1,
        b"instance-id: \"true\"\nlocal-hostname: \"null\"\n"
    );
    Ok(())
}

#[test]
fn network_requires_canonical_private_unicast_endpoints() {
    let reject = |config: Ipv4Network| {
        assert_eq!(
            build_with_network("id", "guest", b"x", &config),
            Err(Error::Network)
        );
    };
    let huge = "0".repeat(1 << 16);
    for value in [
        "",
        "00:00:00:00:00:00",
        "00:11:22:33:44:55",
        "03:00:00:00:00:04",
        "ff:ff:ff:ff:ff:ff",
        "02:AA:00:00:00:04",
        "02-00-00-00-00-04",
        "0200.0000.0004",
        "02:00:00:00:00:00:00:04",
        "02:00:00:00:00:04\n",
        "../../eth0",
        "\"\nconfig: []",
        &huge,
    ] {
        reject(Ipv4Network {
            mac_address: value.into(),
            ..test_network()
        });
    }
    for value in [
        "",
        "10.0.0.4",
        "10.0.0.4/15",
        "10.0.0.4/29",
        "10.0.0.4/32",
        "10.0.0.4/024",
        "010.0.0.4/24",
        "10.0.0.0/24",
        "10.0.0.255/24",
        "10.0.0.1/24",
        "127.0.0.4/24",
        "169.254.1.4/24",
        "224.0.0.4/24",
        "0.0.0.4/24",
        "192.0.2.4/24",
        "172.15.0.4/16",
        "172.32.0.4/16",
        "192.169.0.4/16",
        "fc00::4/24",
        "::ffff:10.0.0.4/120",
        "10.0.0.4/24\n",
        "10.0.0.4/24\nfoo:",
        &huge,
    ] {
        reject(Ipv4Network {
            address: value.into(),
            ..test_network()
        });
    }
    for value in [
        "",
        "10.0.0.4",
        "10.0.0.0",
        "10.0.0.255",
        "10.0.1.1",
        "010.0.0.1",
        "10.0.0.1/24",
        "10.0.0.1%eth0",
        "::ffff:10.0.0.1",
        "fc00::1",
        "0.0.0.0",
        "127.0.0.1",
        "169.254.1.1",
        "224.0.0.1",
        "255.255.255.255",
        "10.0.0.1\n",
        "\"\nfoo: yes",
        &huge,
    ] {
        reject(Ipv4Network {
            gateway: value.into(),
            ..test_network()
        });
    }
    // An invalid network never becomes legacy mode, even when other fields fail.
    assert_eq!(
        build_with_network("", "", &[], &Ipv4Network::default()),
        Err(Error::Network)
    );
    reject(nic("02:00:00:00:00:04", "172.32.0.4/16", "172.32.0.1"));
    reject(nic("02:00:00:00:00:04", "192.168.0.17/28", "192.168.0.31"));
}
