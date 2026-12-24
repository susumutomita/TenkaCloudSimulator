package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

// rekPNG is a red image whose last quarter of the columns is white.
func rekPNG(t *testing.T, width int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, 80))
	draw.Draw(img, img.Bounds(), image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)
	draw.Draw(img, image.Rect(width*3/4, 0, width, 80), image.White, image.Point{}, draw.Src)
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func rekDetail(left, width float64) string {
	return fmt.Sprintf(`{"BoundingBox":{"Left":%g,"Top":0.1,"Width":%g,"Height":0.5},"Confidence":99,"Landmarks":[{"Type":"nose","X":0.2,"Y":0.3}],"Pose":{"Pitch":0,"Roll":0,"Yaw":0},"Quality":{"Brightness":50,"Sharpness":60},"Smile":{"Value":true,"Confidence":90}}`, left, width)
}

func TestRekognitionMeasuresPixelsAndAnswersOnlyForDeclaredSyntheticMedia(t *testing.T) {
	h := newHarness(t, rekognition)
	group, other, empty, video := rekPNG(t, 100), rekPNG(t, 200), rekPNG(t, 80), []byte("synthetic video")
	h.engine.cfg.RekognitionObject = func(_ context.Context, _ *sql.Tx, region, bucket, key string, _ int) ([]byte, error) {
		if data := map[string][]byte{"group.png": group, "clip.mp4": video}[key]; data != nil && region == "us-east-1" {
			return data, nil
		}
		return nil, sql.ErrNoRows
	}
	call := func(op, format string, args ...any) reply {
		return h.json1("rekognition", op, json.RawMessage(fmt.Sprintf(format, args...)))
	}
	inline := func(data []byte) string { return `{"Bytes":"` + base64.StdEncoding.EncodeToString(data) + `"}` }
	object := func(key string) string { return `{"S3Object":{"Bucket":"media","Name":"` + key + `"}}` }

	want := `{"ImageProperties":{"DominantColors":[{"Blue":0,"CSSColor":"red","Green":0,"HexCode":"#ff0000","PixelPercent":75,"Red":255},{"Blue":255,"CSSColor":"white","Green":255,"HexCode":"#ffffff","PixelPercent":25,"Red":255}],"Quality":{"Brightness":47.425,"Contrast":60.7084,"Sharpness":70.1}}}`
	for _, input := range []string{inline(group), object("group.png")} {
		if got := call("DetectLabels", `{"Image":%s,"Features":["IMAGE_PROPERTIES"]}`, input); strings.TrimSpace(got.raw) != want {
			t.Fatalf("image properties %s", got.raw)
		}
	}
	h.policy.deny["s3:GetObject arn:aws:s3:::media/group.png"] = true
	expect(t, call("DetectLabels", `{"Image":%s,"Features":["IMAGE_PROPERTIES"]}`, object("group.png")), 400, "InvalidS3ObjectException")
	huge := bytes.Clone(group)
	copy(huge[16:24], []byte{0, 0, 0x27, 0x10, 0, 0, 0x27, 0x10}) // the header claims 10,000 x 10,000 pixels
	copy(huge[29:33], []byte{0x35, 0x2c, 0xf5, 0x70})
	expect(t, call("DetectLabels", `{"Image":%s,"Features":["IMAGE_PROPERTIES"]}`, inline(huge)), 400, "ImageTooLargeException")
	expect(t, call("DetectFaces", `{"Image":%s}`, inline([]byte("GIF89a"))), 400, "InvalidImageFormatException")
	if refused := call("DetectFaces", `{"Image":%s}`, inline(group)); refused.code() != "InvalidParameterException" || !strings.Contains(refused.raw, "declared no synthetic faces") {
		t.Fatalf("undeclared image %s", refused.raw)
	}

	var set RekognitionMedia
	text := fmt.Sprintf(`{"media":[
			{"sha256":%q,"labels":[{"Name":"Drawing","Confidence":90}],"faces":[{"vector":[0,1,0,0,0,0,0,0],"detail":%s},{"vector":[1,0,0,0,0,0,0,0],"detail":%s}]},
			{"sha256":%q,"faces":[]},
			{"sha256":%q,"faces":[{"vector":[0.9,0.1,0,0,0,0,0,0],"detail":%s}]},
			{"sha256":%q,"video":{"metadata":{"DurationMillis":2000},"persons":[{"timestampMs":500,"index":1,"vector":[1,0,0,0,0,0,0,0],"detail":%s},{"timestampMs":100,"index":2,"vector":[1,0,0,0,0,0,0,0],"detail":%s}]}}]}`,
		rekHash(group), rekDetail(0.6, 0.2), rekDetail(0.1, 0.4), rekHash(empty), rekHash(other), rekDetail(0.1, 0.3), rekHash(video), rekDetail(0, 0.2), rekDetail(0.3, 0.2))
	if err := json.Unmarshal([]byte(text), &set); err != nil {
		t.Fatal(err)
	}
	_, refused := h.engine.RekognitionDeclareMedia(context.Background(), set)
	set.Synthetic = true
	if _, err := h.engine.RekognitionDeclareMedia(context.Background(), set); err != nil || refused == nil {
		t.Fatalf("declaration %v, without the synthetic statement %v", err, refused)
	}
	if labels := call("DetectLabels", `{"Image":%s}`, inline(group)); !strings.Contains(labels.raw, `"Name":"Drawing"`) {
		t.Fatalf("declared labels %s", labels.raw)
	}
	if faces := call("DetectFaces", `{"Image":%s}`, inline(group)); len(faces.body["FaceDetails"].([]any)) != 2 || strings.Contains(faces.raw, "Smile") {
		t.Fatalf("declared faces %s", faces.raw)
	}
	expect(t, call("CreateCollection", `{"CollectionId":"team"}`), 200, "")
	var indexed reply
	for range 2 { // indexing the same image again stores no duplicate
		indexed = call("IndexFaces", `{"CollectionId":"team","Image":%s,"ExternalImageId":"group"}`, inline(group))
		expect(t, indexed, 200, "")
	}
	face := func(i int) string {
		return indexed.body["FaceRecords"].([]any)[i].(map[string]any)["Face"].(map[string]any)["FaceId"].(string)
	}
	count := func() string { return asText(call("DescribeCollection", `{"CollectionId":"team"}`).body["FaceCount"]) }
	first := call("ListFaces", `{"CollectionId":"team","MaxResults":1}`)
	if count() != "2" || len(first.body["Faces"].([]any)) != 1 || strings.Contains(first.raw, "vector") {
		t.Fatalf("%s faces, listed %s", count(), first.raw)
	}
	expect(t, call("ListFaces", `{"CollectionId":"team","MaxResults":1,"FaceIds":[%q],"NextToken":%q}`, face(0), first.body["NextToken"]), 400, "InvalidPaginationTokenException")
	if found := call("SearchFacesByImage", `{"CollectionId":"team","Image":%s}`, inline(other)); strings.Count(found.raw, `"Similarity":99.3884`) != 1 || !strings.Contains(found.raw, face(0)) || strings.Contains(found.raw, face(1)) {
		t.Fatalf("search by image %s", found.raw)
	}
	if found := call("SearchFaces", `{"CollectionId":"team","FaceId":%q}`, face(0)); len(found.body["FaceMatches"].([]any)) != 0 {
		t.Fatalf("search %s", found.raw)
	}
	if compared := call("CompareFaces", `{"SourceImage":%s,"TargetImage":%s}`, inline(other), inline(group)); len(compared.body["FaceMatches"].([]any)) != 1 || len(compared.body["UnmatchedFaces"].([]any)) != 1 {
		t.Fatalf("comparison %s", compared.raw)
	}
	expect(t, call("CompareFaces", `{"SourceImage":%s,"TargetImage":%s}`, inline(other), inline(empty)), 400, "InvalidParameterException")

	start := func(threshold int) reply {
		return call("StartFaceSearch", `{"CollectionId":"team","Video":%s,"ClientRequestToken":"once","FaceMatchThreshold":%d}`, object("clip.mp4"), threshold)
	}
	job := start(90)
	expect(t, job, 200, "")
	if again := start(90); again.body["JobId"] != job.body["JobId"] {
		t.Fatalf("repeated start %s", again.raw)
	}
	expect(t, start(91), 400, "IdempotentParameterMismatchException")
	result := call("GetFaceSearch", `{"JobId":%q,"MaxResults":1}`, job.body["JobId"])
	if result.body["JobStatus"] != "SUCCEEDED" || !strings.Contains(result.raw, `"Timestamp":100`) || !strings.Contains(result.raw, face(0)) || result.body["NextToken"] == nil {
		t.Fatalf("job %s", result.raw)
	}
	if next := call("GetFaceSearch", `{"JobId":%q,"NextToken":%q}`, job.body["JobId"], result.body["NextToken"]); !strings.Contains(next.raw, `"Timestamp":500`) || !strings.Contains(next.raw, face(0)) {
		t.Fatalf("second page %s", next.raw)
	}
	h.now = h.now.Add(7 * 24 * time.Hour)
	expect(t, call("GetFaceSearch", `{"JobId":%q}`, job.body["JobId"]), 400, "ResourceNotFoundException")

	if deleted := call("DeleteFaces", `{"CollectionId":"team","FaceIds":[%q,%q]}`, face(1), rekIdentifier("none")); !strings.Contains(deleted.raw, "FACE_NOT_FOUND") || count() != "1" {
		t.Fatalf("deletion %s", deleted.raw)
	}
	h.policy.deny["rekognition:DeleteFaces arn:aws:rekognition:us-east-1:000000000000:collection/team"] = true
	expect(t, call("DeleteFaces", `{"CollectionId":"team","FaceIds":[%q]}`, face(0)), 400, "AccessDeniedException")
	ids := map[string]bool{face(0): true, face(1): true} // no later face has the ID of an earlier one
	for _, id := range []string{"team", "second"} {
		call("CreateCollection", `{"CollectionId":%q}`, id)
		indexed = call("IndexFaces", `{"CollectionId":%q,"Image":%s,"ExternalImageId":"group"}`, id, inline(group))
		ids[face(1)] = true
		expect(t, call("DeleteCollection", `{"CollectionId":%q}`, id), 200, "")
	}
	if len(ids) != 4 {
		t.Fatalf("face IDs %v", ids)
	}
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='rekognition'").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d rows left: %v", left, err)
	}
}

