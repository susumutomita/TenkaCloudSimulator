# AWS Verified Access

The simulator stores Verified Access instances, trust providers, groups and endpoints with their Cedar policies, and evaluates one described request against the policies of an endpoint. It contacts no identity or device provider and serves no traffic: an endpoint stays `pending`, and its `Status.Message` says why.

The operations belong to Amazon EC2: the EC2 Query endpoint, `ec2` signing name, error envelope, `DryRun`, tags and filters. Names, members and states come from the botocore 1.41.6 model that the catalog embeds (`ec2`, API version 2016-11-15), the API reference, the [service authorization reference](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazonec2.html) and the [Verified Access guide](https://docs.aws.amazon.com/verified-access/latest/ug/what-is-verified-access.html).

Each operation needs the IAM action of its own name on the resources below; the Describe operations need it on `*`. Creating with tags also needs `ec2:CreateTags` on the new resource.

| Operations | IAM resources | Local behaviour |
| --- | --- | --- |
| [CreateVerifiedAccessInstance](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVerifiedAccessInstance.html), [Describe…Instances](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVerifiedAccessInstances.html), [Modify…Instance](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVerifiedAccessInstance.html), [Delete…Instance](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVerifiedAccessInstance.html) | the instance | At most 5. Deleting needs every trust provider detached and every group deleted (`DependencyViolation`). |
| [CreateVerifiedAccessTrustProvider](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVerifiedAccessTrustProvider.html), [Describe…TrustProviders](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVerifiedAccessTrustProviders.html), [Modify…TrustProvider](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVerifiedAccessTrustProvider.html), [Delete…TrustProvider](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVerifiedAccessTrustProvider.html) | the trust provider | At most 15: `iam-identity-center`, `oidc`, `jamf`, `crowdstrike` and `jumpcloud`. Modify keeps the options that it does not name. |
| [AttachVerifiedAccessTrustProvider](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_AttachVerifiedAccessTrustProvider.html), [DetachVerifiedAccessTrustProvider](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DetachVerifiedAccessTrustProvider.html) | the instance and the trust provider | Two attached providers cannot have the same `PolicyReferenceName`, because a policy could not tell their data apart. |
| [CreateVerifiedAccessGroup](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVerifiedAccessGroup.html), [Describe…Groups](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVerifiedAccessGroups.html), [Modify…Group](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVerifiedAccessGroup.html), [Delete…Group](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVerifiedAccessGroup.html) | the group, and the instance that the request names | At most 10. A group with endpoints cannot be deleted. |
| [CreateVerifiedAccessEndpoint](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_CreateVerifiedAccessEndpoint.html), [Describe…Endpoints](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeVerifiedAccessEndpoints.html), [Modify…Endpoint](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVerifiedAccessEndpoint.html), [Delete…Endpoint](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DeleteVerifiedAccessEndpoint.html) | the endpoint, and the group, subnets and security groups that the request names | At most 50, of the type `load-balancer`. |
| [GetVerifiedAccessGroupPolicy](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetVerifiedAccessGroupPolicy.html), [Modify…GroupPolicy](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVerifiedAccessGroupPolicy.html), [GetVerifiedAccessEndpointPolicy](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_GetVerifiedAccessEndpointPolicy.html), [Modify…EndpointPolicy](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_ModifyVerifiedAccessEndpointPolicy.html) | the group or the endpoint | Only a stored document can be enabled. An empty document removes the policy. |

## Rules

- **Client secrets.** `ClientSecret` is required when an OIDC provider is created, and then discarded: nothing local could use it, so it is not stored, hashed or returned. The other members are stored as given; every URL must be `https` and hold no user name or password.
- **Endpoints.** The [load balancer](elb.md) is a local internal Application or Network Load Balancer in a VPC, with subnets (one per Availability Zone) and security groups of that VPC. None of them can be deleted while an endpoint uses it. `http` and `https` need `Port`, `ApplicationDomain` and an issued certificate of AWS Certificate Manager that covers the domain, which then cannot be deleted either; `tcp` needs `PortRanges`. `EndpointDomain` ends in `.simulator.invalid` and does not resolve.
- **Policies.** A document is a set of `permit` and `forbid` statements of at most 10,000 bytes in the [Cedar subset of Amazon Verified Permissions](aws-verifiedpermissions.md); it uses the same evaluator. "The policy scope must always be kept undefined": a statement with a scope is refused.

## Evaluate a request

The operator describes a request and the trust data that AWS would receive from the providers:

```
curl -X POST -H "X-Simulator-Token: $TOKEN" -H "Content-Type: application/json" \
  http://127.0.0.1:$PORT/_simulator/v1/verified-access/evaluations \
  -d '{"region": "us-east-1", "verifiedAccessEndpointId": "vae-…",
       "context": {"http_request": {"http_method": "GET", "path": "/", "port": 443},
                   "idc": {"groups": {"c242c5b0-6081-1845-6fa8-6e0d9513c107": {"group_name": "sales"}}}}}'
```

This is a control of the simulator, not an AWS API. Only the local administrator token can use it; participants cannot. It reads the stored policies, changes nothing and stores nothing.

`context` holds [http_request](https://docs.aws.amazon.com/verified-access/latest/ug/trust-data-default-context.html), or `tcp_flow` for a `tcp` endpoint, and the data of each provider under its `PolicyReferenceName`. The data of an attached provider can be left out, as when a device sends none; any other key is refused. Numbers are 64-bit integers.

The answer has a `decision` of `ALLOW` or `DENY`, and for the group and the endpoint the statements that applied and the ones that failed:

- The group must have an enabled policy that allows the request; without one every request is blocked. An endpoint policy must allow it too when it is enabled.
- A document allows when at least one `permit` applies and no `forbid` does. Cedar skips a statement that reads data which is not there and reports it in `errors`, so a `permit` like that does not allow, and a `forbid` like that does not block.

## Not done

- Endpoint types `network-interface`, `rds` and `cidr`, and `CidrEndpointsCustomSubDomain`; customer managed keys (`SseSpecification`); logging configuration, client configuration export, endpoint targets, AWS WAF association, sharing a group with AWS RAM. Members are refused and operations answer `UnsupportedOperation`.
- `iam-identity-center` is stored without checking for an organization instance of IAM Identity Center, which AWS requires. The trust data in an evaluation is not compared with the schema of its provider.
- `DescribeCertificate` does not list an endpoint in `InUseBy`.
- Not verified against AWS: the errors for attaching a provider twice, for detaching one that is not attached and for equal reference names, and whether AWS blocks a request when a `forbid` statement fails.
