# Amazon Lex V2

Amazon Lex V2 in the simulator builds a bot's intents, custom slot types and slots into a locale, publishes numbered bot versions behind aliases, and runs text conversations against an alias with a fixed, documented dialog. No machine learning model, speech, Lambda function or external engine exists. Intents are recognized by matching sample utterances word for word. Required slots are elicited with their prompts, and an intent ends as ReadyForFulfillment. Issue #175 asks for "bots, versions, aliases and sessions; build a limited intent/slot model and execute deterministic dialog transitions"; that is what this page describes.

Two catalog services serve it, both signed as `lex` (pinned botocore 1.41.6, API version 2020-08-07, REST JSON):

- `lexv2-models` (Amazon Lex Model Building V2), endpoint prefix `models-v2-lex`;
- `lexv2-runtime` (Amazon Lex Runtime V2), endpoint prefix `runtime-v2-lex`.

Each team keeps its own process, SQLite database and token authority, and Regions are isolated.

## Operations

| Area | Operations | Local behaviour |
| --- | --- | --- |
| Bots | CreateBot, DescribeBot, ListBots, UpdateBot, DeleteBot | Stored configuration, always `Available`. CreateBot and UpdateBot check `iam:PassRole` on `roleArn`. UpdateBot replaces the settings, so the console sends every current value, and an edit of any field needs that permission. Deleting a bot deletes everything under it. |
| Locales | CreateBotLocale, DescribeBotLocale, ListBotLocales, UpdateBotLocale, DeleteBotLocale, BuildBotLocale | DRAFT only. A build snapshots the DRAFT definition: `Building` for 3 seconds, then `Built` or `Failed`. |
| Intents, slot types, slots | Create, Describe, List, Update and Delete of each | DRAFT only, in their own tables. Every locale also lists `AMAZON.FallbackIntent` (`FALLBCKINT`). |
| Versions | CreateBotVersion, DescribeBotVersion, ListBotVersions, DeleteBotVersion | A version copies the last successful build of each requested DRAFT locale, or the locale of an earlier version, with the bot's settings. |
| Aliases | CreateBotAlias, DescribeBotAlias, ListBotAliases, UpdateBotAlias, DeleteBotAlias | An alias names an existing numbered version and enables locales the version holds. UpdateBotAlias replaces the alias: an optional member that is left out is removed. |
| Tags | TagResource, UntagResource, ListTagsForResource | Bots and aliases. |
| Runtime | RecognizeText, GetSession, DeleteSession | The dialog below, against the version an alias names. |

Every other operation of the two pinned models answers HTTP 501 `UnknownOperationException`, among them PutSession, RecognizeUtterance and StartConversation, custom vocabularies, imports and exports, replicas, resource policies, recommendations, resource generation, test sets, analytics and the built-in intent and slot type lists.

## The dialog

RecognizeText reads the definition of the version the alias names (never the DRAFT) and applies these rules:

1. With no intent in progress, the input is split into words and the punctuation `. , ! ? ; :` around words is dropped. The input selects the first intent, in name order, one of whose sample utterances it matches word for word, ignoring letter case. A `{Slot}` in an utterance takes the fewest words, from one up, that resolve to a value of the slot's type. No match selects `AMAZON.FallbackIntent`.
2. A custom slot type resolves a value that equals one of its values or synonyms, ignoring case and the punctuation around words. With `TopResolution` the interpreted value is the slot type value; with `OriginalValue` (the documented default) it is what the user said. `resolvedValues` holds the slot type value. `AMAZON.Number` resolves a number written in digits, with an optional sign and decimals; words such as "three" are not converted.
3. The next required slot without a value, in `slotPriorities` order and then in creation order, is elicited with its prompt: dialog action `ElicitSlot`, intent state `InProgress`. Optional slots are filled only from an utterance and never elicited.
4. While a slot is elicited, the whole input must resolve to its type. Otherwise the same prompt is sent again, up to the prompt's `maxRetries` times. After that, the dialog moves to `AMAZON.FallbackIntent`, as the "AMAZON.FallbackIntent" page of the developer guide documents.
5. When every required slot has a value, the intent state is `ReadyForFulfillment` and the dialog action is `Close`. The simulator runs no Lambda function and fulfils nothing, so it never reports `Fulfilled`. It also never sends the intent's closing response, which the model describes as the statement sent "when the intent is successfully fulfilled". `AMAZON.FallbackIntent` also closes as `ReadyForFulfillment`, with no message. The next input after a `Close` starts a new intent.

