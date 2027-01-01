//! Whether a certificate is valid under its issuers, as a client sees it that
//! trusts the last one of them. The steps and the refusals are those of Go's
//! Certificate.Verify.
use super::certificate::{
    Certificate, Constraints, OTHER_NAMES, SIGNS_CERTIFICATES, Subtrees, names,
};
use super::text::{Mailbox, Range, is_domain, quote};
use super::{Text, hex};
use crate::front::{Result, wrong};
use crate::privateca::{SECOND, moment};
use std::collections::{BTreeMap, BTreeSet};

/// Refuses an issuer that did not sign the certificate. verify does not: it
/// takes the certificates between as a set.
pub fn issued_by(c: &Certificate, issuer: &Certificate) -> Result<()> {
    let signed = signed_by(c, issuer).and_then(|()| {
        if c.issuer != issuer.subject {
            return Err("the name of the issuer is another one".into());
        }
        Ok(())
    });
    signed.map_err(|why| {
        wrong(format!(
            "The chain of issuers must go from the issuer of the certificate to a self-signed authority: {why}."
        ))
    })
}

fn signed_by(c: &Certificate, issuer: &Certificate) -> Text<()> {
    let has_right = match (issuer.version, issuer.has_basic) {
        (3, false) => false,
        (_, true) => issuer.is_ca,
        _ => true,
    };
    if !has_right || issuer.usage != 0 && issuer.usage & SIGNS_CERTIFICATES == 0 {
        return Err(
            "x509: invalid signature: parent certificate cannot sign this kind of certificate"
                .into(),
        );
    }
    c.is_signed(&issuer.public)
}

/// Checks signatures, validity in whole seconds, path length, policies and name
/// constraints.
pub fn verify(c: &Certificate, chain: &[Certificate], now: i128) -> Result<()> {
    for (i, issuer) in chain.iter().enumerate() {
        // Go checks the length only of a path that goes on below the certificate.
        if c.is_ca && (0..=i as i64).contains(&issuer.length) {
            return Err(wrong(format!(
                "The certificate would not be valid under its issuer: maxIssuerPathLength of an authority above it is {}.",
                issuer.length
            )));
        }
    }
    let search = Search {
        issuers: chain,
        now: now.div_euclid(SECOND) as i64,
    };
    search.run(c).map_err(|why| {
        wrong(format!(
            "The certificate would not be valid under its issuer: {why}."
        ))
    })
}

struct Search<'a> {
    /// The last one is trusted.
    issuers: &'a [Certificate],
    now: i64,
}
/// From the certificate to the one that is trusted.
type Path<'a> = Vec<&'a Certificate>;

/// Of Go.
const MOST_CHECKS: usize = 100;
const LIMIT: &str =
    "x509: signature check attempts limit reached while verifying certificate chain";

impl<'a> Search<'a> {
    fn run(&self, c: &'a Certificate) -> Text<()> {
        self.check(c, None)?;
        let paths = self.paths(vec![c], &mut 0)?;
        let mut hint = None;
        for path in &paths {
            if !are_policies_valid(path) {
                continue;
            }
            match check_names(path) {
                Ok(()) => return Ok(()),
                Err(why) => hint = hint.or(Some(why)),
            }
        }
        Err(match hint {
            Some(why) => format!(
                "x509: a root or intermediate certificate is not authorized to sign for this name: {why}"
            ),
            None => format!(
                "x509: no valid chains built: {} candidate chains with invalid policies",
                paths.len()
            ),
        })
    }

