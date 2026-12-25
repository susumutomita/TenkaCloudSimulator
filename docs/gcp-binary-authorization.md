# Google Cloud Binary Authorization

Part of issue [#317](https://github.com/susumutomita/TenkaCloudSimulator/issues/317). Binary Authorization decides which container images may run, by rules and by signatures of the images. The signatures are attestations in Container Analysis, the API of Artifact Analysis.

The simulator really verifies the signatures. But no other service of the simulator asks for a decision before it runs a container. So the policy of the project is stored and checked for errors, and nothing is blocked by it. To see decisions, use `platforms.gke.policies.evaluate` and `attestors.validateAttestationOccurrence`.

| API | Endpoint | Source of names, members and defaults |
| --- | --- | --- |
| Binary Authorization v1 | `/_simulator/providers/gcp/binaryauthorization/v1/` | `binaryauthorization.v1`, revision 20260703, of `google-api-python-client` 2.199.0, and the [REST reference](https://docs.cloud.google.com/binary-authorization/docs/reference/rest) |
| Container Analysis v1 | `/_simulator/providers/gcp/containeranalysis/v1/` | `containeranalysis.v1`, revision 20260805, of the same package, and the [REST reference](https://docs.cloud.google.com/container-analysis/docs/reference/rest) |

The simulator serves HTTP and JSON only, no gRPC.

## Operations

| Method | Google IAM permission |
| --- | --- |
| `getPolicy`, `updatePolicy` | `binaryauthorization.policy.get`, `update` |
| `attestors.create`, `get`, `list`, `update`, `delete` | `binaryauthorization.attestors.create`, `get`, `list`, `update`, `delete` |
| `attestors.validateAttestationOccurrence` | `binaryauthorization.attestors.verifyImageAttested` |
| `platforms.policies.create`, `get`, `list`, `replacePlatformPolicy`, `delete` | `binaryauthorization.platformPolicies.create`, `get`, `list`, `replace`, `delete` |
| `platforms.gke.policies.evaluate` | `binaryauthorization.platformPolicies.evaluatePolicy` |
| `notes.create`, `get`, `list`, `delete`, `notes.occurrences.list` | `containeranalysis.notes.create`, `get`, `list`, `delete`, `listOccurrences` |
| `occurrences.create`, `get`, `list`, `delete`, `getNotes` | `containeranalysis.occurrences.create`, `get`, `list`, `delete`, `get` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED`.

## Sign an image and evaluate it

```sh
openssl ecparam -genkey -name prime256v1 -noout -out private.pem
openssl ec -in private.pem -pubout -out public.pem
image=gcr.io/my-project/app digest=sha256:$(printf app | openssl dgst -sha256 -r | cut -d' ' -f1)
key=//example.com/keys/qa   # any URI
printf '{"critical":{"identity":{"docker-reference":"%s"},"image":{"docker-manifest-digest":"%s"},"type":"Google cloud binauthz container signature"}}' $image $digest > payload.json
openssl dgst -sha256 -sign private.pem payload.json > signature

project=projects/tenkacloud-local gcp=$ENDPOINT/_simulator/providers/gcp
send() { curl -sS -X POST "$gcp/$1" -H "X-Simulator-Token: $TOKEN" -H 'Content-Type: application/json' -d @-; }
send "containeranalysis/v1/$project/notes?noteId=qa" <<< '{"attestation":{"hint":{"humanReadableName":"QA"}}}'
jq -n --arg n $project/notes/qa --arg i $image@$digest --arg k $key --arg p "$(openssl base64 -A -in payload.json)" --arg s "$(openssl base64 -A -in signature)" \
  '{noteName:$n,resourceUri:$i,attestation:{serializedPayload:$p,signatures:[{publicKeyId:$k,signature:$s}]}}' | send "containeranalysis/v1/$project/occurrences"
jq -n --arg k $key --rawfile p public.pem '{gkePolicy:{checkSets:[{checks:[{simpleSigningAttestationCheck:{attestationAuthenticators:[
  {pkixPublicKeySet:{pkixPublicKeys:[{keyId:$k,publicKeyPem:$p,signatureAlgorithm:"ECDSA_P256_SHA256"}]}}]}}]}]}}' |
  send "binaryauthorization/v1/$project/platforms/gke/policies?policyId=signed"
jq -n --arg i $image@$digest '{resource:{apiVersion:"v1",kind:"Pod",metadata:{name:"web"},spec:{containers:[{name:"web",image:$i}]}}}' |
  send "binaryauthorization/v1/$project/platforms/gke/policies/signed:evaluate"
