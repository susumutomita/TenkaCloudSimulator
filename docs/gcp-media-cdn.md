# Google Cloud Media CDN

Issue [#360](https://github.com/susumutomita/TenkaCloudSimulator/issues/360). The simulator keeps the services, origins and keysets of Media CDN. A local path of its own evaluates the routes of a service, checks signed requests, reads objects from the local Cloud Storage buckets and caches them.

There is no edge location, IP address, TLS certificate or DNS name. A service has no `ipv4Addresses` or `ipv6Addresses`, because none exists.

**Who can read what:** every token of the simulator, a participant's included, can read by name each object that a route exposes. This holds also when the Cloud Storage API refuses that identity, as with a CDN in front of a private bucket. A route with [signed requests](#signed-requests) needs the signature as well. Do not route to a bucket whose objects a participant must not see.

The endpoint is `/_simulator/providers/gcp/networkservices/v1/`. The discovery document of `networkservices.v1` has only IAM methods for these resources, so names and members follow the [REST reference of Media CDN](https://docs.cloud.google.com/media-cdn/docs/reference/rest).

## Operations

The resources are in `projects/PROJECT/locations/global`.

| Method | Google IAM permission |
| --- | --- |
| [`edgeCacheServices`](https://docs.cloud.google.com/media-cdn/docs/reference/rest/v1/projects.locations.edgeCacheServices) `create`, `get`, `list`, `patch`, `delete` | `networkservices.edgeCacheServices.create`, `get`, `list`, `update`, `delete` |
| [`edgeCacheServices.invalidateCache`](https://docs.cloud.google.com/media-cdn/docs/reference/rest/v1/projects.locations.edgeCacheServices/invalidateCache) | `networkservices.edgeCacheServices.invalidateCache` |
| [`edgeCacheOrigins`](https://docs.cloud.google.com/media-cdn/docs/reference/rest/v1/projects.locations.edgeCacheOrigins) `create`, `get`, `list`, `patch`, `delete` | `networkservices.edgeCacheOrigins.create`, `get`, `list`, `update`, `delete` |
| [`edgeCacheKeysets`](https://docs.cloud.google.com/media-cdn/docs/reference/rest/v1/projects.locations.edgeCacheKeysets) `create`, `get`, `list`, `patch`, `delete` | `networkservices.edgeCacheKeysets.create`, `get`, `list`, `update`, `delete` |

The simulator does not evaluate Google IAM. The owner of the configured project can use every method. Any other identity receives `403 PERMISSION_DENIED` with the missing permission before the simulator looks for the resource.

A create, patch or delete is finished when the answer arrives. It returns a finished operation, which `operations.get` and `operations.list` of the [catalog](gcp-catalog.md) also return.

- A service names origins and keysets, and an origin can name a failover origin. A name can be the ID or the full name with the project ID. What is named must exist, and it cannot be deleted while it is named (`400 FAILED_PRECONDITION`).
- `patch` replaces the fields that `updateMask` names, or every field without one. The mask takes fields of the first level, such as `routing`. A member that is `null` counts as absent.

## Send a request through a service

```text
GET /_simulator/providers/gcp/edgecache/SERVICE/HOST/PATH
```

This path is the simulator's own. It stands for a request to `http://HOST/PATH` that reached the service. It needs the same local token or session as every other path of the simulator, and any authenticated identity of the exercise can use it, as with an [App Engine application](gcp-appengine.md).

```sh
curl -i -H "X-Simulator-Token: $(cat simulator-token)" \
  http://127.0.0.1:4566/_simulator/providers/gcp/edgecache/films/media.example.com/vod/intro.mp4
```

The simulator reports what it did in headers of its own:

| Header | Value |
| --- | --- |
| `X-Simulator-Media-CDN-Route` | Path matcher and priority of the route |
| `X-Simulator-Media-CDN-Cache` | `hit`, `fetch, miss`, `fetch, uncacheable` or `fetch, bypassed` |
| `X-Simulator-Media-CDN-Origin` | Origin that answered |
| `X-Simulator-Media-CDN-Cache-Control` | `Cache-Control` that the cache policy gives the client |
| `X-Simulator-Media-CDN-Location` | Target of a redirect. `Location` itself leads to the local path of that target |
| `X-Simulator-Media-CDN-Reason` | Why an answer was not cached, or why no origin answered |

The real `Cache-Control` is always `no-store`, so that a browser does not hide what the simulated cache does. HTML is served in a sandbox without scripts.

## Routes

The simulator follows the documented [routing](https://docs.cloud.google.com/media-cdn/docs/routing):

- The host rule with the exact name comes first, then the longest wildcard at the beginning, the longest wildcard at the end, and `*`.
- The route rules of its path matcher are evaluated by `priority`, the smallest number first.
- A match rule has a `prefixMatch`, `fullPathMatch` or `pathTemplateMatch`, and can add `headerMatches` and `queryParameterMatches`.
- A route has an `origin` with an optional `urlRewrite`, or a `urlRedirect`.
- `routeMethods` takes `GET`, `HEAD` and `OPTIONS`. The simulator answers `OPTIONS` with `501`.

Header actions add, replace and remove headers. A value can have the [variables](https://docs.cloud.google.com/media-cdn/docs/custom-headers) `{host}` and, in a response, `{origin_name}` and `{cdn_cache_status}`. A response can change only `x-*`, `cache-status`, `client-geo`, `content-disposition`, `content-language`, `server`, `vary` and `via`: other headers would act on the origin of the simulator in the browser. A request cannot change `Host`, `Range`, the conditional headers and those of the connection.

## Signed requests

With `signedRequestMode: REQUIRE_SIGNATURES`, a request needs an Ed25519 [signature](https://docs.cloud.google.com/media-cdn/docs/generate-signatures) of a key in the keyset. All documented forms are read: the exact URL, `URLPrefix`, the path component `edge-cache-token=` and `Edge-Cache-Cookie`, with `HeaderName`, `HeaderValue` and `IPRanges`. A missing, wrong or expired signature gets `403`.

Sign the URL of the service, such as `https://media.example.com/vod/intro.mp4`, not the local path. The simulator accepts a signature for `https://` and for `http://`, because the local path has no TLS.

A keyset stores public keys only, in URL-safe base64. The simulator never needs a private key.

## Origins

The simulator reads an origin with the address `gs://BUCKET` or `BUCKET.storage.googleapis.com` from its own [Cloud Storage](multicloud-storage.md). It stores any other address and never contacts it. A request for it gets `502`.

- The simulator reads as if the service account of Media CDN could read every bucket of the project. A missing object or bucket gives `404`.
- Query parameters do not reach the bucket. The path `/` names no object and gives `404`, not a list of objects.
- `maxAttempts`, `retryConditions` and `failoverOrigin` decide on further attempts, at most four for a request. If every attempt meets a retry condition, the client gets `502`.

## Cache

An answer of a private bucket has [`cache-control: private`](https://docs.cloud.google.com/media-cdn/docs/configure-origin). The buckets here are private, so only `FORCE_CACHE_ALL` caches their objects. `CACHE_ALL_STATIC`, the default, and `USE_ORIGIN_HEADERS` answer `fetch, uncacheable`.

- `defaultTtl` is 3600 seconds if it is not set. `clientTtl` changes only what the client is told. After a change of the route, a cached answer keeps the time with which it was stored.
- `negativeCaching` caches errors with the documented times, or with those of `negativeCachingPolicy`.
- The [cache key](https://docs.cloud.google.com/media-cdn/docs/caching#cache-keys) has the host, path and query, without the signature. `cacheKeyPolicy` changes it.
- `invalidateCache` removes the answers that match `host`, `path` and one of the `cacheTags`, at most ten times a minute for a service.

The cache is in the memory of the process: 2,000 answers and 32 MiB for all services, counting the bodies, cache keys, hosts and paths. The answer that was not used for the longest time leaves first, and a restart empties the cache. An answer whose time is over is read again as `fetch, miss`; there is no separate revalidation. Two requests at the same time can both reach the origin.

## Limits

| Item | Limit |
| --- | --- |
| Services, origins, keysets | [20, 30, 10](https://docs.cloud.google.com/media-cdn/quotas) |
| Host rules, hosts of one rule, path matchers | 50, 10, 50 |
| Route rules of a service, match rules of a route | 200, 5 |
| Header and query matches of a match rule | 3, 5 |
| Entries of each header action | 25 |
| Public keys of a keyset | 3 |
| Path and headers, body of a request | 16 KiB each. A request with a body gets `400` |
| Body of an API request | 128 KiB |

`negativeCachingPolicy` takes at most 86,400 seconds, as the REST reference says. The caching guide names 1,800 seconds.

## What is refused

A member that the simulator does not evaluate is refused with `400 INVALID_ARGUMENT` when it is configured:

- Of a service: `edgeSslCertificates`, `requireTls`, `disableQuic`, `disableHttp2`, `edgeSecurityPolicy` and `logConfig`.
- Of a route: `corsPolicy`, `compressionMode`, `hostRewrite`, `httpsRedirect`, `addSignatures`, `signedTokenOptions`, other methods, other header variables, and `routeAction` together with `urlRedirect`.
- Of an origin: `protocol`, `port`, `timeout`, `awsV4Authentication`, `originOverrideAction`, `originRedirect` and `flexShielding`.
- Of a keyset: `validationSharedKeys` and `managed` keys.
- Of an invalidation: a request that names nothing, and tags other than `status=`, `origin=` and `content-type=`, because no local bucket sends `Cache-Tag`.

The IAM policy methods of these resources return `501`. The texts of errors are the simulator's own and are not confirmed against Google Cloud.

## Console

Select **Google Cloud → Media CDN** as the project owner. The page lists the services, origins and keysets, and creates and deletes them. A new service gets one route for every path; use the API for more. The page of a service shows its routes in the order of evaluation, sends a `GET` request through the local path, shows what the cache did, and invalidates the path. The [API reference](/_simulator/docs/gcp-media-cdn.html) can send every request of the table above.
