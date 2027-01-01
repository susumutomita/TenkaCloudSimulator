//! Which requests a change of a stack leads to.
use super::{
    operations::{self, UNTAGGED},
    requests::Requests,
    statement::PASS_ROLE,
    verbs::Kind,
    view::{OWNER, REGION, REQUEST_TAG, RESOURCE_TAG, TAG_KEYS, View},
};
use crate::{
    provision::{Subject, UNKNOWN_SERVICE},
    roles::context::{CLOUDFORMATION, Entries, Entry},
};
use std::collections::{BTreeMap, BTreeSet};

/// Those whose policy checks have the whole context.
const INFORMED: [&str; 5] = ["cloudformation", "cloudfront", "iam", "lambda", "s3"];

/// Services that answer in one Region, also for a stack in another one.
fn global_region(service: &str) -> Option<&'static str> {
    Some(match service {
        "budgets" | "ce" | "organizations" | "route53" | "shield" | "waf" => "us-east-1",
        "globalaccelerator" | "networkmanager" => "us-west-2",
        _ => return None,
    })
}

/// Types whose requests go to more than one Region even if no property names another
/// one.
const SEVERAL_REGIONS: [&str; 2] = ["AWS::DynamoDB::GlobalTable", "AWS::KMS::ReplicaKey"];

/// The signing name of the service of a type, or an empty text.
pub fn service_of(kind: &str) -> String {
    let parts: Vec<_> = kind.split("::").collect();
    let ["AWS", space, name] = parts[..] else {
        return String::new();
    };
    if name.starts_with("IdentityPool") {
        return "cognito-identity".into();
    }
    match space {
        "CertificateManager" => "acm".into(),
        "Cognito" => "cognito-idp".into(),
        "ElasticLoadBalancingV2" => "elasticloadbalancing".into(),
        "StepFunctions" => "states".into(),
        _ => space.to_lowercase(),
    }
}

/// A service whose requests Tenka has to describe.
fn reviewed(kind: &str) -> Option<String> {
    Some(service_of(kind)).filter(|name| !name.is_empty() && !INFORMED.contains(&name.as_str()))
}

/// The type, or another one with the same operation to create a resource.
fn creation(kind: &str) -> &str {
    match kind {
        "AWS::DynamoDB::GlobalTable" => "Table",
        "AWS::ECR::RepositoryCreationTemplate" => "Repository",
        "AWS::KMS::ReplicaKey" => "Key",
        _ => kind.split("::").nth(2).unwrap_or_default(),
    }
}

/// What the requests of the stack have in common.
struct Surroundings {
    caller: Entries,
    /// The services that can ask another one in the name of the role.
    senders: Vec<String>,
    /// Their requests can go to another Region.
    distributed: BTreeSet<String>,
}

impl Surroundings {
    fn of(mut caller: Entries, subjects: &[&Subject]) -> Self {
        // The role stays until the stack is at rest, so the time is open.
        caller.remove("aws:currenttime");
        caller.remove("aws:epochtime");
        let mut senders = vec![CLOUDFORMATION.to_owned()];
        let mut distributed = BTreeSet::new();
        let (mut abroad, mut foreign_key) = (false, false);
        for subject in subjects {
            let name = service_of(&subject.kind);
            let sender = format!("{name}.amazonaws.com");
            if !name.is_empty() && !senders.contains(&sender) {
                senders.push(sender);
            }
            let several = subject.elsewhere || SEVERAL_REGIONS.contains(&subject.kind.as_str());
            if let Some(name) = reviewed(&subject.kind).filter(|_| several) {
                distributed.extend(subject.asks.iter().cloned());
                if global_region(&name).is_none() {
                    // Such a service itself has one Region.
                    abroad = true;
                    distributed.insert(name);
                }
            }
            foreign_key |= subject.reads == "kms";
        }
        if abroad && foreign_key {
            distributed.insert("kms".into()); // The key can be in the other Region.
        }
        Self {
            caller,
            senders,
            distributed,
        }
    }

    fn about(&self, service: &str) -> View {
        let mut view = View::of(&self.caller, &[]);
        if let Some(region) = global_region(service) {
            view.entries.insert(REGION.into(), Entry::text(region));
        }
        if self.distributed.contains(service) {
            view.entries.remove(REGION);
        }
        view
    }

    /// What a request tells that comes from CloudFormation or from another service that
    /// CloudFormation has called.
    fn forwarded(&self, service: &str, unknown: &[&str]) -> [View; 2] {
        let direct = self
            .about(service)
            .without(unknown)
            .without(&["aws:calledvialast"]);
        let mut last = direct.clone();
        let senders = Entry::list(self.senders.clone());
        last.entries.insert("aws:calledvia".into(), senders);
        [direct, last]
    }
}

fn find<'a>(subjects: &'a [Subject], id: &str) -> Option<&'a Subject> {
    subjects.iter().find(|subject| subject.id == id)
}

/// The view for each resource that decides about a subject: itself, or those that it
/// belongs to. Any other one can be in another account.
fn owned(view: &View, subjects: &[Subject], subject: &Subject) -> Vec<View> {
    if subject.tags.complete {
        return vec![view.with_tags(RESOURCE_TAG, &subject.tags)];
    }
    if subject.parents.is_empty() {
        return vec![view.clone().without(&[RESOURCE_TAG, OWNER])];
    }
    // Without the parent, its tags are unknown.
    let parents = subject.parents.iter().map(|id| find(subjects, id));
    let tags = parents.map(|parent| parent.map(|parent| parent.tags.clone()));
    tags.map(|tags| view.with_tags(RESOURCE_TAG, &tags.unwrap_or_default()))
        .collect()
}

