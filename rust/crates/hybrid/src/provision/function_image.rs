//! Functions whose code is a container image. A stand-in takes the place of each: a
//! Node.js function that asks Tenka to run the image.
use super::{
    error::{Result, refuse},
    json::{self, Html, Json},
    template::{Template, join_errors},
    types::FUNCTION,
    value::{
        Fields, NO_VALUE, any_branch, conditional, is, is_null, items, object, reference, string,
        words,
    },
    values::Values,
};
use base64::{
    Engine,
    alphabet::STANDARD,
    engine::{GeneralPurpose, GeneralPurposeConfig, general_purpose},
};
use tenka_sim_rules::cfn::{Object, Value};

/// The host name that a stand-in for a container image calls.
pub const IMAGE_HOST: &str = "function-images.tenka.internal";

/// Starts the code of a stand-in. Its line tells Tenka what to run, so that only a
/// principal who may change the code can change the image.
const IMAGE_MARK: &str = "// tenka-image ";

const FUNCTION_IMAGE: &str =
    include_str!("../../../../../internal/aws/provision/function_image.cjs");

/// Overrides parts of an image. Without a list, those of the image stay, and an empty
/// one removes them.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ImageConfig {
    pub entry_point: Option<Vec<String>>,
    pub command: Option<Vec<String>>,
    pub working_directory: String,
}

/// The image that a name meant when the function got it. As in Lambda, the function
/// keeps that image when a tag moves.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ImagePin {
    /// From the template.
    pub name: String,
    /// The name with a digest.
    pub image: String,
}

/// A function whose code is a container image, at least under a condition.
#[derive(Clone, Debug, PartialEq)]
pub struct ImageFunction {
    /// False if a condition of the function or of its code decides and the result is not
    /// known.
    pub certain: bool,
    /// Empty if it depends on the stack, like `architecture`.
    pub uri: String,
    pub architecture: String,
    /// Empty until somebody knows the digest.
    pub pin: ImagePin,
    id: String,
    choice: Option<Choice>,
    source: Value,
    config: ImageConfig,
}

/// The condition that decides between an image and other code.
#[derive(Clone, Debug, PartialEq)]
struct Choice {
    name: Value,
    /// The condition selects other code.
    otherwise: bool,
}

fn image_of(code: &Value) -> Option<&Value> {
    Some(code.at("ImageUri")).filter(|uri| !is_null(uri))
}

fn chooses_image(code: &Value) -> bool {
    any_branch(code, &mut |code| image_of(code).is_some())
}

fn absent(value: &Value) -> bool {
    is_null(value) || is(value.at("Ref"), NO_VALUE)
}

/// What a property is for the image and for the other kind of code. A value that does not
/// depend on this condition is the same for both.
fn split<'a>(choice: Option<&Choice>, value: &'a Value) -> (Option<&'a Value>, Option<&'a Value>) {
    let (mut image, mut other) = (value, value);
    if let (Some([name, holds, fails]), Some(choice)) = (conditional(value), choice)
        && *name == choice.name
    {
        (image, other) = if choice.otherwise {
            (fails, holds)
        } else {
            (holds, fails)
        };
    }
    let stated = |value: &'a Value| Some(value).filter(|value| !absent(value));
    (stated(image), stated(other))
}

impl Template {
    /// Whether a function is a container image, at least under a condition.
    pub fn has_images(&self, selected: &[&str]) -> bool {
        let is_image = |id: &str| chooses_image(self.resource(id).at("Properties").at("Code"));
        selected.contains(&FUNCTION)
            && self
                .selected(&[FUNCTION])
                .iter()
                .any(|(id, _)| is_image(id))
    }

    /// Finds the functions with a container image. It leaves out one that the request
    /// does not create or turns into another kind of function.
    pub fn image_functions(
        &self,
        selected: &[&str],
        values: &Values,
    ) -> Result<Vec<ImageFunction>> {
        let mut found = Vec::new();
        if selected.contains(&FUNCTION) {
            self.each(&[FUNCTION], |id, _, resource| {
                found.extend(image_function(id, resource, values)?);
                Ok(())
            })?;
        }
        Ok(found)
    }

    /// A prepared template with a stand-in, at least under a condition.
    pub fn has_stand_ins(&self) -> bool {
        let mut functions = self.selected(&[FUNCTION]).into_iter();
        functions.any(|(id, _)| {
            let code = self.resource(&id).at("Properties").at("Code");
            any_branch(code, &mut |code| stand_in_note(code).is_some())
        })
    }
}

