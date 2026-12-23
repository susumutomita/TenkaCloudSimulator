# Cloud Storage for Firebase

Issue #334 covers the bucket links of `firebasestorage.v1beta` (discovery revision `20260717` in the pinned `google-api-python-client==2.199.0`). A link relates an existing Cloud Storage bucket to the Firebase project. The bucket and its objects stay with the local [Cloud Storage provider](gcp-storage.md). [Resource and methods](https://firebase.google.com/docs/reference/rest/storage/rest/v1beta/projects.buckets)

Start the simulator once with `--enable-firebase-storage` to register the configured project (`--gcp-project`, `--gcp-project-number`) in the team's database. The registration and the links stay there, so later starts do not need the flag. Without a registration every method returns 403.

## Methods

The REST base is `/_simulator/providers/gcp/firebasestorage/v1beta`. The project is named by its ID or number. Every request body is empty or `{}`.

| Method | Result | Google IAM permission |
| --- | --- | --- |
| [`projects.buckets.addFirebase`](https://firebase.google.com/docs/reference/rest/storage/rest/v1beta/projects.buckets/addFirebase) | Links an existing bucket of the project and returns it. 404 when Cloud Storage has no such bucket. | `firebasestorage.buckets.addFirebase` |
| [`projects.buckets.get`](https://firebase.google.com/docs/reference/rest/storage/rest/v1beta/projects.buckets/get) | Returns a linked bucket. 404 for a bucket without a link. | `firebasestorage.buckets.get` |
| [`projects.buckets.list`](https://firebase.google.com/docs/reference/rest/storage/rest/v1beta/projects.buckets/list) | Linked buckets by name: 50 per page without `pageSize`, at most 100. A `pageToken` needs the same `pageSize`. | `firebasestorage.buckets.list` |
| [`projects.buckets.removeFirebase`](https://firebase.google.com/docs/reference/rest/storage/rest/v1beta/projects.buckets/removeFirebase) | Removes the link and returns `{}`. The bucket and its objects are unchanged. 404 without a link. | `firebasestorage.buckets.removeFirebase` |

The permissions are those of Google's [role reference](https://docs.cloud.google.com/iam/docs/roles-permissions/firebasestorage). The simulator does not evaluate Google IAM: the configured project owner may call all four methods in that project. Everyone else, and a request that names another project, gets 403 with the name of the permission.

A returned bucket has the name `projects/{project_number}/buckets/{bucket_id}`. Deleting a bucket in Cloud Storage deletes its link. A new bucket of the same name is not linked until you link it.

Google does not document what `addFirebase` does with a bucket that is already linked. The simulator keeps the link and returns the bucket.

## Not served

These requests return 501 `UNIMPLEMENTED` with the reason:

- the default bucket (`projects.defaultBucket.create`, `projects.getDefaultBucket`, `projects.deleteDefaultBucket`), a bucket of Google's Spark pricing plan
- the object API of the Firebase client SDKs (`/firebasestorage/v0/`), including uploads, because Security Rules decide its access
- the Security Rules API (`/firebaserules/`)
- the Firebase Management API (`/firebase/`), which adds Firebase to a project

A link grants nothing. On Google Cloud you also give the Firebase service agent access to an imported bucket. The simulator has no service agent and sets no permission. [Imported buckets](https://firebase.google.com/docs/storage/web/start)

## Console and SDK

In the Google Cloud view, open **Cloud Storage for Firebase**. The [API reference](/_simulator/docs/gcp-firebase-storage.html) sends the same four requests. For the Python discovery client, set the endpoint to the simulator's origin plus `/_simulator/providers/gcp/firebasestorage/` and send the simulator's token.