    /// Checks one certificate, which the path before it may end in.
    fn check(&self, c: &Certificate, path: Option<(&Path<'a>, bool)>) -> Text<()> {
        let at = |seconds: i64| moment::stamp(i128::from(seconds) * SECOND);
        let detail = if self.now < c.not_before {
            format!("before {}", at(c.not_before))
        } else if self.now > c.not_after {
            format!("after {}", at(c.not_after))
        } else {
            String::new()
        };
        if !detail.is_empty() {
            return Err(format!(
                "x509: certificate has expired or is not yet valid: current time {} is {detail}",
                at(self.now)
            ));
        }
        let Some((path, is_trusted)) = path else {
            return Ok(());
        };
        if !is_trusted && !(c.has_basic && c.is_ca) {
            return Err("x509: certificate is not authorized to sign other certificates".into());
        }
        if c.has_basic && (0..path.len() as i64 - 1).contains(&c.length) {
            return Err("x509: too many intermediates for path length constraint".into());
        }
        Ok(())
    }

    /// The paths that go on from this one to the trusted certificate.
    fn paths(&self, path: Path<'a>, checks: &mut usize) -> Text<Vec<Path<'a>>> {
        let c = path[path.len() - 1];
        let (trusted, others) = self.issuers.split_last().ok_or("no issuer")?;
        let mut candidates: Vec<_> = others.iter().filter(|i| i.subject == c.issuer).collect();
        // One with the key identifier that the certificate names goes first.
        candidates.sort_by_key(|i| match (&i.subject_key[..], &c.authority_key[..]) {
            (have, want) if have == want => 0,
            (have, want) if have.is_empty() != want.is_empty() => 1,
            _ => 2,
        });
        let root = (trusted.subject == c.issuer).then_some((trusted, true));
        let (mut found, mut hint, mut failed) = (Vec::new(), None, None);
        for (issuer, is_trusted) in root
            .into_iter()
            .chain(candidates.into_iter().map(|i| (i, false)))
        {
            *checks += 1;
            if *checks > MOST_CHECKS {
                failed = Some(LIMIT.to_owned());
                break;
            }
            if is_in(issuer, &path) {
                continue;
            }
            if let Err(why) = signed_by(c, issuer) {
                hint = hint.or(Some((why, issuer)));
                continue;
            }
            failed = None;
            if let Err(why) = self.check(issuer, Some((&path, is_trusted))) {
                hint = hint.or(Some((why.clone(), issuer)));
                failed = Some(why);
                continue;
            }
            let next = [&path[..], &[issuer]].concat();
            if is_trusted {
                found.push(next);
                continue;
            }
            match self.paths(next, checks) {
                Ok(more) => found.extend(more),
                Err(why) if why == LIMIT => {
                    failed = Some(why);
                    break;
                }
                Err(why) => failed = Some(why),
            }
        }
        if !found.is_empty() {
            return Ok(found);
        }
        Err(failed.unwrap_or_else(|| {
            let why = "x509: certificate signed by unknown authority";
            hint.map_or_else(|| why.into(), |(reason, issuer)| {
                let (reason, name) = (quote(&reason), quote(&name_of(issuer)));
                format!("{why} (possibly because of {reason} while trying to verify candidate authority certificate {name})")
            })
        }))
    }
}

/// Whether the path has a certificate of the same subject, names and key.
fn is_in(c: &Certificate, path: &Path<'_>) -> bool {
    let others = |c: &Certificate| c.extension(OTHER_NAMES).map(|x| x.value.clone());
    path.iter().any(|before| {
        before.subject == c.subject
            && before.public.info == c.public.info
            && others(before) == others(c)
    })
}

fn name_of(c: &Certificate) -> String {
    let all: Vec<_> = names(&c.subject).unwrap_or_default().concat();
    // Of two common names Go shows the last, and of two organizations the first.
    let of = |number| {
        let values = all.iter().filter(move |(id, _)| *id == [2, 5, 4, number]);
        values.map(|(_, value)| value.clone())
    };
    let name = of(3).next_back().filter(|name| !name.is_empty());
    name.or_else(|| of(10).next())
        .unwrap_or_else(|| format!("serial:0x{}", hex(&c.serial)))
}

/// Of RFC 5280 and RFC 9618, for a client that takes any policy. What is left of
/// the policies matters only when a certificate asks for one.
fn are_policies_valid(path: &Path<'_>) -> bool {
    /// The policies that the next certificate may name, by the policy that they
    /// stand for.
    type Expected = BTreeMap<Vec<u8>, BTreeSet<Vec<u8>>>;
    let any = || vec![0x55, 0x1d, 0x20, 0]; // 2.5.29.32.0
    let last = path.len() - 1;
    let start = last as i64 + 1;
    let (mut explicit, mut mapping, mut no_any) = (start, start, start);
    let mut left: Option<Expected> = Some([(any(), [any()].into())].into());
    for (i, c) in path[..last].iter().enumerate().rev() {
        let is_own = c.issuer == c.subject;
        if c.policies.is_empty() {
            left = None;
        }
        if explicit == 0 && left.is_none() {
            return false;
        }
        if let Some(before) = &mut left {
            let wanted: BTreeSet<_> = before.values().flatten().cloned().collect();
            let has_any = before.contains_key(&any());
            let mut next = Expected::new();
            for policy in c.policies.iter().filter(|p| **p != any()) {
                if wanted.contains(policy) || has_any {
                    next.insert(policy.clone(), [policy.clone()].into());
                }
            }
            if c.policies.contains(&any()) && (no_any > 0 || i > 0 && is_own) {
                for policy in wanted {
                    next.entry(policy.clone())
                        .or_insert_with(|| [policy].into());
                }
            }
            if i > 0 {
                let mut mapped = Expected::new();
                for [issuer, subject] in &c.mappings {
                    if mapping == 0 {
                        next.remove(issuer);
                    } else if *issuer == any() || *subject == any() {
                        return false;
                    } else {
                        mapped
                            .entry(issuer.clone())
                            .or_default()
                            .insert(subject.clone());
                    }
                }
                let has_any = next.contains_key(&any());
                for (issuer, subjects) in mapped {
                    if has_any || next.contains_key(&issuer) {
                        next.insert(issuer, subjects);
                    }
                }
            }
            *before = next;
        }
        if i > 0 {
            for count in [&mut explicit, &mut mapping, &mut no_any] {
                *count -= i64::from(!is_own && *count > 0);
            }
            let least = |count: &mut i64, limit: Option<i64>| {
                *count = limit.filter(|n| *n >= 0).map_or(*count, |n| n.min(*count));
            };
            least(&mut explicit, c.explicit);
            least(&mut mapping, c.unmapped);
            least(&mut no_any, c.no_any);
        }
    }
    explicit -= i64::from(explicit > 0);
    if path[0].explicit == Some(0) {
        explicit = 0;
    }
    explicit > 0 || left.is_some_and(|left| !left.is_empty())
}

/// Checks the names of each certificate against the constraints of those above.
fn check_names(path: &Path<'_>) -> Text<()> {
    for (i, c) in path.iter().enumerate() {
        let above: Vec<_> = path[i + 1..]
            .iter()
            .filter_map(|c| c.constraints.as_ref())
            .collect();
        if c.extension(OTHER_NAMES).is_none() || above.is_empty() {
            continue;
        }
        let uri = |uri: &super::text::Uri| {
            let (host, text) = (uri.host.to_lowercase(), quote(&uri.text));
            if host.is_empty() {
                return Err(format!(
                    "URI with empty host ({text}) cannot be matched against constraints"
                ));
            }
            let host = match host.rsplit_once(':') {
                Some((host, _)) if !uri.host.ends_with(']') => host.to_owned(),
                _ => host,
            };
            if host.starts_with('[') || host.parse::<std::net::IpAddr>().is_ok() {
                return Err(format!(
                    "URI with IP ({text}) cannot be matched against constraints"
                ));
            }
            Ok((uri.text.clone(), host))
        };
        let uris = c.others.uris.iter().map(uri).collect::<Text<Vec<_>>>()?;
        let mailbox = |text: &String| {
            let parsed = Mailbox::parse(text);
            parsed.ok_or_else(|| format!("cannot parse rfc822Name {}", quote(text)))
        };
        let mails = c
            .others
            .emails
            .iter()
            .map(mailbox)
            .collect::<Text<Vec<_>>>()?;
        for constraints in above {
            check_constraints(constraints, c, &uris, &mails)?;
        }
    }
    Ok(())
}

fn check_constraints(
    constraints: &Constraints,
    c: &Certificate,
    uris: &[(String, String)],
    mails: &[Mailbox],
) -> Text<()> {
    /// The name, its kind, and the constraints for that kind: whether there are
    /// permitted ones and one of them has it, and the excluded one that has it.
    fn judge(
        kind: &str,
        name: &str,
        permitted: Option<bool>,
        excluded: Option<String>,
    ) -> Text<()> {
        let name = quote(name);
        if permitted == Some(false) {
            return Err(format!("{kind} {name} is not permitted by any constraint"));
        }
        excluded.map_or(Ok(()), |by| {
            Err(format!(
                "{kind} {name} is excluded by constraint {}",
                quote(&by)
            ))
        })
    }
    let (yes, no) = (&constraints.permitted, &constraints.excluded);
    fn some<T>(all: &[T], has: bool) -> Option<bool> {
        (!all.is_empty()).then_some(has)
    }
    for address in &c.others.addresses {
        let permitted = some(&yes.ranges, yes.ranges.iter().any(|r| r.has(address)));
        let excluded = no.ranges.iter().filter(|r| r.has(address));
        let excluded = excluded.min_by_key(|r| r.bits).map(Range::to_string);
        judge("IP address", &address.to_string(), permitted, excluded)?;
    }
    let domain = |kind: &str, name: &str, domain: &str, pick: fn(&Subtrees) -> &Vec<String>| {
        let (yes, no) = (pick(yes), pick(no));
        let permitted = some(yes, covering(yes, domain, true).is_some());
        judge(kind, name, permitted, covering(no, domain, false))
    };
    for name in &c.others.dns {
        if !is_domain(name, false) {
            return Err(format!("x509: cannot parse dnsName {}", quote(name)));
        }
        domain("DNS name", name, name, |trees| &trees.dns)?;
    }
    for (text, host) in uris {
        if !is_domain(host, false) {
            return Err(format!(
                "x509: internal error: URI SAN {} failed to parse",
                quote(text)
            ));
        }
        domain("URI", text, host, |trees| &trees.uris)?;
    }
    for mail in mails {
        let name = format!("{}@{}", mail.local, mail.domain);
        let of = |all: &[String], is_permitted| {
            let (whole, domains): (Vec<_>, Vec<_>) =
                all.iter().cloned().partition(|c| c.contains('@'));
            let same = whole
                .iter()
                .any(|c| Mailbox::parse(c).as_ref() == Some(mail));
            let same = same.then(|| name.clone());
            same.or_else(|| covering(&domains, &mail.domain, is_permitted))
        };
        let permitted = some(&yes.emails, of(&yes.emails, true).is_some());
        judge("email address", &name, permitted, of(&no.emails, false))?;
    }
    Ok(())
}

/// The constraint that a domain is under. One without a text has every domain.
fn covering(constraints: &[String], domain: &str, is_permitted: bool) -> Option<String> {
    if constraints.iter().any(String::is_empty) {
        return Some(String::new());
    }
    let lower = domain.to_ascii_lowercase();
    let has = |c: &&String| {
        let c = c.to_ascii_lowercase();
        lower
            .strip_suffix(&c)
            .is_some_and(|before| before.is_empty() || c.starts_with('.') || before.ends_with('.'))
    };
    if let Some(found) = constraints.iter().filter(has).min_by_key(|c| c.len()) {
        return Some(found.clone());
    }
    // A name for all hosts of a domain is excluded with any one of them.
    let parent = lower.strip_prefix('*').filter(|_| !is_permitted)?;
    let names = constraints.iter().map(|c| c.to_ascii_lowercase());
    let names = names.filter(|c| c.find('.').is_some_and(|dot| c[dot..] == *parent));
    names.max_by_key(|c| c.bytes().rev().collect::<Vec<_>>())
}
