package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// Synthetic media of Amazon Rekognition. The simulator has no face, label or
// person model and recognizes nothing in an image or a video. The operator
// declares, by the SHA-256 of a file, what the operations answer for exactly
// that file. A file without a declaration is refused, never answered with
// "nothing found".

const (
	rekModel         = "rekognition"
	rekFaceModel     = "7.0" // reported by every collection and face operation
	rekFacesPerImage = 100   // "index the 100 largest faces in the input image"

	// Simulator limits, not Rekognition quotas.
	rekVectorSize  = 8
	rekLandmarks   = 30 // the LandmarkType values
	rekLabelCount  = 1000
	rekAppearances = 100 // of persons in one video
)

const rekognitionSchema = `CREATE TABLE IF NOT EXISTS aws_rekognition_media(
 sha256 TEXT PRIMARY KEY, document TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_rekognition_face_searches(
 id TEXT PRIMARY KEY, region TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL,
 created_ms INTEGER NOT NULL, document TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_rekognition_face_searches_created ON aws_rekognition_face_searches(created_ms);
CREATE UNIQUE INDEX IF NOT EXISTS aws_rekognition_face_searches_token ON aws_rekognition_face_searches(region, token) WHERE token<>'';`

// RekognitionMedia is the whole set of declarations. Synthetic is the
// operator's statement that no file shows a real person.
type RekognitionMedia struct {
	Synthetic bool                   `json:"synthetic"`
	Media     []RekognitionMediaFile `json:"media"`
}

// RekognitionMediaFile declares one image (faces, labels or both; an empty list
// declares that there are none) or one video.
type RekognitionMediaFile struct {
	SHA256 string            `json:"sha256"`
	Faces  []RekognitionFace `json:"faces"`
	Labels []json.RawMessage `json:"labels"` // each a Label of the official model
	Video  *RekognitionVideo `json:"video"`
}

// RekognitionFace is a synthetic face: its identity vector and a FaceDetail.
type RekognitionFace struct {
	Vector []*float64      `json:"vector"`
	Detail json.RawMessage `json:"detail"`
}

type RekognitionVideo struct {
	Metadata json.RawMessage     `json:"metadata"` // a VideoMetadata
	Persons  []RekognitionPerson `json:"persons"`
}

// RekognitionPerson is one appearance of a person whose face is visible.
type RekognitionPerson struct {
	TimestampMs *int64 `json:"timestampMs"`
	Index       *int64 `json:"index"`
	RekognitionFace
}

// RekognitionMediaCount reports how many files are declared now.
type RekognitionMediaCount struct {
	Images    int  `json:"images"`
	Videos    int  `json:"videos"`
	Synthetic bool `json:"synthetic"`
}

// rekFace is a declared face with its vector scaled to length 1.
type rekFace struct {
	Vector []float64
	Detail map[string]any
}

type rekPerson struct {
	Timestamp, Index int64
	Face             rekFace
}

// rekMedia is a stored declaration. A nil list was not declared.
type rekMedia struct {
	Faces    []rekFace
	Labels   []map[string]any
	Metadata map[string]any
	Persons  []rekPerson
}

var rekSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// RekognitionDeclareMedia replaces every declaration with set. It is not an AWS
// API; the server exposes it to the simulator operator only. A refusal changes
// nothing, and faces that a collection already holds stay.
func (e *Engine) RekognitionDeclareMedia(ctx context.Context, set RekognitionMedia) (done RekognitionMediaCount, err error) {
	if !set.Synthetic {
		return done, controlRefusal(http.StatusBadRequest, "synthetic must be true: declare only generated files that show no real person.")
	}
	if set.Media == nil {
		return done, controlRefusal(http.StatusBadRequest, "media must be a list; an empty list removes every declaration.")
	}
	model, err := loadModel(rekModel)
	if err != nil {
		return done, err
	}
	documents := map[string]string{}
	for i, file := range set.Media {
		at := fmt.Sprintf("media[%d]", i)
		media, err := rekDeclare(model, file, at)
		if _, twice := documents[file.SHA256]; twice && err == nil {
			err = invalid("%s repeats the sha256 of another entry.", at)
		}
		var refused *fault
		if errors.As(err, &refused) {
			return done, controlRefusal(http.StatusBadRequest, "%s", refused.message)
		}
		if err != nil {
			return done, err
		}
		document, err := json.Marshal(media)
		if err != nil {
			return done, err
		}
		documents[file.SHA256] = string(document)
		if file.Video != nil {
			done.Videos++
		} else {
			done.Images++
		}
	}
	done.Synthetic = true
	return done, (&request{e: e, ctx: ctx}).commit(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM aws_rekognition_media"); err != nil {
			return err
		}
		for sum, document := range documents {
			if _, err := tx.Exec("INSERT INTO aws_rekognition_media VALUES(?,?)", sum, document); err != nil {
				return err
			}
		}
		return nil
	})
}

func rekDeclare(model *Model, file RekognitionMediaFile, at string) (media rekMedia, err error) {
	if !rekSHA256.MatchString(file.SHA256) {
		return media, invalid("%s.sha256 must be 64 lowercase hexadecimal digits.", at)
	}
	if (file.Video != nil) == (file.Faces != nil || file.Labels != nil) {
		return media, invalid("%s needs faces, labels or both for an image, or video for a video.", at)
	}
	if file.Video != nil {
		return rekDeclareVideo(model, *file.Video, at+".video")
	}
	if len(file.Faces) > rekFacesPerImage || len(file.Labels) > rekLabelCount {
		return media, invalid("%s takes at most %d faces and %d labels.", at, rekFacesPerImage, rekLabelCount)
	}
	if file.Faces != nil {
		media.Faces = []rekFace{}
	}
	boxes := map[string]bool{}
	for i, declared := range file.Faces {
		face, err := rekDeclareFace(model, declared, fmt.Sprintf("%s.faces[%d]", at, i))
		if err != nil {
			return media, err
		}
		box := fmt.Sprint(face.Detail["BoundingBox"])
		if boxes[box] {
			return media, invalid("%s.faces[%d] has the BoundingBox of another face.", at, i)
		}
		boxes[box] = true
		media.Faces = append(media.Faces, face)
	}
	// Rekognition works on the largest faces first.
	slices.SortStableFunc(media.Faces, func(a, b rekFace) int { return cmp.Compare(b.area(), a.area()) })
	if file.Labels != nil {
		media.Labels = []map[string]any{}
	}
	names := map[string]bool{}
	for i, text := range file.Labels {
		path := fmt.Sprintf("%s.labels[%d]", at, i)
		label, err := rekDecode(model, "Label", text, path)
		if err != nil {
			return media, err
		}
		name := dataText(label["Name"])
		if name == "" || label["Confidence"] == nil || names[name] {
			return media, invalid("%s needs a Name of its own and a Confidence.", path)
		}
		names[name] = true
		for _, member := range []string{"Instances", "Parents", "Aliases", "Categories"} {
			if label[member] == nil {
				label[member] = []any{}
			}
		}
		media.Labels = append(media.Labels, label)
	}
	slices.SortStableFunc(media.Labels, func(a, b map[string]any) int {
		return cmp.Compare(b["Confidence"].(float64), a["Confidence"].(float64))
	})
	return media, nil
}