/// Lists the requests for a stack that has the resources of `present` and shall have
/// those of `next`, by service. `caller` holds what every request tells.
pub fn requests(
    caller: Entries,
    present: &[Subject],
    next: &[Subject],
) -> BTreeMap<String, Requests> {
    let all: Vec<_> = present.iter().chain(next).collect();
    let around = Surroundings::of(caller, &all);
    let mut services = BTreeMap::<String, Requests>::new();
    for subject in &all {
        if !subject.reads.is_empty() {
            let service = services.entry(subject.reads.clone()).or_default();
            for view in around.forwarded(&subject.reads, &[RESOURCE_TAG, OWNER]) {
                service.add(Kind::Read, &view);
            }
        }
        for name in &subject.asks {
            services.entry(name.clone()).or_default();
        }
        if let Some(name) = reviewed(&subject.kind) {
            let service = services.entry(name.clone()).or_default();
            service.describe_type(&name, &subject.kind);
        }
    }
    for subject in &all {
        let name = service_of(&subject.kind);
        for operation in &subject.further {
            let service = services.entry(name.clone()).or_default();
            service.described.remove(&format!("{name}:{operation}"));
        }
    }
    for subject in next {
        if !subject.passed_to.is_empty() {
            pass(
                services.entry(PASS_ROLE.into()).or_default(),
                &around,
                subject,
            );
        }
        if let Some(name) = reviewed(&subject.kind) {
            let service = services.entry(name.clone()).or_default();
            create(service, &around.about(&name), present, next, subject);
        }
    }
    for subject in present {
        if let Some(name) = reviewed(&subject.kind) {
            let service = services.entry(name.clone()).or_default();
            change(service, &around.about(&name), present, next, subject);
        }
    }
    let asked: BTreeSet<_> = all.iter().flat_map(|subject| &subject.asks).collect();
    for (name, service) in &mut services {
        if name != PASS_ROLE {
            others(service, &around, name, asked.contains(name));
        }
    }
    services
}

/// The role of a new resource.
fn pass(service: &mut Requests, around: &Surroundings, subject: &Subject) {
    const TAKER: &str = "iam:passedtoservice";
    let mut view = View::of(&around.caller, &[RESOURCE_TAG]);
    if subject.passed_to == UNKNOWN_SERVICE {
        view.unknown.push(TAKER.into());
    } else {
        let taker = Entry::text(&subject.passed_to);
        view.entries.insert(TAKER.into(), taker);
    }
    service.add(Kind::Pass, &view);
    service.describe("iam", &["PassRole"], &Kind::Pass);
}

/// A resource that the stack gets or keeps.
fn create(
    service: &mut Requests,
    base: &View,
    present: &[Subject],
    next: &[Subject],
    subject: &Subject,
) {
    let before = find(present, &subject.id).map_or("", |before| &before.path);
    if !subject.path.is_empty() && before != subject.path {
        service.paths.push(subject.path.clone());
    }
    let request = base.with_tags(REQUEST_TAG, &subject.tags);
    let views = if subject.tags.complete {
        vec![request]
    } else {
        owned(&request, next, subject)
    };
    for view in views {
        service.add(Kind::Create, &view);
        service.add(Kind::CreateOf(creation(&subject.kind).into()), &view);
        service.add(Kind::Tag, &view);
    }
    for view in owned(base, next, subject) {
        service.add(Kind::Use, &view);
    }
}

/// A resource that the stack has.
fn change(
    service: &mut Requests,
    base: &View,
    present: &[Subject],
    next: &[Subject],
    subject: &Subject,
) {
    for view in owned(base, present, subject) {
        service.add(Kind::Use, &view);
        service.add(Kind::Change, &view);
        service.add(Kind::Untag, &view.without(&[TAG_KEYS]));
    }
    let Some(later) = find(next, &subject.id) else {
        return;
    };
    let same = later.tags.equal(&subject.tags);
    // The change states the new tags, and a rollback the old ones.
    let forth = base.with_tags(REQUEST_TAG, &later.tags);
    let back = base.with_tags(REQUEST_TAG, &subject.tags);
    let mut changes = owned(&forth, present, subject);
    changes.extend(owned(&back, next, later));
    for view in changes {
        service.add(Kind::Update, &view);
        if !same {
            service.add(Kind::Tag, &view);
        }
    }
    for view in owned(base, next, later) {
        service.add(Kind::Change, &view);
        if !same {
            service.add(Kind::Untag, &view.without(&[TAG_KEYS]));
        }
    }
}

/// The requests that have no tags, and those that Tenka does not know.
fn others(service: &mut Requests, around: &Surroundings, name: &str, asked: bool) {
    service.describe(name, operations::of(UNTAGGED, name), &Kind::Tagless);
    let mut kinds: BTreeSet<_> = [Kind::Other].into();
    if asked {
        kinds.extend(service.kinds.keys().cloned());
        kinds.extend([
            Kind::Create,
            Kind::Tag,
            Kind::Untag,
            Kind::Use,
            Kind::Change,
            Kind::Update,
            Kind::Read,
        ]);
    }
    for view in around.forwarded(name, &[]) {
        service.add(Kind::Tagless, &view);
    }
    for view in around.forwarded(name, &[REQUEST_TAG, TAG_KEYS, RESOURCE_TAG, OWNER]) {
        for kind in &kinds {
            service.add(kind.clone(), &view);
        }
    }
}