// A body above the ordinary bound is counted and waits for a place before the
// caller is authorized.
func TestRekognitionBoundsLargeBodiesBeforeAuthorization(t *testing.T) {
	h := newHarness(t, rekognition)
	h.faults = nil // The test counts the allocations of its request.
	h.policy.deny["rekognition:CompareFaces"] = true
	send := func(body string) reply {
		req := httptest.NewRequest("POST", "/", strings.NewReader(body))
		req.Header.Set("X-Amz-Target", "RekognitionService.CompareFaces")
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		sign(req, "rekognition", "us-east-1")
		return h.do(req)
	}
	many := `{"SourceImage":[` + strings.Repeat("{},", 3<<20) + `{}]}`
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	refused := send(many)
	runtime.ReadMemStats(&after)
	expect(t, refused, 400, "InvalidParameterException")
	if made := after.Mallocs - before.Mallocs; made > 10000 || !strings.Contains(refused.raw, "bounded") || len(h.policy.calls) != 0 {
		t.Fatalf("%d allocations, %s", made, refused.raw)
	}

	large := `{"SourceImage":{"Bytes":"` + strings.Repeat("A", 1<<20) + `"},"TargetImage":{"S3Object":{"Bucket":"bucket","Name":"n[{,\\\""}}}`
	ordinary := `{"SourceImage":{},"TargetImage":{}}`
	for range largeBodiesAtOnce {
		h.engine.largeBodies <- struct{}{}
	}
	expect(t, send(ordinary+strings.Repeat(" ", maxRequestBytes-len(ordinary))), 400, "AccessDeniedException")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	h.ctx = ctx
	if waited := send(large); waited.status == 200 || waited.code() == "AccessDeniedException" || ctx.Err() == nil {
		t.Fatalf("a large body did not wait: %s", waited.raw)
	}
	h.ctx = nil
	<-h.engine.largeBodies
	for range 2 {
		expect(t, send(large), 400, "AccessDeniedException")
		if held := len(h.engine.largeBodies); held != largeBodiesAtOnce-1 {
			t.Fatalf("%d places held", held)
		}
	}
}
