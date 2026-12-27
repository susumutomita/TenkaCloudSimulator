# Red Hat OpenShift Service on AWS (ROSA)

Use OpenShift Cluster Manager (OCM) to save the configuration of a ROSA cluster, change its desired worker count and delete the configuration. The simulator never runs an installer. **Every saved cluster stays pending.** It has no Kubernetes API, console URL, credentials, nodes or workloads.

## Try it locally

Start `tenkacloud-simulator --rosa-owner learner` and sign in to the console as `learner`. Open **ROSA**, create a cluster and refresh the list. Select the cluster to change the worker count. The same session can send requests from `/_simulator/docs/rosa.html`. To clean up, delete the cluster and confirm its name.

The flag is off by default and requires authentication. The first start with the flag binds the team database to the selected exercise identity (1–64 ASCII letters, digits, underscores or hyphens). A different owner cannot take over that database by restarting the process. Give each team a separate process, state file and local token authority.

The [official Go client example](../test/sdk/rosa/main.go) supplies a local transport to `NewClustersClient`. It adds the simulator origin and provider prefix to OCM paths and sends the owner's simulator access token in `X-Simulator-Token`. Use local simulator credentials only. With the default listener, the collection URL is

```text
http://127.0.0.1:4566/_simulator/providers/rosa/api/clusters_mgmt/v1/clusters
```

Send this JSON to the collection with `POST` and use the returned `id` for subsequent requests.

```json
{
  "name": "demo",
  "product": {"id": "rosa"},
  "region": {"id": "us-east-1"},
  "aws": {
    "account_id": "000000000000",
    "sts": {"role_arn": "arn:aws:iam::000000000000:role/demo-installer"}
  }
}
```

## Operations and local limits

The links point to the request implementations in OCM SDK v0.1.522. The OCM model defines the [collection](https://github.com/openshift-online/ocm-api-model/blob/model/v0.0.474/model/clusters_mgmt/v1/clusters_resource.model), [item](https://github.com/openshift-online/ocm-api-model/blob/model/v0.0.474/model/clusters_mgmt/v1/cluster_resource.model), [configuration](https://github.com/openshift-online/ocm-api-model/blob/model/v0.0.474/model/clusters_mgmt/v1/cluster_type.model) and [states](https://github.com/openshift-online/ocm-api-model/blob/model/v0.0.474/model/clusters_mgmt/v1/cluster_state_type.model). Only the following subset is served.

| SDK operation | HTTP relative to the collection | Local result |
|---|---|---|
| [Add](https://github.com/openshift-online/ocm-sdk-go/blob/v0.1.522/clustersmgmt/v1/clusters_client.go#L125) | `POST` | 201 with a new ID, creation time and `pending` status. The example shows all required fields. |
| [List](https://github.com/openshift-online/ocm-sdk-go/blob/v0.1.522/clustersmgmt/v1/clusters_client.go#L326) | `GET` | 200 in creation order. `page` starts at 1 and goes up to 1,000,000. `size` accepts 1–100 and defaults to 100. The response gives the actual page size and total count. |
| [Get](https://github.com/openshift-online/ocm-sdk-go/blob/v0.1.522/clustersmgmt/v1/cluster_client.go#L750) | `GET /{id}` | 200 including desired workers, region, installer role and a status description explaining the limit. |
| [Update](https://github.com/openshift-online/ocm-sdk-go/blob/v0.1.522/clustersmgmt/v1/cluster_client.go#L1101) | `PATCH /{id}` | 200 with the updated configuration. Send `{"nodes":{"compute":4}}` to request four workers in one availability zone. |
| [Delete](https://github.com/openshift-online/ocm-sdk-go/blob/v0.1.522/clustersmgmt/v1/cluster_client.go#L634) | `DELETE /{id}` | 204 after removal. Reusing the name generates a new ID. The old ID stays invalid. |

- Use a unique name of 1–15 lowercase ASCII letters, digits or hyphens, starting with a letter and ending with a letter or digit. The local quota is 25 configurations per team database. There is no idempotency key. Check the list before retrying an interrupted create.
- Choose `us-east-1` or `us-west-2`, both listed for ROSA in the [AWS region and quota reference](https://docs.aws.amazon.com/general/latest/gr/rosa.html). These local limits are independent of cloud quotas. Optional `multi_az` defaults to false. Optional `nodes.compute` defaults to two workers or three with multiple zones. Request 2–12 workers, in multiples of three for multiple zones.
- `POST` and `DELETE` accept one boolean preview parameter, `dryRun` as in the [ROSA client](https://github.com/openshift/rosa/blob/cd3012a2fedfe2ec3f3455a7645a4ab287ec108e/pkg/ocm/clusters.go#L288) or `dry_run`. A successful preview returns 204 and stores nothing. Requests run in SQLite transactions. A canceled request before dispatch or a failed write leaves no partial change.
- Provider errors have `kind: Error`, `status`, a local `SIM-ROSA-<status>` code and `reason`. The SDK decodes this envelope. The simulator does not reproduce Red Hat's individual error codes. Invalid fields, malformed IDs, repeated or unsupported parameters and invalid JSON return 400. The wrong exercise identity gets 403, a missing cluster 404, a name or quota conflict 409, a body over 16 KiB 413, a storage failure 500 and unsupported operations such as hibernation 501. Search, sorting, registration, other update fields and arbitrary subresources are unavailable.

## Dependencies and verification

[Real ROSA setup](https://docs.aws.amazon.com/rosa/latest/userguide/set-up.html) includes AWS and Red Hat prerequisites. Here the required `aws.account_id` is the synthetic `000000000000`. The installer ARN must use that account and a role name of 1–64 ASCII letters, digits, underscores or hyphens. It is stored as text. No IAM resource is looked up, no role is assumed and no AWS IAM action grants access to OCM. The local simulator authenticates the request and checks the exercise identity.

The provider needs only the existing host and team SQLite database. There is no optional AWS backend or event target. IAM, STS, VPC, EC2, storage and DNS provisioning, Red Hat sign-in, the full ROSA CLI, CloudFormation and the Lambda bridge are outside [#114](https://github.com/susumutomita/TenkaCloudSimulator/issues/114). The SDK is a separate test dependency and is absent from the standalone binary.

After `make build`, with the repository's Python E2E dependencies and Chromium installed, run the following from the repository root.

```sh
export SIMULATOR_BINARY="$PWD/dist/tenkacloud-simulator"
client_dir=$(mktemp -d)
(cd test/sdk/rosa && go build -mod=readonly -o "$client_dir/rosa" .)
python3 -B test/e2e/rosa.py --client "$client_dir/rosa"
python3 -B test/e2e/rosa_console.py --client "$client_dir/rosa"
```

The first test runs two teams and restarts one. The second exercises the console and Scalar against the same settings as the SDK. The finite [ROSA model](../formal/ROSAClusters.tla) checks selected state transitions under bounded inputs. It cannot establish correctness of the Go implementation.