The intent state and dialog action values, and the meaning of each, are the ones the pinned runtime model documents for `Intent.state` and `DialogAction.type`. The developer guide pages that describe conversation flows ("Conversation flow", "Building conversations", "Designing a conversation flow" and the utterance page) returned no content when they were read for this work. The order of the steps above, and the matching and resolution rules, are therefore the simulator's own deterministic choices, not AWS behaviour that was checked.

Sessions are kept per bot, alias, locale and session ID. A session expires `idleSessionTTLInSeconds` after its last use, using the value the bot had when the version was created (60 to 86,400 seconds per the CreateBot reference). Expiry is evaluated on read. An expired session is gone for GetSession and DeleteSession (ResourceNotFoundException), and RecognizeText starts it again. Expired sessions of a bot are removed by its next RecognizeText, and every session is removed with its alias or bot.

`sessionState.sessionAttributes` is stored and returned, and `requestAttributes` is returned. Keys in the reserved `x-amz-lex:` namespace and every other `sessionState` member are refused, so a caller cannot set the dialog. Interpretations hold the chosen intent only, without `nluConfidence` or sentiment. Slots without a value are left out of the slots map (AWS lists them with null). `confirmationState` is always `None`.

## Decisions taken from the official model and documentation

- Members, required members, patterns, ranges, error shapes and their HTTP status come from the pinned models. Missing bots, locales, intents, slots and slot types on the write operations answer `PreconditionFailedException` (HTTP 412), the code those operations model. A duplicate name answers `ConflictException` (409) and a quota `ServiceQuotaExceededException` (402). Describe operations answer `ResourceNotFoundException` (404). The list operations model no not-found error, so a missing parent there is `ValidationException` (400). The runtime answers `ResourceNotFoundException` for a missing bot, alias, version, locale or session. Its reference text also mentions `BadRequestException`, which its Errors section does not list. A denial is `AccessDeniedException` (403).
- Quotas from the Amazon Lex V2 "Quotas" page are 100 versions per bot, and 1,000 intents, 4,000 slots and 250 custom slot types per locale for English (US, GB, AU), or 250, 2,000 and 100 for other locales. The fallback intent counts as one intent. The page also gives 100 slots and 1,500 sample utterances of at most 500 characters per intent, 50,000 slot type values and synonyms per locale, and 500 characters per value. The page's 10,000 values and synonyms per slot type cannot be reached: a catalog request holds at most 4,096 JSON values. The page lists no alias quota; the simulator's 100 aliases per bot is its own choice. The default page of the list operations (100) is also a simulator choice: the models state only the range 1 to 1000.
- Version numbers start at 1, grow by one and are never reused after a delete, as the CreateBotVersion reference states. An alias's `botVersion` is numeric by the model's pattern, so no alias can name the DRAFT version.
- IAM comes from the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/lex/lex.json):
  - locale, intent, slot type, slot, build and version operations are checked against the bot (`arn:aws:lex:<region>:<account>:bot/<botId>`);
  - alias and runtime operations are checked against the alias (`arn:aws:lex:<region>:<account>:bot-alias/<botId>/<botAliasId>`).

  The [Amazon Lex V2 authorization page](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonlexv2.html) could be read only in part. It lists `iam:PassRole` and `lex:TagResource` for CreateBot, and `lex:TagResource` for CreateBotAlias. The simulator checks `iam:PassRole` on the role of CreateBot and UpdateBot, and `lex:TagResource` on the new bot or alias only when tags are given. The further actions that `Operations[].AuthorizedActions` of the reference lists are checked after the operation's own action and before anything is read or changed:
  - `lex:DescribeBotVersion` on the bot for CreateBot, DescribeBot and UpdateBot;
  - `lex:DescribeBotAlias` on every alias of the bot for DescribeBot, UpdateBot and DescribeBotVersion (the reference gives it only the alias resource, and a bot being created has no alias);
  - for DeleteBot, `lex:DeleteBotLocale`, `lex:DeleteBotVersion`, `lex:DeleteIntent`, `lex:DeleteSlot`, `lex:DeleteSlotType`, `lex:DeleteBotChannel`, `lex:DeleteCustomVocabulary` and `lex:DeleteResourcePolicy` on the bot, and `lex:DeleteBotAlias` on every alias;
  - for DeleteBotLocale, `lex:DeleteIntent`, `lex:DeleteSlot`, `lex:DeleteSlotType` and `lex:DeleteCustomVocabulary` on the bot;
  - for DeleteBotAlias, `lex:DeleteResourcePolicy` on the alias.

  The channel, custom vocabulary and resource policy actions are checked although the simulator has none of those resources. If an alias is created after DeleteBot checked `lex:DeleteBotAlias`, the delete answers `ConflictException` instead of removing an alias it did not check. The resource types formatted by bot name, such as `bot:<name>:<version>`, are not used. Every check comes before anything is read, so a denied caller learns nothing about whether a bot or alias exists.
