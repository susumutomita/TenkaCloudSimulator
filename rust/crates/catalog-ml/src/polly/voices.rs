//! The voices of the pinned botocore 1.41.6 VoiceId enumeration with the
//! language, gender and engines that the Amazon Polly Developer Guide lists
//! for them, read on 2026-12-23. Newer voices of the guide that the pinned
//! model does not know are left out. This is reference data: no voice speaks.
use serde_json::{Value, json};

/// Voice, language, gender, engines (g generative, l long-form, n neural, s
/// standard) and the second language of a fully bilingual voice.
const VOICES: &[(&str, &str, &str, &str, &[&str])] = &[
    ("Aditi", "en-IN", "Female", "s", &["hi-IN"]),
    ("Adriano", "it-IT", "Male", "n", &[]),
    ("Amy", "en-GB", "Female", "gns", &[]),
    ("Andres", "es-MX", "Male", "gn", &[]),
    ("Aria", "en-NZ", "Female", "gn", &[]),
    ("Arlet", "ca-ES", "Female", "n", &[]),
    ("Arthur", "en-GB", "Male", "n", &[]),
    ("Astrid", "sv-SE", "Female", "s", &[]),
    ("Ayanda", "en-ZA", "Female", "gn", &[]),
    ("Bianca", "it-IT", "Female", "gns", &[]),
    ("Brian", "en-GB", "Male", "gns", &[]),
    ("Burcu", "tr-TR", "Female", "n", &[]),
    ("Camila", "pt-BR", "Female", "gns", &[]),
    ("Carla", "it-IT", "Female", "s", &[]),
    ("Carmen", "ro-RO", "Female", "s", &[]),
    ("Celine", "fr-FR", "Female", "gs", &[]),
    ("Chantal", "fr-CA", "Female", "s", &[]),
    ("Conchita", "es-ES", "Female", "s", &[]),
    ("Cristiano", "pt-PT", "Male", "s", &[]),
    ("Daniel", "de-DE", "Male", "gn", &[]),
    ("Danielle", "en-US", "Female", "gln", &[]),
    ("Dora", "is-IS", "Female", "s", &[]),
    ("Elin", "sv-SE", "Female", "n", &[]),
    ("Emma", "en-GB", "Female", "ns", &[]),
    ("Enrique", "es-ES", "Male", "s", &[]),
    ("Ewa", "pl-PL", "Female", "gs", &[]),
    ("Filiz", "tr-TR", "Female", "s", &[]),
    ("Gabrielle", "fr-CA", "Female", "gn", &[]),
    ("Geraint", "en-GB-WLS", "Male", "s", &[]),
    ("Giorgio", "it-IT", "Male", "s", &[]),
    ("Gregory", "en-US", "Male", "ln", &[]),
    ("Gwyneth", "cy-GB", "Female", "s", &[]),
    ("Hala", "ar-AE", "Female", "n", &[]),
    ("Hannah", "de-AT", "Female", "gn", &[]),
    ("Hans", "de-DE", "Male", "s", &[]),
    ("Hiujin", "yue-CN", "Female", "n", &[]),
    ("Ida", "nb-NO", "Female", "n", &[]),
    ("Ines", "pt-PT", "Female", "ns", &[]),
    ("Isabelle", "fr-BE", "Female", "gn", &[]),
    ("Ivy", "en-US", "Female", "ns", &[]),
    ("Jacek", "pl-PL", "Male", "s", &[]),
    ("Jan", "pl-PL", "Male", "s", &[]),
    ("Jasmine", "en-SG", "Female", "gn", &[]),
    ("Jihye", "ko-KR", "Female", "n", &[]),
    ("Jitka", "cs-CZ", "Female", "n", &[]),
    ("Joanna", "en-US", "Female", "gns", &[]),
    ("Joey", "en-US", "Male", "ns", &[]),
    ("Justin", "en-US", "Male", "n", &[]),
    ("Kajal", "en-IN", "Female", "gn", &["hi-IN"]),
    ("Karl", "is-IS", "Male", "s", &[]),
    ("Kazuha", "ja-JP", "Female", "n", &[]),
    ("Kendra", "en-US", "Female", "ns", &[]),
    ("Kevin", "en-US", "Male", "n", &[]),
    ("Kimberly", "en-US", "Female", "ns", &[]),
    ("Laura", "nl-NL", "Female", "gn", &[]),
    ("Lea", "fr-FR", "Female", "gns", &[]),
    ("Liam", "fr-CA", "Male", "gn", &[]),
    ("Lisa", "nl-BE", "Female", "gn", &[]),
    ("Liv", "nb-NO", "Female", "s", &[]),
    ("Lotte", "nl-NL", "Female", "s", &[]),
    ("Lucia", "es-ES", "Female", "gns", &[]),
    ("Lupe", "es-US", "Female", "gns", &[]),
    ("Mads", "da-DK", "Male", "s", &[]),
    ("Maja", "pl-PL", "Female", "s", &[]),
    ("Marlene", "de-DE", "Female", "s", &[]),
    ("Mathieu", "fr-FR", "Male", "s", &[]),
    ("Matthew", "en-US", "Male", "gns", &[]),
    ("Maxim", "ru-RU", "Male", "s", &[]),
    ("Mia", "es-MX", "Female", "gns", &[]),
    ("Miguel", "es-US", "Male", "s", &[]),
    ("Mizuki", "ja-JP", "Female", "s", &[]),
    ("Naja", "da-DK", "Female", "s", &[]),
    ("Niamh", "en-IE", "Female", "gn", &[]),
    ("Nicole", "en-AU", "Female", "s", &[]),
    ("Ola", "pl-PL", "Female", "gn", &[]),
    ("Olivia", "en-AU", "Female", "gn", &[]),
    ("Pedro", "es-US", "Male", "gn", &[]),
    ("Penelope", "es-US", "Female", "s", &[]),
    ("Raveena", "en-IN", "Female", "s", &[]),
    ("Remi", "fr-FR", "Male", "gn", &[]),
    ("Ricardo", "pt-BR", "Male", "s", &[]),
    ("Ruben", "nl-NL", "Male", "s", &[]),
    ("Russell", "en-AU", "Male", "gs", &[]),
    ("Ruth", "en-US", "Female", "gln", &[]),
    ("Sabrina", "de-CH", "Female", "gn", &[]),
    ("Salli", "en-US", "Female", "gns", &[]),
    ("Seoyeon", "ko-KR", "Female", "gns", &[]),
    ("Sergio", "es-ES", "Male", "gn", &[]),
    ("Sofie", "da-DK", "Female", "n", &[]),
    ("Stephen", "en-US", "Male", "gn", &[]),
    ("Suvi", "fi-FI", "Female", "gn", &[]),
    ("Takumi", "ja-JP", "Male", "ns", &[]),
    ("Tatyana", "ru-RU", "Female", "s", &[]),
    ("Thiago", "pt-BR", "Male", "n", &[]),
    ("Tomoko", "ja-JP", "Female", "n", &[]),
    ("Vicki", "de-DE", "Female", "gns", &[]),
    ("Vitoria", "pt-BR", "Female", "ns", &[]),
    ("Zayd", "ar-AE", "Male", "n", &[]),
    ("Zeina", "arb", "Female", "s", &[]),
    ("Zhiyu", "cmn-CN", "Female", "ns", &[]),
];