func rekDeclareVideo(model *Model, video RekognitionVideo, at string) (media rekMedia, err error) {
	if len(video.Persons) > rekAppearances {
		return media, invalid("%s takes at most %d appearances of persons.", at, rekAppearances)
	}
	if media.Metadata, err = rekDecode(model, "VideoMetadata", video.Metadata, at+".metadata"); err != nil {
		return media, err
	}
	length, sent := media.Metadata["DurationMillis"].(int64)
	if !sent || video.Persons == nil {
		return media, invalid("%s needs metadata with DurationMillis, and persons; an empty list declares that no person appears.", at)
	}
	media.Persons = []rekPerson{}
	seen := map[[2]int64]bool{}
	for i, person := range video.Persons {
		path := fmt.Sprintf("%s.persons[%d]", at, i)
		if person.TimestampMs == nil || person.Index == nil || *person.TimestampMs < 0 || *person.TimestampMs > length || *person.Index < 0 {
			return media, invalid("%s needs a timestampMs within the video and an index of 0 or more.", path)
		}
		key := [2]int64{*person.TimestampMs, *person.Index}
		if seen[key] {
			return media, invalid("%s repeats the timestampMs and index of another entry.", path)
		}
		seen[key] = true
		face, err := rekDeclareFace(model, person.RekognitionFace, path)
		if err != nil {
			return media, err
		}
		media.Persons = append(media.Persons, rekPerson{Timestamp: key[0], Index: key[1], Face: face})
	}
	return media, nil
}

func rekDecode(model *Model, shape string, text json.RawMessage, at string) (map[string]any, error) {
	var raw any
	if len(text) == 0 {
		return nil, invalid("%s is missing.", at)
	}
	if err := shieldExact(text, &raw); err != nil {
		return nil, err
	}
	decoded, err := (&decoder{model: model}).decode(shape, raw, at, 0)
	if err != nil {
		return nil, err
	}
	return stored(decoded).(map[string]any), nil
}

// rekDefaults are the members of a FaceDetail that Rekognition always returns.
var rekDefaults = []string{"BoundingBox", "Confidence", "Landmarks", "Pose", "Quality"}

func rekDeclareFace(model *Model, declared RekognitionFace, at string) (face rekFace, err error) {
	if face.Detail, err = rekDecode(model, "FaceDetail", declared.Detail, at+".detail"); err != nil {
		return face, err
	}
	for _, path := range []string{"BoundingBox.Left", "BoundingBox.Top", "BoundingBox.Width", "BoundingBox.Height", "Confidence", "Landmarks",
		"Pose.Pitch", "Pose.Roll", "Pose.Yaw", "Quality.Brightness", "Quality.Sharpness"} {
		if lookupPath(face.Detail, path) == nil {
			return face, invalid("%s.detail.%s is missing.", at, path)
		}
	}
	box := face.Detail["BoundingBox"].(map[string]any)
	for member, least := range map[string]float64{"Left": -1, "Top": -1, "Width": 0, "Height": 0} {
		if value := box[member].(float64); value < least || value > 1 || value == 0 && least == 0 {
			return face, invalid("%s.detail.BoundingBox must be ratios of the image with a width and a height above 0.", at)
		}
	}
	landmarks := map[any]bool{}
	for _, item := range face.Detail["Landmarks"].([]any) {
		landmark := item.(map[string]any)
		if landmark["Type"] == nil || landmark["X"] == nil || landmark["Y"] == nil || landmarks[landmark["Type"]] || len(landmarks) == rekLandmarks {
			return face, invalid("%s.detail.Landmarks takes one Type, X and Y for each kind of landmark.", at)
		}
		landmarks[landmark["Type"]] = true
	}
	length := 0.0
	for _, value := range declared.Vector {
		if value == nil || math.Abs(*value) > 1 {
			length = 0
			break
		}
		face.Vector = append(face.Vector, *value)
		length += *value * *value
	}
	if len(face.Vector) != rekVectorSize || len(declared.Vector) != rekVectorSize || length < 1e-6 {
		return face, invalid("%s.vector must be %d numbers from -1 to 1 that are not all 0.", at, rekVectorSize)
	}
	for i := range face.Vector {
		face.Vector[i] /= math.Sqrt(length)
	}
	return face, nil
}

func (f rekFace) area() float64 {
	box := f.Detail["BoundingBox"].(map[string]any)
	return box["Width"].(float64) * box["Height"].(float64)
}