- Lex V1 end of support and Region availability: the "What is Amazon Lex V2?" page states neither, and no other page was read for them. Every configured Region is accepted.

## Not checked, omitted or chosen by the simulator

- The 3-second build and version transitions are a simulator choice. A version is `Creating`, then `Available`; aliases are `Available` at once.
- A build fails only when a sample utterance names a slot its intent does not have, or a slot uses a slot type deleted with `skipResourceInUseCheck`. Edits made after a build do not change the locale's status. A version copies the last successful build, not later edits.
- Everything the dialog does not use is refused with `ValidationException`:
  - code hooks that are enabled, confirmation settings, contexts, Kendra, initial responses, and QnA and Q in Connect settings;
  - built-in parent intents, and built-in slot types other than `AMAZON.Number`;
  - composite, external and `Concatenation` slot types, obfuscation, sub-slots and multiple values;
  - prompts or responses other than one message group with one plain-text message and no variations;
  - alias conversation logs and sentiment detection.
- A required slot needs a prompt. Names are unique per locale (slots per intent), compared case-sensitively. Deleting an intent deletes its slots. Deleting a slot removes it from `slotPriorities`. A slot type still used by a slot cannot be deleted unless `skipResourceInUseCheck` is true (`PreconditionFailedException`); with it, the type is deleted, its slots stay, and the locale fails to build until they change. A version that an alias names cannot be deleted unless `skipResourceInUseCheck` is true (`PreconditionFailedException`). A bot that has aliases cannot be deleted unless `skipResourceInUseCheck` is true (`PreconditionFailedException`): the DeleteBot text names `ResourceInUseException`, which the operation's Errors section does not list. These codes are simulator choices among the modeled errors.
- Tag keys are checked only for the length of 1 to 128 that the model's `TagKey` gives. The `aws:` prefix and character rules of other services are not applied: no Lex page that was read states them.
- `AMAZON.FallbackIntent` cannot be changed or deleted. Its identifier `FALLBCKINT` is the simulator's.
- Only the DRAFT intents, slot types and slots can be described and listed. A numbered version's copy is used by the runtime only. ListBotVersions lists numbered versions only.
- TestBotAlias (`TSTALIASID`) is not created, so the DRAFT cannot be tested before a version exists.

## State and upgrade

Bots, locales and aliases are rows of `aws_catalog_resources`. Intents, slot types and slots live in `aws_lex_elements`, builds in `aws_lex_builds`, versions in `aws_lex_versions` and `aws_lex_version_counters`, and sessions in `aws_lex_sessions`. The lex tables are created when the service is bound. State survives a restart, and start-up writes no row.

Bots and DRAFT locales stored by the previous release load unchanged. A locale that was never built reports `NotBuilt`, and can be built and versioned. Locale operations are now authorized on the bot ARN instead of `arn:aws:lex:<region>:<account>:bot/<botId>/DRAFT/<localeId>`. Records whose build time, session or version document cannot be read answer HTTP 500 `InternalFailure` and are left unchanged.

## Console and checks

Open **AWS service catalog** and select **Amazon Lex Model Building V2**. The **Lex bot versions and test conversation** panel lists the bots (following every page), the selected bot's versions and DRAFT intents (each with its own paging and error), and runs RecognizeText, GetSession and DeleteSession against an alias. The generic tabs below it create, change and delete bots, locales and aliases through the same HTTP API as the SDK and Scalar.

- Go: `internal/aws/catalog/lex_test.go` covers:
  - wire shapes and epoch timestamps, and the dialog, retries, fallback and sessions;
  - refusals without side effects, quotas, lists, build, versions and aliases;
  - IAM allow, explicit and implicit deny, PassRole and tags on create;
  - restart, Regions, locales of the previous release, cascading deletes and damaged rows;
  - concurrent writes, storage faults and 501.
- Console: `tools/console/test/lex-conversation.test.mjs`.
- SDK: `test/e2e/catalog_fixtures/lexv2-models.json` and `lexv2-runtime.json` run through `test/e2e/aws_catalog_fixtures.py`, whose CI job runs only on release tags and manual dispatch. The runtime fixture gets its bot from `test/e2e/lex_conversation.py`. That script, run by hand (no CI step runs it), also checks two teams, a participant identity policy, a restart in the middle of a dialog, retries ending in the fallback intent and cleanup. All of them need `dist/tenkacloud-simulator` and the pinned boto3.
- Formal: `formal/LexDialogLifecycle.tla` checks the guards of builds, versions, aliases, the runtime and sessions, and the dialog rules. It is a finite model, not a proof of the implementation.
