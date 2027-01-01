//! Which elements a resource of the served FHIR R4 types may carry. The tables
//! follow the R4 structure definitions. They are not a FHIR validator:
//! profiles, invariants, terminology and the content of the types without a
//! table are not checked.
use std::{collections::BTreeMap, sync::LazyLock};

#[derive(Clone, Copy)]
pub struct Element {
    pub kind: &'static str,
    pub list: bool,
    pub required: bool,
    pub codes: &'static [&'static str],
    /// The element with alternatives that this alternative belongs to.
    pub choice: &'static str,
}

const fn one(kind: &'static str) -> Element {
    Element {
        kind,
        list: false,
        required: false,
        codes: &[],
        choice: "",
    }
}
const fn need(kind: &'static str) -> Element {
    Element {
        required: true,
        ..one(kind)
    }
}
const fn many(kind: &'static str) -> Element {
    Element {
        list: true,
        ..one(kind)
    }
}
const fn code(codes: &'static [&'static str]) -> Element {
    Element {
        codes,
        ..one("code")
    }
}

type Elements = &'static [(&'static str, Element)];
/// An element with the types of its alternatives.
type Choices = &'static [(&'static str, &'static str, &'static [&'static str])];

const RESOURCE: Elements = &[
    ("resourceType", need("code")),
    ("id", one("id")),
    ("meta", one("Meta")),
    ("language", one("code")),
    ("text", one("Narrative")),
    ("extension", many("Extension")),
    ("identifier", many("Identifier")),
];
const DATATYPE: Elements = &[("id", one("string")), ("extension", many("Extension"))];

// contained, implicitRules, modifierExtension and meta.profile are absent on
// purpose: they change what a resource means and would have to be understood.
const PATIENT: Elements = &[
    ("active", one("boolean")),
    ("name", many("HumanName")),
    ("telecom", many("ContactPoint")),
    ("gender", code(&["male", "female", "other", "unknown"])),
    ("birthDate", one("date")),
    ("address", many("Address")),
    ("maritalStatus", one("CodeableConcept")),
    ("photo", many("Attachment")),
    ("contact", many("BackboneElement")),
    ("communication", many("BackboneElement")),
    ("generalPractitioner", many("Reference")),
    ("managingOrganization", one("Reference")),
    ("link", many("BackboneElement")),
];
const ENCOUNTER: Elements = &[
    (
        "status",
        Element {
            required: true,
            ..code(&[
                "planned",
                "arrived",
                "triaged",
                "in-progress",
                "onleave",
                "finished",
                "cancelled",
                "entered-in-error",
                "unknown",
            ])
        },
    ),
    ("statusHistory", many("BackboneElement")),
    ("class", need("Coding")),
    ("classHistory", many("BackboneElement")),
    ("type", many("CodeableConcept")),
    ("serviceType", one("CodeableConcept")),
    ("priority", one("CodeableConcept")),
    ("subject", one("Reference")),
    ("episodeOfCare", many("Reference")),
    ("basedOn", many("Reference")),
    ("participant", many("BackboneElement")),
    ("appointment", many("Reference")),
    ("period", one("Period")),
    ("length", one("Quantity")),
    ("reasonCode", many("CodeableConcept")),
    ("reasonReference", many("Reference")),
    ("diagnosis", many("BackboneElement")),
    ("account", many("Reference")),
    ("hospitalization", one("BackboneElement")),
    ("location", many("BackboneElement")),
    ("serviceProvider", one("Reference")),
    ("partOf", one("Reference")),
];
const OBSERVATION: Elements = &[
    ("basedOn", many("Reference")),
    ("partOf", many("Reference")),
    (
        "status",
        Element {
            required: true,
            ..code(&[
                "registered",
                "preliminary",
                "final",
                "amended",
                "corrected",
                "cancelled",
                "entered-in-error",
                "unknown",
            ])
        },
    ),
    ("category", many("CodeableConcept")),
    ("code", need("CodeableConcept")),
    ("subject", one("Reference")),
    ("focus", many("Reference")),
    ("encounter", one("Reference")),
    ("issued", one("instant")),
    ("performer", many("Reference")),
    ("dataAbsentReason", one("CodeableConcept")),
    ("interpretation", many("CodeableConcept")),
    ("note", many("Annotation")),
    ("bodySite", one("CodeableConcept")),
    ("method", one("CodeableConcept")),
    ("specimen", one("Reference")),
    ("device", one("Reference")),
    ("referenceRange", many("BackboneElement")),
    ("hasMember", many("Reference")),
    ("derivedFrom", many("Reference")),
    ("component", many("BackboneElement")),
];
const CONDITION: Elements = &[
    ("clinicalStatus", one("CodeableConcept")),
    ("verificationStatus", one("CodeableConcept")),
    ("category", many("CodeableConcept")),
    ("severity", one("CodeableConcept")),
    ("code", one("CodeableConcept")),
    ("bodySite", many("CodeableConcept")),
    ("subject", need("Reference")),
    ("encounter", one("Reference")),
    ("recordedDate", one("dateTime")),
    ("recorder", one("Reference")),
    ("asserter", one("Reference")),
    ("stage", many("BackboneElement")),
    ("evidence", many("BackboneElement")),
    ("note", many("Annotation")),
];
const QUANTITY: Elements = &[
    ("value", one("decimal")),
    ("comparator", code(&["<", "<=", ">=", ">"])),
    ("unit", one("string")),
    ("system", one("uri")),
    ("code", one("code")),
];
const SPANS: &[&str] = &["dateTime", "Age", "Period", "Range", "string"];

const RESOURCES: &[(&str, Elements, Choices)] = &[
    (
        "Patient",
        PATIENT,
        &[
            ("deceased", "deceased[x]", &["boolean", "dateTime"]),
            ("multipleBirth", "multipleBirth[x]", &["boolean", "integer"]),
        ],
    ),
    ("Encounter", ENCOUNTER, &[]),
    (
        "Observation",
        OBSERVATION,
        &[
            // effectiveTiming is absent: a search by date could not find it.
            (
                "effective",
                "effective[x]",
                &["dateTime", "Period", "instant"],
            ),
            (
                "value",
                "value[x]",
                &[
                    "Quantity",
                    "CodeableConcept",
                    "string",
                    "boolean",
                    "integer",
                    "Range",
                    "Ratio",
                    "SampledData",
                    "time",
                    "dateTime",
                    "Period",
                ],
            ),
        ],
    ),
    (
        "Condition",
        CONDITION,
        &[
            ("onset", "onset[x]", SPANS),
            ("abatement", "abatement[x]", SPANS),
        ],
    ),
];
const DATATYPES: &[(&str, Elements, Choices)] = &[
    (
        "Meta",
        &[
            ("versionId", one("id")),
            ("lastUpdated", one("instant")),
            ("source", one("uri")),
            ("security", many("Coding")),
            ("tag", many("Coding")),
        ],
        &[],
    ),
    (
        "Identifier",
        &[
            (
                "use",
                code(&["usual", "official", "temp", "secondary", "old"]),
            ),
            ("type", one("CodeableConcept")),
            ("system", one("uri")),
            ("value", one("string")),
            ("period", one("Period")),
            ("assigner", one("Reference")),
        ],
        &[],
    ),
    (
        "HumanName",
        &[
            (
                "use",
                code(&[
                    "usual",
                    "official",
                    "temp",
                    "nickname",
                    "anonymous",
                    "old",
                    "maiden",
                ]),
            ),
            ("text", one("string")),
            ("family", one("string")),
            ("given", many("string")),
            ("prefix", many("string")),
            ("suffix", many("string")),
            ("period", one("Period")),
        ],
        &[],
    ),
    (
        "ContactPoint",
        &[
            (
                "system",
                code(&["phone", "fax", "email", "pager", "url", "sms", "other"]),
            ),
            ("value", one("string")),
            ("use", code(&["home", "work", "temp", "old", "mobile"])),
            ("rank", one("integer")),
            ("period", one("Period")),
        ],
        &[],
    ),
    (
        "Address",
        &[
            ("use", code(&["home", "work", "temp", "old", "billing"])),
            ("type", code(&["postal", "physical", "both"])),
            ("text", one("string")),
            ("line", many("string")),
            ("city", one("string")),
            ("district", one("string")),
            ("state", one("string")),
            ("postalCode", one("string")),
            ("country", one("string")),
            ("period", one("Period")),
        ],
        &[],
    ),
    (
        "CodeableConcept",
        &[("coding", many("Coding")), ("text", one("string"))],
        &[],
    ),
    (
        "Coding",
        &[
            ("system", one("uri")),
            ("version", one("string")),
            ("code", one("code")),
            ("display", one("string")),
            ("userSelected", one("boolean")),
        ],
        &[],
    ),
    (
        "Reference",
        &[
            ("reference", one("string")),
            ("type", one("uri")),
            ("identifier", one("Identifier")),
            ("display", one("string")),
        ],
        &[],
    ),
    (
        "Period",
        &[("start", one("dateTime")), ("end", one("dateTime"))],
        &[],
    ),
    ("Quantity", QUANTITY, &[]),
    ("Age", QUANTITY, &[]),
    (
        "Range",
        &[("low", one("Quantity")), ("high", one("Quantity"))],
        &[],
    ),
    (
        "Ratio",
        &[
            ("numerator", one("Quantity")),
            ("denominator", one("Quantity")),
        ],
        &[],
    ),
    (
        "Annotation",
        &[("time", one("dateTime")), ("text", need("string"))],
        &[("author", "author[x]", &["Reference", "string"])],
    ),
];
/// The content of these types is stored as sent. Only the JSON rules of FHIR
/// apply to it.
const OPEN: &[&str] = &[
    "BackboneElement",
    "Narrative",
    "Extension",
    "Attachment",
    "SampledData",
];

pub enum Type {
    Open,
    Table(BTreeMap<String, Element>),
}

static TYPES: LazyLock<BTreeMap<&'static str, Type>> = LazyLock::new(|| {
    let tables = [(RESOURCES, RESOURCE), (DATATYPES, DATATYPE)];
    let tables = tables.into_iter().flat_map(|(tables, common)| {
        tables.iter().map(move |&(name, own, choices)| {
            let mut table = own
                .iter()
                .chain(common)
                .map(|&(name, element)| (name.to_owned(), element))
                .collect::<BTreeMap<_, _>>();
            for &(name, choice, kinds) in choices {
                for kind in kinds {
                    let (first, rest) = kind.split_at(1);
                    let member = format!("{name}{}{rest}", first.to_ascii_uppercase());
                    table.insert(
                        member,
                        Element {
                            choice,
                            ..one(kind)
                        },
                    );
                }
            }
            (name, Type::Table(table))
        })
    });
    OPEN.iter()
        .map(|&name| (name, Type::Open))
        .chain(tables)
        .collect()
});

/// The accepted elements of a resource type or datatype, if it is served.
pub fn of(kind: &str) -> Option<&'static Type> {
    TYPES.get(kind)
}
