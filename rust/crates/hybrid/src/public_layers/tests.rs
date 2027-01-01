use super::*;
use std::sync::{
    Arc,
    atomic::{AtomicUsize, Ordering},
};

const ARN: &str = "arn:aws:lambda:eu-west-1:123456789012:layer:Tides:7";

fn wheel(files: &[&str]) -> Vec<u8> {
    let mut writer = Writer::default();
    for name in files {
        let content = format!("content of {name}");
        writer.create(name.as_bytes(), content.as_bytes()).unwrap();
    }
    writer.finish()
}

/// Packages and the number of their downloads.
fn index(directory: &std::path::Path, packages: &[(&str, Vec<u8>)]) -> (Layers, Arc<AtomicUsize>) {
    let count = Arc::<AtomicUsize>::default();
    let files = packages
        .iter()
        .map(|(name, data)| {
            let sha256 = hex(&Sha256::digest(data));
            let url = (*name).to_owned();
            ((*name).to_owned(), Source { url, sha256 })
        })
        .collect::<BTreeMap<_, _>>();
    let served = packages
        .iter()
        .map(|(name, data)| ((*name).to_owned(), data.clone()))
        .collect::<BTreeMap<_, _>>();
    let counted = count.clone();
    let layers = Layers {
        directory: directory.into(),
        catalog: Catalog {
            layers: vec![Layer {
                name: "123456789012:layer:Tides:7".into(),
                files: files.keys().cloned().collect(),
            }],
            files,
        },
        download: Box::new(move |_, url, limit| {
            counted.fetch_add(1, Ordering::Relaxed);
            let data = served.get(url).context("404 Not Found")?;
            Ok(data[..data.len().min(limit)].into())
        }),
        turn: Mutex::default(),
    };
    (layers, count)
}

fn ctx() -> Ctx {
    Ctx::lasting(std::time::Duration::from_secs(30))
}

#[test]
fn a_layer_has_the_files_of_its_packages_and_each_is_downloaded_once() {
    let packages = [
        (
            "moon-1-py3-none-any.whl",
            wheel(&[
                "moon/__init__.py",
                "moon/__pycache__/x.pyc",
                "moon/tests/test_moon.py",
                "moon-1.data/scripts/moon",
                "moon-1.data/purelib/phase.py",
            ]),
        ),
        (
            "tide-2-cp312.whl",
            wheel(&["tide/_native.so", "tide-2.data/platlib/tide/level.py"]),
        ),
    ];
    let directory = tempfile::tempdir().unwrap();
    let (layers, count) = index(directory.path(), &packages);
    let first = layers.archive(&ctx(), ARN).unwrap().unwrap();
    let archive = Archive::new(&first).unwrap();
    let names = archive.files.iter().map(|file| {
        let name = String::from_utf8(file.name.clone()).unwrap();
        (
            name,
            String::from_utf8(archive.open(file).unwrap()).unwrap(),
        )
    });
    let want = [
        ("python/moon/__init__.py", "moon/__init__.py"),
        ("python/phase.py", "moon-1.data/purelib/phase.py"),
        ("python/tide/_native.so", "tide/_native.so"),
        ("python/tide/level.py", "tide-2.data/platlib/tide/level.py"),
    ]
    .map(|(name, from)| (name.to_owned(), format!("content of {from}")));
    assert_eq!(names.collect::<Vec<_>>(), want);
    // The next start finds the packages.
    let (layers, later) = index(directory.path(), &packages);
    assert_eq!(layers.archive(&ctx(), ARN).unwrap().unwrap(), first);
    assert_eq!(
        (count.load(Ordering::Relaxed), later.load(Ordering::Relaxed)),
        (2, 0)
    );
    // Somebody changed the stored packages.
    for entry in fs::read_dir(directory.path()).unwrap() {
        fs::write(entry.unwrap().path(), "other").unwrap();
    }
    assert_eq!(layers.archive(&ctx(), ARN).unwrap().unwrap(), first);
    assert_eq!(later.load(Ordering::Relaxed), 2);
    let unknown = ARN.replace(":7", ":6");
    assert!(layers.archive(&ctx(), &unknown).unwrap().is_none());
    assert_eq!(layers.similar(&unknown), ["7"]);
}

#[test]
fn what_nobody_can_trust_is_refused() {
    let refused = |packages: &[(&str, Vec<u8>)], change: &dyn Fn(&mut Catalog)| {
        let directory = tempfile::tempdir().unwrap();
        let (mut layers, _) = index(directory.path(), packages);
        change(&mut layers.catalog);
        layers.archive(&ctx(), ARN).unwrap_err().to_string()
    };
    let same = |_: &mut Catalog| {};
    let one = [("a.whl", wheel(&["a.py"]))];
    let twice = [one[0].clone(), ("b.whl", wheel(&["b.data/purelib/a.py"]))];
    assert!(refused(&twice, &same).contains("the package b.whl has the unexpected file"));
    assert!(refused(&[("a.whl", wheel(&["../a.py"]))], &same).contains("unexpected file"));
    assert!(refused(&[("a.whl", b"text".to_vec())], &same).contains("is not a zip file"));
    let digest = |catalog: &mut Catalog| {
        catalog.files.get_mut("a.whl").unwrap().sha256 = "0".repeat(64);
    };
    assert!(refused(&one, &digest).contains("its SHA-256 differs"));
    let address = |catalog: &mut Catalog| {
        catalog.files.get_mut("a.whl").unwrap().url = "b.whl".into();
    };
    assert_eq!(
        refused(&one, &address),
        "cannot download the package a.whl: 404 Not Found"
    );
    let gone = |catalog: &mut Catalog| catalog.files.clear();
    assert_eq!(refused(&one, &gone), "the catalog lacks the package a.whl");
}
