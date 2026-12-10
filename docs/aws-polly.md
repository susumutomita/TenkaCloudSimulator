# Amazon Polly

The simulator implements the four pronunciation lexicon operations of the pinned Amazon Polly model (botocore 1.41.6, REST JSON) against the team's SQLite database. It has no speech engine and produces no audio. Everything that would need one is refused with HTTP 501 `UnknownOperationException`.

| Operation | Behavior |
| --- | --- |
| PutLexicon | Validates the document, then creates the lexicon or replaces the one of the same name in the request Region. [PutLexicon](https://docs.aws.amazon.com/polly/latest/dg/API_PutLexicon.html) |
| GetLexicon | Returns the stored content and the attributes derived from it. [GetLexicon](https://docs.aws.amazon.com/polly/latest/dg/API_GetLexicon.html) |
| ListLexicons | Returns every lexicon of the Region ordered by name, in one page. [ListLexicons](https://docs.aws.amazon.com/polly/latest/dg/API_ListLexicons.html) |
| DeleteLexicon | Removes the lexicon. A missing name returns `LexiconNotFoundException` (HTTP 404). [DeleteLexicon](https://docs.aws.amazon.com/polly/latest/dg/API_DeleteLexicon.html) |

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

## Authorization

`PutLexicon`, `GetLexicon` and `DeleteLexicon` are authorized as `polly:<Operation>` on `arn:aws:polly:<region>:000000000000:lexicon/<name>`. `ListLexicons` is authorized on `*`. Authorization precedes any lookup, so a denied caller cannot tell whether a lexicon exists. A refused call changes nothing. Condition keys on tags are not evaluated because lexicons have no tags here. [IAM actions](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonpolly.html)

## What is refused, and why

| Operation | Result |
| --- | --- |
| SynthesizeSpeech | HTTP 501. No audio is produced; the Go standard library has no speech engine and a fake would not meet the API contract. |
| StartSpeechSynthesisTask, GetSpeechSynthesisTask, ListSpeechSynthesisTasks | HTTP 501. No task is created or reported completed, and nothing is written to S3. |
| DescribeVoices | HTTP 501. The pinned model lists voice identifiers but not each voice's language, gender or engines, and voices that cannot speak would mislead. |
| Operations newer than the pinned model (voice cloning, streaming synthesis, tagging) | Not implemented. |

Stored lexicons are never applied to any speech.

## Console

Open **AWS service catalog**, select **Amazon Polly**. The panel lists the Region's lexicons with their derived attributes, loads one into the editor, saves (creating or replacing) and deletes. It states that synthesis is unavailable.
