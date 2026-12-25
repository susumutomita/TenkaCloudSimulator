# Google Cloud Sensitive Data Protection

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). Sensitive Data Protection finds values such as card numbers in text and tables, and masks, replaces or encrypts them. Its API is the Cloud Data Loss Prevention (DLP) API.

The simulator finds values by rules and check digits only. It has no model of a language. So it finds a card number, but not the name of a person. It refuses each infoType that it does not find, and never returns an empty result for one. Do not use it to decide whether real data is safe to share.

| API | Endpoint | Source of names, members and defaults |
| --- | --- | --- |
| DLP v2 | `/_simulator/providers/gcp/dlp/v2/` | `dlp.v2`, revision 20260808, of `google-api-python-client` 2.199.0, and the [REST reference](https://docs.cloud.google.com/sensitive-data-protection/docs/reference/rest) |

The simulator serves HTTP and JSON only, no gRPC.

## Operations

Each method below exists for `projects/PROJECT` and for `projects/PROJECT/locations/LOCATION`. Without a location, the location is `global`. The locations are `global`, `us-central1`, `us-east1`, `us-west1`, `europe-west1` and `asia-northeast1`.

| Method | Google IAM permission |
| --- | --- |
| `content.inspect`, `deidentify`, `reidentify` | `dlp.content.inspect`, `deidentify`, `reidentify` |
| `inspectTemplates.create`, `get`, `list`, `patch`, `delete` | `dlp.inspectTemplates.create`, `get`, `list`, `update`, `delete` |
| `deidentifyTemplates.create`, `get`, `list`, `patch`, `delete` | `dlp.deidentifyTemplates.create`, `get`, `list`, `update`, `delete` |
| `infoTypes.list`, `locations.infoTypes.list` | None of its own |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED`.

## Find values

```sh
base=$ENDPOINT/_simulator/providers/gcp/dlp/v2/projects/tenkacloud-local
send() { curl -sS -X POST "$base/$1" -H "X-Simulator-Token: $TOKEN" -H 'Content-Type: application/json' -d "$2"; }
send content:inspect '{"item":{"value":"カード番号は 4111 1111 1111 1111 です"},
  "inspectConfig":{"infoTypes":[{"name":"CREDIT_CARD_NUMBER"}],"includeQuote":true}}'
```

`infoTypes.list` returns the infoTypes that the simulator finds:

| How a value is checked | infoTypes |
| --- | --- |
| Check digits or letters | `BRAZIL_CPF_NUMBER`, `CREDIT_CARD_NUMBER`, `IBAN_CODE`, `ICCID_NUMBER`, `IMEI_HARDWARE_ID`, `JAPAN_CORPORATE_NUMBER`, `JAPAN_INDIVIDUAL_NUMBER`, `SPAIN_NIE_NUMBER`, `SPAIN_NIF_NUMBER`, `US_BANK_ROUTING_MICR`, `US_DEA_NUMBER`, `US_HEALTHCARE_NPI`, `VEHICLE_IDENTIFICATION_NUMBER` |
| Form only | `EMAIL_ADDRESS`, `GCP_API_KEY`, `IP_ADDRESS`, `JSON_WEB_TOKEN`, `MAC_ADDRESS`, `MAC_ADDRESS_LOCAL`, `MAC_ADDRESS_UNIVERSAL`, `URL`, `US_SOCIAL_SECURITY_NUMBER` |

- A number is found with no separator or in its usual groups, such as `4-4-4-4` digits for a card. A number that is a part of a longer one is not found.
- The `likelihood` comes from the rules of the simulator: how a number is written and how strong its check is. Google also looks at the words around a value, so its likelihood can differ. To use words here, add a hotword rule.
- Without `infoTypes` and `customInfoTypes`, all infoTypes of the list are used. Google chooses its own list, which can change.
- Of a table, the text of each value is inspected on its own.

`customInfoTypes` can have a `dictionary` with a `wordList`, a `regex` or a `surrogateType`, with `detectionRules`, `likelihood` and `exclusionType`. Dictionaries match as [documented](https://docs.cloud.google.com/sensitive-data-protection/docs/creating-custom-infotypes-dictionary): without regard to case, and with every character that is not a letter or a digit as a space. `ruleSet` can have hotword rules, exclusion rules (`dictionary`, `regex`, `excludeInfoTypes`, `excludeByHotword`) and adjustment rules. The exclusion rules of a set run after its other rules. A hotword is looked for in the whole text, and counts when it lies completely in the window around the finding.

## Change values

```sh
send content:deidentify '{"item":{"value":"Mail to a@example.com"},"inspectConfig":{"infoTypes":[{"name":"EMAIL_ADDRESS"}]},
  "deidentifyConfig":{"infoTypeTransformations":{"transformations":[{"primitiveTransformation":{
    "cryptoDeterministicConfig":{"cryptoKey":{"unwrapped":{"key":"YWJjZGVmZ2hpamtsbW5vcA=="}},"surrogateInfoType":{"name":"MAIL_TOKEN"}}}}]}}}'