fn image_function(id: &str, resource: &Value, values: &Values) -> Result<Option<ImageFunction>> {
    let properties = resource.at("Properties");
    let mut certain = true;
    if let Some(name) = string(resource.at("Condition")) {
        let created = values.condition(name);
        if created == Some(false) {
            return Ok(None);
        }
        certain = created.is_some();
    }
    let mut code = properties.at("Code");
    let mut choice = None;
    if let Some([name, holds, fails]) = conditional(code) {
        if [holds, fails]
            .iter()
            .any(|branch| conditional(branch).is_some() && chooses_image(branch))
        {
            return refuse(
                "the Code has an image under a condition within another condition. Combine both into one condition",
            );
        }
        let otherwise = image_of(holds).is_none();
        if !otherwise && image_of(fails).is_some() {
            return refuse(
                "put the condition into ImageUri, because both kinds of code are an image",
            );
        }
        code = if otherwise { fails } else { holds };
        let decided = values.condition(name.text());
        if decided == Some(otherwise) {
            return Ok(None);
        }
        certain &= decided.is_some();
        // Go compares the name as a text, so anything else is like no condition.
        choice = string(name)
            .filter(|name| !name.is_empty())
            .map(|name| Choice {
                name: words(name),
                otherwise,
            });
    }
    let Some(source) = image_of(code) else {
        return Ok(None);
    };
    let pick = |name: &str| split(choice.as_ref(), properties.at(name)).0;
    let architecture = match pick("Architectures") {
        None => "x86_64".into(),
        Some(Value::Array(list)) if list.len() == 1 => values.text(&list[0]).unwrap_or_default(),
        Some(_) => String::new(),
    };
    Ok(Some(ImageFunction {
        certain,
        uri: values.text(source).unwrap_or_default(),
        architecture,
        pin: ImagePin::default(),
        id: id.into(),
        config: image_config(pick("ImageConfig").unwrap_or(&Value::Null), values)?,
        source: source.clone(),
        choice,
    }))
}

/// Follows the conditions of a part of ImageConfig, which can depend on other ones than
/// the code.
fn choose<'a>(name: &str, mut value: &'a Value, values: &Values) -> Result<Option<&'a Value>> {
    while conditional(value).is_some() {
        value = match values.branch(value) {
            Some(branch) => branch,
            None => {
                return refuse(format!(
                    "the {name} depends on a condition that the simulator does not know before the stack"
                ));
            }
        };
    }
    Ok(Some(value).filter(|value| !absent(value)))
}

fn image_config(source: &Value, values: &Values) -> Result<ImageConfig> {
    let source = choose("ImageConfig", source, values)?.unwrap_or(&Value::Null);
    let list = |name: &str| {
        let place = format!("{name} in ImageConfig");
        let Some(value) = choose(&place, source.at(name), values)? else {
            return Ok(None);
        };
        let Value::Array(items) = value else {
            return refuse(format!("the ImageConfig needs a list as its {name}"));
        };
        let mut texts = Vec::new();
        for item in items {
            let Some(item) = choose(&place, item, values)? else {
                continue;
            };
            match values.text(item) {
                Some(text) => texts.push(text),
                None => {
                    return refuse(format!(
                        "the {name} in ImageConfig depends on the stack, and the simulator needs it before"
                    ));
                }
            }
        }
        Ok(Some(texts))
    };
    let (entry_point, command) = match (list("EntryPoint"), list("Command")) {
        (Ok(entry_point), Ok(command)) => (entry_point, command),
        (first, second) => {
            join_errors([first.map(drop), second.map(drop)])?;
            return Ok(ImageConfig::default());
        }
    };
    let place = "WorkingDirectory in ImageConfig";
    let directory = choose(place, source.at("WorkingDirectory"), values)?;
    let directory = directory.map(|directory| values.text(directory));
    let Some(working_directory) = directory.unwrap_or_else(|| Some(String::new())) else {
        return refuse(
            "the WorkingDirectory in ImageConfig depends on the stack, and the simulator needs it before",
        );
    };
    Ok(ImageConfig {
        entry_point,
        command,
        working_directory,
    })
}

/// What the first line of a stand-in says in one word. The name of the image follows,
/// because the template can compute it.
struct Note {
    config: ImageConfig,
    pin: ImagePin,
}

/// Go ignores line breaks in base64 and bits that do not count.
const LENIENT: GeneralPurpose = GeneralPurpose::new(
    &STANDARD,
    GeneralPurposeConfig::new().with_decode_allow_trailing_bits(true),
);

fn note_list(note: &Json, name: &str) -> Option<Option<Vec<String>>> {
    match note.field(name) {
        None | Some(Json::Null) => Some(None),
        Some(Json::Array(items)) => {
            let texts = items.iter().map(|item| match item {
                Json::String(text) => Some(text.clone()),
                Json::Null => Some(String::new()),
                _ => None,
            });
            texts.collect::<Option<Vec<_>>>().map(Some)
        }
        Some(_) => None,
    }
}