// rekSimilarity is the simulator's rule: 100 times the cosine of the angle
// between two vectors of length 1, and 0 for an angle of 90 degrees or more.
func rekSimilarity(a, b []float64) float64 {
	dot := 0.0
	for i := range min(len(a), len(b)) {
		dot += a[i] * b[i]
	}
	return rekRound(100 * max(0, dot))
}

// detail returns the members of the face that attributes ask for. A requested
// attribute that the operator did not declare is absent.
func (f rekFace) detail(attributes any) map[string]any {
	wanted, _ := attributes.([]any)
	out := map[string]any{}
	for member, value := range f.Detail {
		if slices.Contains(rekDefaults, member) || slices.ContainsFunc(wanted, func(attribute any) bool {
			return attribute == "ALL" || strings.EqualFold(strings.ReplaceAll(dataText(attribute), "_", ""), member)
		}) {
			out[member] = value
		}
	}
	return out
}

// rekDeclared reads the declaration of a file; without one all lists are nil.
func rekDeclared(db querier, sum string) (media rekMedia, err error) {
	var document []byte
	err = db.QueryRow("SELECT document FROM aws_rekognition_media WHERE sha256=?", sum).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return media, nil
	}
	if err != nil {
		return media, err
	}
	return media, json.Unmarshal(document, &media)
}

func rekUndeclared(what, file, sum string) error {
	return invalid("The simulator recognizes no %s. Its operator has declared no synthetic %s for the %s with SHA-256 %s.", what, what, file, sum)
}

// rekFaces reads the declared faces of an image, the largest first.
func rekFaces(db querier, img rekImage) ([]rekFace, error) {
	media, err := rekDeclared(db, img.sum)
	if err == nil && media.Faces == nil {
		err = rekUndeclared("faces", "image", img.sum)
	}
	return media.Faces, err
}

// rekSomeFaces is rekFaces for a comparison or a search, which the reference
// refuses with InvalidParameterException when an image has no face.
func rekSomeFaces(db querier, img rekImage, member string) ([]rekFace, error) {
	faces, err := rekFaces(db, img)
	if err == nil && len(faces) == 0 {
		err = invalid("There are no faces in %s: at least one is needed.", member)
	}
	return faces, err
}

func rekDetectFaces(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	img, err := q.rekInput("Image")
	if err != nil {
		return nil, err
	}
	faces, err := rekFaces(mskReader{q.ctx, q.e.store.db}, img)
	if err != nil {
		return nil, err
	}
	details := []any{}
	for _, face := range faces {
		details = append(details, face.detail(q.input["Attributes"]))
	}
	return q.comprehendProject(map[string]any{"FaceDetails": details})
}

// rekUnfiltered accepts the quality filters that filter nothing here. AUTO lets
// the service choose the bar; the simulator has no measured quality to choose
// one from, and refuses to pretend that it applied LOW, MEDIUM or HIGH.
func rekUnfiltered(input map[string]any) error {
	if filter, sent := input["QualityFilter"]; sent && filter != "NONE" && filter != "AUTO" {
		return invalid("QualityFilter %v is not supported by the simulator: it filters no face. Send NONE or AUTO.", filter)
	}
	return nil
}

func rekThreshold(input map[string]any, member string) float64 {
	if threshold, sent := input[member].(float64); sent {
		return threshold
	}
	return 80
}

func rekCompareFaces(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := rekUnfiltered(q.input); err != nil {
		return nil, err
	}
	source, err := q.rekInput("SourceImage")
	if err != nil {
		return nil, err
	}
	target, err := q.rekInput("TargetImage")
	if err != nil {
		return nil, err
	}
	var sources, faces []rekFace
	if err := q.comprehendSnapshot(func(tx *sql.Tx) (err error) {
		if sources, err = rekSomeFaces(tx, source, "SourceImage"); err == nil {
			faces, err = rekSomeFaces(tx, target, "TargetImage")
		}
		return err
	}); err != nil {
		return nil, err
	}
	face := sources[0]
	matches, others := []map[string]any{}, []any{}
	for _, candidate := range faces {
		if similarity := rekSimilarity(face.Vector, candidate.Vector); similarity >= rekThreshold(q.input, "SimilarityThreshold") {
			matches = append(matches, map[string]any{"Similarity": similarity, "Face": candidate.detail(nil)})
		} else {
			others = append(others, candidate.detail(nil))
		}
	}
	return q.comprehendProject(map[string]any{"SourceImageFace": face.Detail, "FaceMatches": rekSorted(matches), "UnmatchedFaces": others})
}