```

The last reply has the verdict `CONFORMANT`. With another digest in the Pod it is `NON_CONFORMANT`.

## How an attestation is verified

An attestation is valid for an image when all of this is true:

- Its payload is JSON in the [documented format](https://docs.cloud.google.com/binary-authorization/docs/making-attestations), with the digest of the image. As documented, only the digest counts, not the registry or the name.
- A signature has the ID of a trusted public key, character for character.
- That key verifies the signature over the payload. The simulator also takes a signature over the DSSE form of the payload, with the type `application/vnd.dev.cosign.simplesigning.v1+json`, which `gcloud … sign-and-create --pae-encode-payload` makes.

Keys are PKIX keys in PEM. The algorithms are RSA PKCS #1 v1.5 and PSS with 2048, 3072 and 4096 bits, and ECDSA on P-256, P-384 and P-521. The key must be of the kind and the size of its `signatureAlgorithm`. Without an ID, a key gets the one that Google makes, `ni:///sha-256;` with the digest of the key.

`validateAttestationOccurrence` also requires the note of the attestor. `denialReason` is a text of the simulator. `occurrences.create` stores an attestation without verifying it, because only a policy or an attestor knows the keys to trust.

## Evaluate a Kubernetes resource

`resource` is a `Pod`, a `Deployment`, `ReplicaSet`, `StatefulSet`, `DaemonSet`, `Job`, `CronJob` or `ReplicationController`, or a `List` of them. The guides of Google show a Pod; the other kinds are a choice of the simulator, and their `podName` is the name of the workload. The images are those of `containers`, `initContainers` and `ephemeralContainers`. Without a namespace or a service account, `default` is used, as in Kubernetes. The simulator does not look for the image in a registry.

The check set is the first one whose `scope` matches. As documented, sets are listed from the most specific one to one without a scope, and a policy in another order is refused. These checks are evaluated:

| Check | Result |
| --- | --- |
| `simpleSigningAttestationCheck` | Conformant with one valid attestation from any key of any authenticator. An image without a digest is not conformant |
| `trustedDirectoryCheck` | Conformant when the image is directly in a directory that matches a pattern |
| `alwaysDeny` | Never conformant |

An `imageAllowlist` of the policy, of a check set or of a check exempts images. `*` at the end of a pattern does not match `/`, and `**` does.

## Resources

- `getPolicy` returns the documented default policy when the project has none. `updatePolicy` replaces the whole policy. Only one of the four maps of rules can have rules, and each attestor that a policy names must exist.
- With an `etag` in the body of an update, or in the query of the deletion of a platform policy, another version is refused with `409 ABORTED`. The `noteReference` of an attestor cannot change.
- Attestors, notes and attestations must be in the configured project. A name in the body must be that of the request.
- Deleting an attestor changes neither its note, its attestations nor a policy that names it. Deleting a note leaves its attestations. These are choices of the simulator.
- `filter` compares `kind`, and for occurrences also `resourceUrl`, `noteProjectId` and `noteId`, with `=` to a text in double quotes. Comparisons are joined with `AND`.
- An attestor has no `delegationServiceAccountEmail`, because no account reads the attestations.
- The members of a body can also have their original names, such as `note_name`, as in the guides of Google. A list must be a list also when it has one element.

## Limits

| Item | Limit |
| --- | --- |
| Attestors of a project, attestors that a policy names | 200, 200 (documented) |
| Projects in a check | 10 (documented), and only the configured one |
| Public keys of an attestor or of a check | 100. Google allows 1,000 for an attestor |
| Platform policies, notes, occurrences | 100, 200, 5,000 |
| Stored bytes of each of these kinds | 16 MiB |
| Body of a request | 256 KiB |
| Payload of an attestation, a signature, signatures of an attestation | 32 KiB, 2 KiB, 10 |
| Rules in a policy, patterns in a list | 200, 500 |
| Checks and check sets of a platform policy together | 100 |
| Pods in a request, different images in a request | 100, 100 |
| Work of an evaluation | 2,000 verified signatures, 8 MiB of attestations and results, and 10 seconds |

The limits without "documented" are choices of the simulator. Above the limits of work the reply is `429 RESOURCE_EXHAUSTED` or `504 DEADLINE_EXCEEDED`.

## What is refused

- OpenPGP keys and the algorithm `ML_DSA_65`, with `400 INVALID_ARGUMENT`.
- `imageFreshnessCheck`, `vulnerabilityCheck`, `slsaCheck` and `sigstoreSignatureCheck`. They need the upload times, scans, provenance or signatures of a registry, which the simulator does not have.
- Notes and occurrences of other kinds than `ATTESTATION`, JWTs in an attestation, and `expirationTime` and `relatedNoteNames` of a note.
- `batchCreate`, `patch`, `getVulnerabilitySummary`, the IAM policies and the paths with a location, with `501 UNIMPLEMENTED`.
- `systempolicy.getPolicy`. The simulator does not have the list of the images of Google, so `globalPolicyEvaluationMode` is only stored.

The [API reference](/_simulator/docs/gcp-binary-authorization.html) can send the same requests.
