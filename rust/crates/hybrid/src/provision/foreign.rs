//! Which services get requests about resources that no template shows.
use super::{
    reads::collect_call,
    senders::{HIDDEN_KEYS, listed},
    value::{Fields, Pattern, is, is_computed, items, pattern, string},
    values::Values,
};
use std::{
    collections::{BTreeMap, BTreeSet},
    sync::LazyLock,
};
use tenka_sim_rules::cfn::{Object, Value};

const SSM: &str = "ssm";
const SECRETS: &str = "secretsmanager";

/// Each dynamic reference with its service, if the text states it. The start of one at
/// the end of a text counts, too, because a function can add the rest. Amazon EC2 knows
/// a form without braces for the ID of an image.
static REFERENCE: Pattern = LazyLock::new(|| {
    pattern(
        r"\{(?:resolve:(?:(ssm)(?:-secure)?:|(secretsmanager):)?|r?e?s?o?l?v?e?(?:\$\{|$))|resolve:(?:(ssm):|\$\{|$)",
    )
});

/// The functions that return a text that the template states, or none of a reference.
/// Any other function, such as Fn::ImportValue, can return one from elsewhere.
const READ_FUNCTIONS: [&str; 20] = [
    "And",
    "Base64",
    "Cidr",
    "Contains",
    "EachMemberEquals",
    "EachMemberIn",
    "Equals",
    "FindInMap",
    "GetAZs",
    "GetAtt",
    "If",
    "Join",
    "Not",
    "Or",
    "RefAll",
    "Select",
    "Split",
    "Sub",
    "ValueOf",
    "ValueOfAll",
];

/// A property with a key of AWS KMS.
static KEY_PROPERTY: Pattern = LazyLock::new(|| {
    pattern(
        r"(?i)^([^:]*(kms|cmk|encryption[0-9A-Za-z_]*key|managedkey|keymanagement)[^:]*|key(arn|id))$",
    )
});

/// A type whose Ref or attributes can return any text from outside of the template: that
/// of a function, an extension or another stack.
fn gives_foreign_text(kind: &str) -> bool {
    !kind.starts_with("AWS::")
        || matches!(
            kind,
            "AWS::CloudFormation::CustomResource"
                | "AWS::CloudFormation::WaitCondition"
                | "AWS::ServiceCatalog::CloudFormationProvisionedProduct"
        )
}

/// The characters where a function can divide a text of the template, and whether these
/// are all.
struct Cuts {
    first: String,
    known: bool,
}

impl Cuts {
    fn add(&mut self, members: &Object) {
        if let Some(separator) = items(members.at("Fn::Split")).first() {
            let start = separator.text().chars().next();
            self.known &= start.is_some();
            self.first
                .push(start.unwrap_or(char::REPLACEMENT_CHARACTER));
        }
        members.values().for_each(|item| self.look(item));
    }

    fn look(&mut self, value: &Value) {
        match value {
            Value::Array(items) => items.iter().for_each(|item| self.look(item)),
            Value::Object(members) => self.add(members),
            _ => {}
        }
    }
}

/// Collects the services that the texts of a template can ask.
struct Search<'a> {
    values: &'a Values,
    cuts: Cuts,
    services: BTreeSet<&'static str>,
}

impl Search<'_> {
    /// A text that nobody can read here can be a reference to both services.
    fn unread(&mut self) {
        self.services.extend([SSM, SECRETS]);
    }

    fn text(&mut self, text: &str) {
        // A part of a divided text can be the start of a reference.
        let parts = text.split(|char| self.cuts.first.contains(char));
        for part in parts.filter(|part| !part.is_empty()).chain([text]) {
            for found in REFERENCE.captures_iter(part) {
                let name = (1..4).find_map(|group| found.get(group));
                match name.map(|name| name.as_str()) {
                    Some(SSM) => self.services.insert(SSM),
                    Some(_) => self.services.insert(SECRETS),
                    None => {
                        self.services.insert(SSM);
                        self.services.insert(SECRETS)
                    }
                };
            }
        }
    }

    fn value(&mut self, value: &Value) {
        match value {
            Value::String(text) => self.text(text),
            Value::Array(items) => items.iter().for_each(|item| self.value(item)),
            Value::Object(members) => {
                // A function can join the parts of a reference.
                if let Some(text) = self.values.text(value) {
                    self.text(&text);
                }
                self.members(members);
            }
            _ => {}
        }
    }

    fn members(&mut self, members: &Object) {
        for (name, item) in members {
            let function = name.strip_prefix("Fn::");
            if function.is_some_and(|name| !READ_FUNCTIONS.contains(&name)) {
                self.unread();
            }
            self.text(name);
            self.value(item);
        }
    }
}

impl Values {
    /// The services that CloudFormation asks for the values of dynamic references and of
    /// parameters in AWS Systems Manager, and AWS KMS if a resource uses a foreign key.
    pub(super) fn reads(&self, tags: &BTreeMap<String, String>) -> BTreeSet<&'static str> {
        let document = &*self.document;
        let parameters = document.at("Parameters").fields();
        let mut cuts = Cuts {
            first: String::new(),
            known: true,
        };
        for declaration in parameters.values() {
            let kind = declaration.at("Type").text();
            if kind.contains("List<") || kind == "CommaDelimitedList" {
                cuts.first.push(',');
            }
        }
        cuts.add(document);
        let mut search = Search {
            values: self,
            cuts,
            services: BTreeSet::new(),
        };
        if !search.cuts.known {
            search.unread();
        }
        let mut names = BTreeSet::new();
        collect_call(document, &mut names);
        for name in names {
            if string(self.resource(&name).at("Type")).is_some_and(gives_foreign_text) {
                search.unread();
            }
        }
        search.members(document);
        for (name, declaration) in parameters {
            if let Some(text) = self.given.get(name) {
                search.text(text);
            }
            let kind = declaration.at("Type").text();
            if self.kept.contains(name) || kind.starts_with("AWS::SSM::Parameter::Value<") {
                search.unread();
            }
            if kind.starts_with("AWS::SSM::Parameter::") {
                search.services.insert(SSM);
            }
        }
        for (name, value) in tags {
            search.text(name);
            search.text(value);
        }
        let mut resources = document.at("Resources").fields().values();
        if resources.any(|resource| self.asks_for_key(resource)) {
            search.services.insert("kms");
        }
        search.services
    }

    fn asks_for_key(&self, resource: &Value) -> bool {
        let properties = resource.at("Properties");
        // The key for a usage plan is one of Amazon API Gateway.
        if !is(resource.at("Type"), "AWS::ApiGateway::UsagePlanKey")
            && properties.object().is_some()
            && self.has_foreign_key(properties)
        {
            return true;
        }
        let kind = resource.at("Type").text();
        listed(HIDDEN_KEYS, kind, properties.fields()) && self.parents(kind, properties).is_empty()
    }

    /// A property with a key of AWS KMS that is none of the stack, as far as the template
    /// tells. Its service then asks AWS KMS about that key.
    fn has_foreign_key(&self, value: &Value) -> bool {
        match value {
            Value::Array(items) => items.iter().any(|item| self.has_foreign_key(item)),
            Value::Object(members) => members.iter().any(|(name, item)| {
                let is_key = KEY_PROPERTY.is_match(name)
                    && self.settle(item).is_none_or(|settled| {
                        settled.stated
                            && (string(settled.value).is_some() || is_computed(settled.value))
                    });
                if is_key {
                    self.resources(item, "AWS::KMS::Key").is_empty()
                } else {
                    self.has_foreign_key(item)
                }
            }),
            _ => false,
        }
    }
}
