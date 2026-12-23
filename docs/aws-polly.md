# Amazon Polly

The simulator implements the four pronunciation lexicon operations and the voice list of the pinned Amazon Polly model (botocore 1.41.6, REST JSON). Lexicons are stored in the team's SQLite database; the voices are reference data. It has no speech engine and produces no audio. Everything that would need one is refused with HTTP 501 `UnknownOperationException`.

| Operation | Behavior |
| --- | --- |
| PutLexicon | Validates the document, then creates the lexicon or replaces the one of the same name in the request Region. [PutLexicon](https://docs.aws.amazon.com/polly/latest/dg/API_PutLexicon.html) |
| GetLexicon | Returns the stored content and the attributes derived from it. [GetLexicon](https://docs.aws.amazon.com/polly/latest/dg/API_GetLexicon.html) |
| ListLexicons | Returns every lexicon of the Region ordered by name, in one page. [ListLexicons](https://docs.aws.amazon.com/polly/latest/dg/API_ListLexicons.html) |
| DeleteLexicon | Removes the lexicon. A missing name returns `LexiconNotFoundException` (HTTP 404). [DeleteLexicon](https://docs.aws.amazon.com/polly/latest/dg/API_DeleteLexicon.html) |
| DescribeVoices | Returns the published voices of the request Region with their language, gender and engines, filtered by `Engine` and `LanguageCode`. No listed voice can speak here. [DescribeVoices](https://docs.aws.amazon.com/polly/latest/dg/API_DescribeVoices.html) |

## Validation and limits

Limits come from the [Polly quotas page](https://docs.aws.amazon.com/polly/latest/dg/limits.html) and the [General Reference](https://docs.aws.amazon.com/general/latest/gr/pol.html), read on 2026-12-10.

- Name: `[0-9A-Za-z]{1,20}`, case sensitive. A name that does not match is refused by the shared request validation with `ValidationException` (HTTP 400); the model's `InvalidLexiconException` documentation mentions a misspelled lexicon name, but the real service's answer to a name that breaks the pattern is unverified.
- At most 100 lexicons per Region (`MaxLexiconsNumberExceededException`); replacing an existing name is always allowed.
- At most 40,000 characters per lexicon, counted as Unicode code points (`LexiconSizeExceededException`). Earlier simulator releases used 4,000.
- At most 100 characters in each `phoneme` or `alias` (`MaxLexemeLengthExceededException`).
- The content must be a well-formed [W3C PLS 1.0](https://www.w3.org/TR/pronunciation-lexicon/) document: a single `lexicon` root in the PLS namespace with `version="1.0"`, an `alphabet` and an `xml:lang`, and every `lexeme` holding at least one `grapheme` and at least one `phoneme` or `alias` (`InvalidLexiconException`). A document with no lexemes is accepted, as the specification allows.
- `alphabet` (and a `phoneme` `alphabet` override) must be `ipa` or `x-sampa` (`UnsupportedPlsAlphabetException`). `xml:lang` must be one of the 42 codes of the pinned `LanguageCode` enumeration or the bare code `en`, which the model's documentation of `LexiconAttributes.LanguageCode` describes ("A lexicon with a language code such as \"en\" would be applied to all English languages"). `LanguageCode` reports the code as written. Other bare codes such as `fr` are refused (`UnsupportedPlsLanguageException`); whether the real service accepts them is unverified.

Not verified against the real service: whether it also requires `version`, whether it rejects a `lexeme` without a pronunciation, whether a `phoneme` alphabet override is checked, whether other bare language codes are accepted, and whether it trims the whitespace around a `phoneme` or `alias` before applying the 100-character limit. A new `PutLexicon` accepts a leading byte order mark but refuses text before the root element, which the earlier release ignored. The simulator applies the PLS specification strictly in these cases and counts the text exactly as written, including pretty-printing whitespace. No official source limits the length of a `grapheme`, so the simulator does not.

The attributes `Alphabet`, `LanguageCode`, `LexemesCount` (the `lexeme` elements), `Size` (characters), `LexiconArn` and `LastModified` are derived from the stored document and the engine clock when it is stored, and they survive a restart. `ListLexicons` never returns a `NextToken`, so any supplied token is refused with `InvalidNextTokenException`; the official page size is not documented, and the 100-lexicon quota keeps the result to one page.

Lexicons are stored in their own table (`aws_polly_lexicons`) because one may exceed the 64 KiB limit of a shared catalog row. A database written by an earlier release, which stored lexicons as shared catalog rows, is migrated when the simulator starts, in one transaction. Each stored lexicon is read exactly as that release read it (the same `xml.Unmarshal` structure and the same alphabet, language, lexeme and 100-character rules), so a lexicon it accepted is kept even when the current rules would refuse it: no `version`, text before or content after the root element, a byte order mark, a `phoneme` alphabet override, markup inside an `alias`, or a namespaced `alphabet` attribute. A migrated lexicon is served as stored with its attributes derived; a later `PutLexicon` of it applies the current rules. A row that release could not have written, or whose stored document is damaged, never stops start-up: it is left untouched, reported with its name and Region in the simulator's log and not served. A migrated lexicon without a stored modification time takes the engine clock.

## Voices

The list holds the 100 voices of the pinned model's `VoiceId` enumeration. Their name, language code, gender and engines are those of the guide's [Available voices](https://docs.aws.amazon.com/polly/latest/dg/available-voices.html) table, read on 2026-12-23. The table agrees with the separate [standard](https://docs.aws.amazon.com/polly/latest/dg/standard-voices.html), [neural](https://docs.aws.amazon.com/polly/latest/dg/neural-voices.html), [long-form](https://docs.aws.amazon.com/polly/latest/dg/long-form-voices.html) and [generative](https://docs.aws.amazon.com/polly/latest/dg/generative-voices.html) pages except for three voices: the standard page lists Kevin where the table lists Matthew, and it lists Filiz as male where the table has female. The simulator follows the table.

- **Language names.** `LanguageName` uses the words of the sample responses AWS publishes, which differ from the table's headings: "British English" (the DescribeVoices example of the pinned model), "US English" (the CLI exercise in the [archived source of the guide](https://github.com/awsdocs/amazon-polly-developer-guide/blob/master/doc_source/get-started-cli-exercise.md)), "Norwegian" and "Polish" (the [AWS code examples](https://github.com/awsdocs/aws-doc-sdk-examples/blob/main/python/example_code/polly/test/test_polly_wrapper.py)). A language that the guide names with one word, such as Japanese or French, keeps it. Gulf Arabic, Belgian French, Canadian French, Castilian, Mexican and US Spanish, Brazilian Portuguese, Irish, Indian, New Zealand and South African English, Belgian Dutch and Cantonese are the words of the guide's [document history](https://docs.aws.amazon.com/polly/latest/dg/doc-history.html).
- **Engines per Region.** The four engine pages name their Regions. Of the simulator's Regions, standard and neural are offered in all four, generative in us-east-1, us-west-2 and ap-northeast-1, and long-form in us-east-1. `SupportedEngines` holds only the engines of the request Region.
- **Filters.** `Engine` and `LanguageCode` combine. `IncludeAdditionalLanguageCodes` true also returns bilingual voices that speak the language in addition to their own; without it they are returned for their own language only.
- **Bilingual voices.** `AdditionalLanguageCodes` is `hi-IN` for Aditi and Kajal. The guide also marks Hala and Zayd as bilingual but does not name their second language, so the member is absent for them.
- **Left out.** The guide lists 19 voices that the pinned model does not know: Alba, Ambre, Arjun, Beatrice, Carlos, Carolina, Curtis, Florian, Hyunduk, Kenneth, Kiara, Lennart, Leo, Lorenzo, Nate, Patrick, Raúl, Tiffany and Tina. The members `Arn`, `Origin`, `Status` and the others that the current API reference adds for custom voices are not in the pinned model either.
- **Paging.** One page ordered by ID (a simulator choice). No `NextToken` is issued, so any supplied token is refused with `InvalidNextTokenException`.

Not verified against the real service: every `LanguageName` except British English, US English, Norwegian and Polish, which published responses show. The document history is prose, not a response, and seven names follow the same form without any official text (Australian, Welsh and Singaporean English, Austrian and Swiss German, Chinese Mandarin, and Portuguese for pt-PT). Also not verified: the order of the voices and of `SupportedEngines`, and the page size.

## Authorization

`PutLexicon`, `GetLexicon` and `DeleteLexicon` are authorized as `polly:<Operation>` on `arn:aws:polly:<region>:000000000000:lexicon/<name>`. `ListLexicons` and `DescribeVoices` are authorized on `*`. Authorization precedes any lookup, so a denied caller cannot tell whether a lexicon exists. A refused call changes nothing. Condition keys on tags are not evaluated because lexicons have no tags here. [IAM actions](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonpolly.html)

## What is refused, and why

| Operation | Result |
| --- | --- |
| SynthesizeSpeech | HTTP 501. No audio is produced; the Go standard library has no speech engine and a fake would not meet the API contract. |
| StartSpeechSynthesisTask, GetSpeechSynthesisTask, ListSpeechSynthesisTasks | HTTP 501. No task is created or reported completed, and nothing is written to S3. |
| Operations newer than the pinned model (voice cloning, streaming synthesis, tagging) | Not implemented. |

Stored lexicons are never applied to any speech.

## Console

Open **AWS service catalog**, select **Amazon Polly**. The panel lists the Region's lexicons with their derived attributes, loads one into the editor, saves (creating or replacing) and deletes. A second table lists the Region's voices with a text filter. The panel states that synthesis is unavailable and that no listed voice can speak.
