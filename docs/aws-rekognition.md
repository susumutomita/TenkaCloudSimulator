# Amazon Rekognition

The simulator measures the colours, brightness, contrast and sharpness of an image from its pixels. It has no face, label or person model and recognises nothing: every other answer comes from synthetic data that the operator declared for exactly that file. A file without a declaration is refused, never answered with "nothing found". Everything stays in the team's SQLite database; no image or video is stored by these operations, and nothing leaves the process. Shapes and errors come from the pinned botocore 1.41.6 model `rekognition`.

## Operations

| Operation | IAM action and resource | Behaviour |
| --- | --- | --- |
| [DetectLabels](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_DetectLabels.html) | `rekognition:DetectLabels` on `*` | `IMAGE_PROPERTIES` is computed from the pixels (below). `GENERAL_LABELS`, the default, answers with declared labels and `LabelModelVersion` `operator-declared`. |
| [DetectFaces](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_DetectFaces.html) | `rekognition:DetectFaces` on `*` | Declared faces, the largest first. A requested attribute that was not declared is absent. |
| [CompareFaces](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_CompareFaces.html) | `rekognition:CompareFaces` on `*` | Compares the largest declared face of the source with every declared face of the target. An image declared without faces is refused with `InvalidParameterException`, as AWS documents. |
| [IndexFaces](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_IndexFaces.html) | `rekognition:IndexFaces` on the collection | Stores declared faces. The same image, collection and external ID store no duplicate. A `FaceId` is never used again, in another collection or after a deletion. Faces beyond `MaxFaces` are reported with `EXCEEDS_MAX_FACES`. |
| [ListFaces](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_ListFaces.html) | `rekognition:ListFaces` on the collection | Pages of at most 100, optionally only `FaceIds`. |
| [SearchFaces](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_SearchFaces.html), [SearchFacesByImage](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_SearchFacesByImage.html) | the action of the same name on the collection | The most similar face first; the searched face itself is left out of SearchFaces. |
| [DeleteFaces](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_DeleteFaces.html) | `rekognition:DeleteFaces` on the collection | An unknown face is reported with `FACE_NOT_FOUND`. |
| [StartFaceSearch](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_StartFaceSearch.html) | `rekognition:StartFaceSearch` on the collection | Searches the declared persons of a video in S3. |
| [GetFaceSearch](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_GetFaceSearch.html) | `rekognition:GetFaceSearch` on `*` | Reads a job, by `TIMESTAMP` or `INDEX`. |
| [ListCollections](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_ListCollections.html) | `rekognition:ListCollections` on `*` | Collection IDs and their face model version, always `7.0`. |