/// Reads the first line of a stand-in: the note and the name of the image.
fn read_note(code: &str) -> Option<(Note, &str)> {
    let line = code.split('\n').next()?.strip_prefix(IMAGE_MARK)?;
    let (word, name) = line.split_once(' ').unwrap_or((line, ""));
    let note = json::parse(&LENIENT.decode(word.replace('\r', "")).ok()?)?.json;
    let config = ImageConfig {
        entry_point: note_list(&note, "EntryPoint")?,
        command: note_list(&note, "Command")?,
        working_directory: note.text_field("WorkingDirectory")?,
    };
    let pin = ImagePin {
        name: note.text_field("Name")?,
        image: note.text_field("Image")?,
    };
    Some((Note { config, pin }, name))
}

/// Reads the image and its configuration from the code of a stand-in. There is none in
/// the code of another function. A stand-in names its image by a digest, unless Tenka
/// could not know the name before the stack did.
pub fn parse_stand_in(code: &str) -> Option<(String, ImageConfig)> {
    let (note, name) = read_note(code)?;
    if name.is_empty() || name.contains(' ') {
        return None;
    }
    // Another parameter can have changed the name since then.
    let image = if note.pin.name == name {
        note.pin.image
    } else {
        name.into()
    };
    Some((image, note.config))
}

/// Reads the note in the code of a function in a prepared template.
fn stand_in_note(code: &Value) -> Option<Note> {
    let [_, parts] = items(code.at("ZipFile").at("Fn::Join")) else {
        return None;
    };
    let (note, _) = read_note(items(parts).first()?.text())?;
    Some(note)
}

/// The code of a stand-in for an image that somebody has found.
pub fn stand_in_code(config: &ImageConfig, pin: &ImagePin) -> String {
    format!("{}{}\n{FUNCTION_IMAGE}", mark(config, pin), pin.name)
}

/// The first line of a stand-in up to the name of its image.
fn mark(config: &ImageConfig, pin: &ImagePin) -> String {
    // A name with a digest says everything itself.
    let pin = Some(pin).filter(|pin| pin.name != pin.image);
    let list = |list: &Option<Vec<String>>| {
        let texts = list.as_ref().map(|list| list.iter().map(words).collect());
        texts.map(Value::Array)
    };
    let text = |text: &str| (!text.is_empty()).then(|| words(text));
    let fields = [
        ("EntryPoint", list(&config.entry_point)),
        ("Command", list(&config.command)),
        ("WorkingDirectory", text(&config.working_directory)),
        ("Name", pin.and_then(|pin| text(&pin.name))),
        ("Image", pin.and_then(|pin| text(&pin.image))),
    ];
    let fields: Vec<_> = fields
        .iter()
        .filter_map(|(name, value)| {
            let value = json::text(value.as_ref()?, Html::Escape);
            Some(format!("\"{name}\":{value}"))
        })
        .collect();
    let note = format!("{{{}}}", fields.join(","));
    format!("{IMAGE_MARK}{} ", general_purpose::STANDARD.encode(note))
}

impl ImageFunction {
    /// Takes the pin of the stand-in that the stack has. CloudFormation does not notice
    /// that a tag moved, so an update without a new name changes no image.
    pub fn keep(&mut self, present: &Template) {
        let code = present.resource(&self.id).at("Properties").at("Code");
        any_branch(code, &mut |code| {
            if let Some(note) = stand_in_note(code) {
                self.pin = note.pin;
            }
            false
        });
    }

    /// Replaces the image in the template of the function by one that asks Tenka to run
    /// it. `layer` is the ARN of `EGRESS_LAYER`. Every other property of the function
    /// stays.
    pub fn stand_in(&self, template: &mut Template, layer: &str) {
        let Some(properties) = template.properties_mut(&self.id) else {
            return;
        };
        let parts = Value::Array(vec![
            words(mark(&self.config, &self.pin)),
            self.source.clone(),
            words(format!("\n{FUNCTION_IMAGE}")),
        ]);
        let code = object([("Fn::Join", Value::Array(vec![words(""), parts]))]);
        self.set(properties, "PackageType", None);
        self.set(properties, "ImageConfig", None);
        self.set(properties, "Code", Some(object([("ZipFile", code)])));
        self.set(properties, "Runtime", Some(words("nodejs24.x")));
        self.set(properties, "Handler", Some(words("index.handler")));
        let layers = Value::Array(vec![words(layer)]);
        self.set(properties, "Layers", Some(layers));
    }

    fn set(&self, properties: &mut Object, name: &str, value: Option<Value>) {
        let Some(choice) = &self.choice else {
            match value {
                Some(value) => properties.insert(name.into(), value),
                None => properties.remove(name),
            };
            return;
        };
        let other = split(Some(choice), properties.at(name)).1.cloned();
        if value.is_none() && other.is_none() {
            properties.remove(name);
            return;
        }
        let none = || reference(NO_VALUE);
        let value = value.unwrap_or_else(none);
        let other = other.unwrap_or_else(none);
        let mut branches = vec![choice.name.clone(), value, other];
        if choice.otherwise {
            branches.swap(1, 2);
        }
        let choice = object([("Fn::If", Value::Array(branches))]);
        properties.insert(name.into(), choice);
    }
}