/// Engines in the order of the replies, with the Regions of this simulator
/// that offer each. No Region means all of them.
const ENGINES: [(&str, char, &[&str]); 4] = [
    (
        "generative",
        'g',
        &["us-east-1", "us-west-2", "ap-northeast-1"],
    ),
    ("long-form", 'l', &["us-east-1"]),
    ("neural", 'n', &[]),
    ("standard", 's', &[]),
];

/// The published spelling of a voice whose ID is its ASCII form.
fn name(id: &str) -> &str {
    match id {
        "Andres" => "Andrés",
        "Celine" => "Céline",
        "Dora" => "Dóra",
        "Ines" => "Inês",
        "Lea" => "Léa",
        "Penelope" => "Penélope",
        "Remi" => "Rémi",
        "Vitoria" => "Vitória",
        _ => id,
    }
}

/// The words that the replies of AWS use, such as "British English".
fn language_name(code: &str) -> &'static str {
    match code {
        "ar-AE" => "Gulf Arabic",
        "arb" => "Arabic",
        "ca-ES" => "Catalan",
        "cmn-CN" => "Chinese Mandarin",
        "cs-CZ" => "Czech",
        "cy-GB" => "Welsh",
        "da-DK" => "Danish",
        "de-AT" => "Austrian German",
        "de-CH" => "Swiss German",
        "de-DE" => "German",
        "en-AU" => "Australian English",
        "en-GB" => "British English",
        "en-GB-WLS" => "Welsh English",
        "en-IE" => "Irish English",
        "en-IN" => "Indian English",
        "en-NZ" => "New Zealand English",
        "en-SG" => "Singaporean English",
        "en-US" => "US English",
        "en-ZA" => "South African English",
        "es-ES" => "Castilian Spanish",
        "es-MX" => "Mexican Spanish",
        "es-US" => "US Spanish",
        "fi-FI" => "Finnish",
        "fr-BE" => "Belgian French",
        "fr-CA" => "Canadian French",
        "fr-FR" => "French",
        "is-IS" => "Icelandic",
        "it-IT" => "Italian",
        "ja-JP" => "Japanese",
        "ko-KR" => "Korean",
        "nb-NO" => "Norwegian",
        "nl-BE" => "Belgian Dutch",
        "nl-NL" => "Dutch",
        "pl-PL" => "Polish",
        "pt-BR" => "Brazilian Portuguese",
        "pt-PT" => "Portuguese",
        "ro-RO" => "Romanian",
        "ru-RU" => "Russian",
        "sv-SE" => "Swedish",
        "tr-TR" => "Turkish",
        "yue-CN" => "Cantonese",
        _ => "",
    }
}

/// The voices of a Region that DescribeVoices selects, ordered by ID.
pub(crate) fn describe(region: &str, input: &Value) -> Vec<Value> {
    let wanted = input["Engine"].as_str();
    let language = input["LanguageCode"].as_str();
    let additional = input["IncludeAdditionalLanguageCodes"] == true;
    VOICES
        .iter()
        .filter(|(_, code, _, _, also)| {
            language.is_none_or(|wanted| *code == wanted || (additional && also.contains(&wanted)))
        })
        .filter_map(|&(id, code, gender, letters, also)| {
            let engines = ENGINES
                .iter()
                .filter(|(_, letter, regions)| {
                    letters.contains(*letter) && (regions.is_empty() || regions.contains(&region))
                })
                .map(|(engine, _, _)| *engine)
                .collect::<Vec<_>>();
            if wanted.is_some_and(|wanted| !engines.contains(&wanted)) {
                return None;
            }
            let mut voice = json!({
                "Id": id, "Name": name(id), "Gender": gender, "LanguageCode": code,
                "LanguageName": language_name(code), "SupportedEngines": engines,
            });
            if !also.is_empty() {
                voice["AdditionalLanguageCodes"] = json!(also);
            }
            Some(voice)
        })
        .collect()
}