// rekSorted orders matches by descending similarity.
func rekSorted(matches []map[string]any) []any {
	slices.SortStableFunc(matches, func(a, b map[string]any) int {
		return cmp.Compare(b["Similarity"].(float64), a["Similarity"].(float64))
	})
	out := []any{}
	for _, match := range matches {
		out = append(out, match)
	}
	return out
}

func rekDetectLabels(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	features, _ := q.input["Features"].([]any)
	properties := slices.Contains(features, any("IMAGE_PROPERTIES"))
	general := len(features) == 0 || slices.Contains(features, any("GENERAL_LABELS"))
	for _, option := range []struct {
		path, feature string
		served        bool
	}{{"MaxLabels", "GENERAL_LABELS", general}, {"MinConfidence", "GENERAL_LABELS", general}, {"Settings.GeneralLabels", "GENERAL_LABELS", general}, {"Settings.ImageProperties", "IMAGE_PROPERTIES", properties}} {
		if !option.served && lookupPath(q.input, option.path) != nil {
			return nil, invalid("%s needs the feature %s.", option.path, option.feature)
		}
	}
	img, err := q.rekInput("Image")
	if err != nil {
		return nil, err
	}
	if img.width > rekLabelSide || img.height > rekLabelSide {
		return nil, Failure("ImageTooLargeException", fmt.Sprintf("DetectLabels takes images of at most %d pixels in width and height.", rekLabelSide))
	}
	out := map[string]any{}
	if general {
		media, err := rekDeclared(mskReader{q.ctx, q.e.store.db}, img.sum)
		if err != nil {
			return nil, err
		}
		if media.Labels == nil {
			return nil, rekUndeclared("labels", "image", img.sum)
		}
		out["Labels"], out["LabelModelVersion"] = rekLabels(media.Labels, q.input), "operator-declared"
	}
	if properties {
		hues := int64(rekDefaultHues)
		if n, sent := lookupPath(q.input, "Settings.ImageProperties.MaxDominantColors").(int64); sent {
			hues = n
		}
		if out["ImageProperties"], err = q.rekProperties(img, int(hues)); err != nil {
			return nil, err
		}
	}
	return q.comprehendProject(out)
}

// rekLabels selects declared labels, which are sorted by confidence. With
// inclusion filters a label needs its name or one of its categories in them;
// an exclusion filter that names either always wins.
func rekLabels(labels []map[string]any, input map[string]any) []any {
	least, most := 55.0, int64(rekLabelCount)
	if value, sent := input["MinConfidence"].(float64); sent {
		least = value
	}
	if value, sent := input["MaxLabels"].(int64); sent {
		most = value
	}
	filters, _ := lookupPath(input, "Settings.GeneralLabels").(map[string]any)
	out := []any{}
	for _, label := range labels {
		named := func(names, categories string) (sent, found bool) {
			byName, _ := filters[names].([]any)
			byCategory, _ := filters[categories].([]any)
			return len(byName)+len(byCategory) > 0, slices.Contains(byName, label["Name"]) || slices.ContainsFunc(label["Categories"].([]any), func(category any) bool {
				return slices.Contains(byCategory, category.(map[string]any)["Name"])
			})
		}
		only, included := named("LabelInclusionFilters", "LabelCategoryInclusionFilters")
		_, excluded := named("LabelExclusionFilters", "LabelCategoryExclusionFilters")
		if int64(len(out)) < most && label["Confidence"].(float64) >= least && (included || !only) && !excluded {
			out = append(out, label)
		}
	}
	return out
}
