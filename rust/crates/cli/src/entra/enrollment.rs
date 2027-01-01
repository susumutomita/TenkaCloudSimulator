//! What the launcher of an identity provider hands over, and what the run finds
//! in the directories beside its own.
use super::{Result, is_id, private::PrivateDirectory};
use std::{sync::Arc, time::Duration};
use tenka_sim_entra::{DirectoryAccess, idp::ServiceProvider};

/// The startup record of a directory that signs its user in to applications.
pub(super) const SIGN_IN_RECORD: &str = "saml.json";

// A simulator that completes the sign-ins of an AWS Emulator writes these to
// its SDK directory: the origin of its own sign-in, the origin of the emulator
// that it serves, and the same if the operator chose nothing else.
const SIGN_IN: &str = "browser-signin";
const SIGN_IN_FOR: &str = "browser-signin-for";
const COMPANION: &str = "browser-companion";

/// The launcher writes the registration under a temporary name and renames it.
/// No request, metadata lookup or first sign-in can supply a trusted key.
pub(super) struct Enrollment {
    pub(super) root: PrivateDirectory,
    pub(super) file: String,
    /// One enterprise application of a directory, with its service principal.
    pub(super) access: Option<(Arc<dyn DirectoryAccess>, String)>,
}

impl Enrollment {
    /// Looks for the registration until it is there.
    pub(super) async fn wait(&self) -> Result<ServiceProvider> {
        loop {
            tokio::time::sleep(Duration::from_millis(200)).await;
            if !self.root.is_free(&self.file) {
                return self
                    .read()
                    .map(|provider| through_sign_in(&self.root, provider))
                    .ok_or_else(|| "invalid private service provider registration".into());
            }
        }
    }

    fn read(&self) -> Option<ServiceProvider> {
        const LIMIT: usize = 8192;
        let seen = self.root.look(&self.file).ok()?;
        if !seen.kind().is_file() || !seen.is_private() || seen.size() > LIMIT as u64 {
            return None;
        }
        let text = self.root.read(&self.file, &seen, LIMIT)?;
        (text.len() as u64 == seen.size())
            .then(|| ServiceProvider::from_json(&text))
            .flatten()
    }

    /// The tenant and the user of a directory in the same private directory, if
    /// its applications can sign that user in.
    pub(super) fn neighbour(&self) -> Option<(String, String)> {
        beside(&self.root).find_map(|directory| {
            let record: serde_json::Value =
                serde_json::from_str(&directory.line(SIGN_IN_RECORD)).ok()?;
            let id = |name: &str| {
                record[name]
                    .as_str()
                    .filter(|id| is_id(id))
                    .map(str::to_owned)
            };
            id("tenantId").zip(id("subject"))
        })
    }
}

fn beside(root: &PrivateDirectory) -> impl Iterator<Item = PrivateDirectory> + '_ {
    root.directories()
        .into_iter()
        .filter_map(|name| root.enter(&name).ok())
}

/// Whether a simulator that completes an AWS Emulator by its own choices has its
/// SDK directory in `root`.
pub(super) fn beside_simulator(root: &PrivateDirectory) -> bool {
    beside(root).any(|directory| !directory.line(COMPANION).is_empty())
}

// The emulator does not complete a sign-in at its own addresses. If the
// simulator beside this run does that, the assertion has to go there.
fn through_sign_in(root: &PrivateDirectory, mut provider: ServiceProvider) -> ServiceProvider {
    for directory in beside(root) {
        let emulator = directory.line(SIGN_IN_FOR);
        let sign_in = directory.line(SIGN_IN);
        if emulator.is_empty() || sign_in.is_empty() {
            continue;
        }
        let moved = |address: &str| {
            let path = address.strip_prefix(&emulator)?;
            path.starts_with('/').then(|| format!("{sign_in}{path}"))
        };
        let logout = if provider.logout_acs.is_empty() {
            Some(String::new())
        } else {
            moved(&provider.logout_acs)
        };
        if let (Some(acs), Some(logout_acs)) = (moved(&provider.acs), logout) {
            provider.acs = acs;
            provider.logout_acs = logout_acs;
            break;
        }
    }
    provider
}

#[cfg(test)]
#[expect(
    clippy::disallowed_methods,
    reason = "test only the contents of a fresh temporary directory"
)]
mod tests {
    use super::*;

    #[test]
    fn a_provider_of_the_emulator_signs_in_at_the_simulator() {
        let (_parent, path, root) = crate::entra::private::for_test();
        assert!(!beside_simulator(&root));
        std::fs::create_dir(path.join("sdk")).unwrap();
        for (name, origin) in [
            (COMPANION, "https://127.0.0.1:9328\n"),
            (SIGN_IN_FOR, "https://127.0.0.1:9328\n"),
            (SIGN_IN, "https://127.0.0.1:24567\n"),
        ] {
            std::fs::write(path.join("sdk").join(name), origin).unwrap();
        }
        assert!(beside_simulator(&root));
        for (acs, logout, moved) in [
            ("9328/a/idpresponse", "9328/a/logout", true),
            ("9328/a/idpresponse", "", true),
            ("9329/login", "9329/logout", false),
            ("93280/login", "", false),
            ("9328/login", "9329/logout", false),
        ] {
            let address = |text: &str| match text {
                "" => String::new(),
                text => format!("https://127.0.0.1:{text}"),
            };
            let provider = ServiceProvider {
                acs: address(acs),
                logout_acs: address(logout),
                ..Default::default()
            };
            let mut expected = provider.clone();
            if moved {
                expected.acs = expected.acs.replace(":9328/", ":24567/");
                expected.logout_acs = expected.logout_acs.replace(":9328/", ":24567/");
            }
            assert!(
                through_sign_in(&root, provider) == expected,
                "{acs} {logout}"
            );
        }
    }
}