```

| Transformation | What the simulator does |
| --- | --- |
| `replaceConfig`, `redactConfig`, `replaceWithInfoTypeConfig`, `replaceDictionaryConfig` | Replaces the value with another one, nothing, `[INFO_TYPE]` or a random word of the list |
| `characterMaskConfig` | Masks characters, also with a negative `numberToMask`. An integer or a float stays one if the result is a number |
| `cryptoHashConfig` | HMAC-SHA-256 in base64, with a key of 32 or 64 bytes |
| `cryptoDeterministicConfig` | AES-SIV (RFC 5297), with a key of 16, 24 or 32 bytes. `content.reidentify` reverses it |
| `dateShiftConfig` | Shifts a date by days. With `context` and `cryptoKey`, the same context gets the same shift |
| `timePartConfig` | Takes one part of a date or time. Weeks and days of the week are those of ISO 8601, from Monday |
| `fixedSizeBucketingConfig`, `bucketingConfig` | Replaces a value with its range |

The tokens of `cryptoDeterministicConfig` without a `context` are equal to those of the [example of Google](https://docs.cloud.google.com/sensitive-data-protection/docs/deidentify-sensitive-data#field-transformations-example) for its key and texts. The results of `cryptoHashConfig` and the shift for a context are not checked against Google, because it publishes no complete example. With a `context`, the context is appended to the value before it is encrypted, as documented. Whether those tokens are equal to the ones of Google is not known.

`recordTransformations` of a table can change whole columns or the findings in them, under conditions, and suppress rows. Conditions and contexts always see the values of the request. If findings overlap, the first and longest one is changed, and then what is left of the others.

A value that cannot be changed, such as a text in `fixedSizeBucketingConfig` or a value that no bucket has, ends the request with `400 INVALID_ARGUMENT`. With `leaveUntransformed` it stays as it is and `overview` counts it as `ERROR`.

Dates in a text can have the forms `2006-01-02`, `2006/1/2`, `1/2/2006` (the month first), `January 2, 2006`, `2 January 2006`, and RFC 3339.

## Keys

A key can be `transient`, which is random for one request, or `unwrapped` in the request. `kmsWrapped` is refused: the simulator does not unwrap keys with Cloud KMS. The simulator stores no key. So a template with an `unwrapped` key is refused, which Google allows. As in Google Cloud, `overview` repeats the transformation of the request, with an unwrapped key. No error and no log has a key.

## Templates

`inspectTemplateName`, `deidentifyTemplateName` and `reidentifyTemplateName` name a template of the project, in any location. As documented, a single field of the request replaces that of the template, a list is appended, and a message is merged. A template is checked completely when it is created or changed. `updateMask` can name `displayName`, `description`, the configuration, or one field in it such as `inspectConfig.minLikelihood`. Without it, the fields that the request has are changed.

## What is stored

The simulator stores only templates. It does not store or log the content of a request, its findings or its quotes. An error names the member or the reason, not the value.

## Limits

| Item | Limit |
| --- | --- |
| Body of a request about content | 512 KiB (Google documents 0.5 MB) |
| Findings of a request | 3,000 (documented). Above it, `content.inspect` sets `findingsTruncated` and `content.deidentify` is refused |
| Quote of a finding | 4,096 bytes, a longer one is left out (documented) |
| Values of a table, columns, rows | 50,000 (documented), 1,000, 10,000 |
| Transformations of a request | 100 (documented) |
| infoTypes, custom ones among them | 150, 30 (documented) |
| Rule sets, rules in a set, detection rules of an infoType | 10, 10, 5 (documented) |
| Dictionaries of a request, words of one, parts of a phrase | 10, 128 KiB, 40 (documented) |
| Regular expression, groups | 1,000 characters, 3 (documented) |
| Size of a regular expression | About 5,000 instructions, 20,000 for all of a request |
| Window of a hotword | 1,000 characters (documented) |
| Buckets | 100 |
| Work of a request | 1,000,000,000 steps, 10 seconds and 8 MiB of reply |
| Values that may be findings, in one text | 100,000 |
| Requests about content at the same time | 4. Another one waits up to 5 seconds |
| Templates | 100 of each kind, with 4 MiB of configurations. One request has at most 256 KiB |

The limits without "documented" are choices of the simulator. A step is about one instruction of a regular expression for one character. Regular expressions use RE2 syntax, with the implementation of the Go language, so their time grows with the text and not faster. A search that reads the rest of the text for every match is charged for each time. Above the limits of work the reply is `429 RESOURCE_EXHAUSTED` or `504 DEADLINE_EXCEEDED`.

## What is refused

A member that the simulator does not serve returns `400 INVALID_ARGUMENT` with its path:

- infoTypes that `infoTypes.list` does not have, such as `PERSON_NAME`, `PHONE_NUMBER` and `LOCATION`.
- `storedType`, `cloudStoragePath`, `metadataKeyValueExpression`, `fileLabelInfoType` and `sensitivityScore` of a custom infoType. The last one is only for data profiling.
- `cryptoReplaceFfxFpeConfig`. Google recommends `cryptoDeterministicConfig` instead.
- `byteItem` other than `TEXT_UTF8`, `imageTransformations`, `conversation` and `batchContentItem`.
- `MATCHING_TYPE_INVERSE_MATCH` with `excludeByHotword`, and a rule that compares an infoType with itself.
- `orderBy` of the lists.

`image.redact`, jobs, job triggers, stored infoTypes, discovery and data profiles return `501 UNIMPLEMENTED`: the simulator inspects only what a request contains.

The [API reference](/_simulator/docs/gcp-sensitive-data-protection.html) can send the same requests.