Collections and projects can also be created, described, deleted and tagged. `FaceCount` of [DescribeCollection](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_DescribeCollection.html) counts the stored faces, and DeleteCollection deletes them. IAM actions and resources follow the [service authorization reference](https://servicereference.us-east-1.amazonaws.com/v1/rekognition/rekognition.json).

An image is `Bytes` or an `S3Object` of the local S3 store in the Region of the request. The caller also needs `s3:GetObject` on the object. A missing object, one in another Region and one the caller may not read give the same `InvalidS3ObjectException`.

## Image properties

AWS does not publish how it computes these values. The rules below are the simulator's own, and its numbers are not comparable to those of the service.

| Value | Rule |
| --- | --- |
| Luma | 0.299 R + 0.587 G + 0.114 B of the 8-bit channels; transparent pixels lie on white |
| `Brightness` | Mean luma, as a percentage of 255 |
| `Contrast` | Standard deviation of the luma, as a percentage of 127.5, the largest possible |
| `Sharpness` | Mean height of the luma steps between horizontal and vertical neighbours, weighted by the height, as a percentage of 255; 0 for a flat image |
| `DominantColors` | Pixels are grouped by the three highest bits of each channel. The largest groups come first, each with its mean colour and its share of all pixels (`PixelPercent`) |
| `CSSColor` | The nearest [CSS named colour](https://www.w3.org/TR/css-color-4/#named-colors) by the distance of the three channels |

`SimplifiedColor` is left out because AWS does not list its 12 names. `Foreground` and `Background` are left out because nothing separates them.

## Synthetic media

The operator declares files with the administrator token. **Declare only generated files. No image or video of a real person may be declared**, and the request must state this with `"synthetic": true`. Nothing checks the content of a file, because only its SHA-256 is sent.

`POST /_simulator/v1/rekognition/media`

```json
{"synthetic": true, "media": [
  {"sha256": "<SHA-256 of an image>", "labels": [{"Name": "Square", "Confidence": 97}],
   "faces": [{"vector": [1, 0, 0, 0, 0, 0, 0, 0], "detail": {
     "BoundingBox": {"Left": 0.1, "Top": 0.1, "Width": 0.4, "Height": 0.5}, "Confidence": 99,
     "Landmarks": [{"Type": "nose", "X": 0.3, "Y": 0.3}], "Pose": {"Pitch": 0, "Roll": 0, "Yaw": 0},
     "Quality": {"Brightness": 50, "Sharpness": 60}}}]},
  {"sha256": "<SHA-256 of a video>", "video": {"metadata": {"DurationMillis": 1000},
   "persons": [{"timestampMs": 400, "index": 0, "vector": ["..."], "detail": {"...": "..."}}]}}]}
```

- Each request replaces all declarations of the team; an empty list removes them. Stored faces and jobs stay.
- `detail` is a [FaceDetail](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_FaceDetail.html) and needs the five default attributes. `labels` are [Label](https://docs.aws.amazon.com/rekognition/latest/APIReference/API_Label.html) structures. `"faces": []` declares an image without a face.
- `vector` is the synthetic identity: 8 numbers from -1 to 1. **Similarity is 100 times the cosine of two vectors**, 0 when it is negative, rounded to 4 decimals. This is the simulator's rule. Give one person equal or close vectors.
- At most 1 MiB for the request, 100 faces and 1000 labels for an image and 100 appearances for a video.

With inclusion filters, a label needs its name or one of its categories in them, and an exclusion filter always wins. AWS does not document how it combines the two inclusion filters.

## Video face search

The video is read from S3 to find its declaration and is never decoded. The job is finished when StartFaceSearch answers: `SUCCEEDED`, or `FAILED` with a `StatusMessage` when it has more than 500 face matches. `IN_PROGRESS` never appears. As [AWS documents](https://docs.aws.amazon.com/rekognition/latest/dg/api-video.html), results and a `ClientRequestToken` last 7 days. The simulator keeps only the newest 50 jobs. An appearance without a match is listed without `FaceMatches`. `Person.BoundingBox` repeats the box of the face. `NotificationChannel` is refused.

## Limits

- From the [AWS quotas](https://docs.aws.amazon.com/rekognition/latest/dg/limits.html): PNG or JPEG, at least 80 pixels on each side, 5 MB as `Bytes`, and 10,000 pixels on each side for DetectLabels. More `Bytes` are refused with `InvalidParameterException`.
- Simulator limits, checked before an image is decoded: 8,388,608 pixels and 50 scans of a JPEG file for `IMAGE_PROPERTIES`. One image is decoded at a time. An S3 object has at most 8 MiB (AWS: 15 MB).
- Simulator limits for a request body above 256 KiB, applied before authorization: about 4096 JSON values, or `InvalidParameterException`. Two such bodies are held at a time and others wait, together with the large uploads of other catalog services.
- A collection holds at most 1000 faces (AWS: 20 million), then IndexFaces answers `ServiceQuotaExceededException`.
- `QualityFilter` takes `NONE` and `AUTO`, which filter nothing. `LOW`, `MEDIUM` and `HIGH` are refused, because the simulator has no quality bar.
- `S3Object.Version` is refused, and so is `UserId` in ListFaces.

## Not implemented

These answer `UnknownOperationException` (HTTP 501):

- StartMediaAnalysisJob and the stream processors. AWS [closed them to new customers](https://docs.aws.amazon.com/rekognition/latest/dg/rekognition-availability-changes.html) on April 30, 2026.
- Moderation, text, celebrities, protective equipment, users of a collection, Face Liveness and every other video analysis.
- Custom Labels datasets, project versions and project policies. A project is only a record.
