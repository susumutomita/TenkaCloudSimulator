package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// Faces of Amazon Rekognition collections. A face is a catalog row under its
// collection; its vector lies in the row beside the official Face members, and
// no response shows it. FaceCount changes in the transaction that changes the
// faces, and deleting a collection deletes them.

// rekCollectionFaces bounds one collection. It is a simulator limit; the
// Rekognition quota is 20 million face vectors.
const rekCollectionFaces = 1000

// rekAuthorizeCollection authorizes the collection a request names, whether or
// not it exists.
func (q *request) rekAuthorizeCollection() error {
	id := dataText(q.input["CollectionId"])
	return q.authorize(q.formatARN(q.b.spec.resource("collection"), id, id, nil))
}

func (q *request) rekCollection(db querier) (row, error) {
	id := dataText(q.input["CollectionId"])
	r, err := findBy(db, rekModel, q.region, "collection", "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return r, &fault{kind: "notfound", message: "The collection " + id + " does not exist."}
	}
	return r, err
}

// rekCount stores the number of faces with the collection.
func (q *request) rekCount(tx *sql.Tx, collection row) error {
	n, err := countKind(tx, rekModel, q.region, "face", collection.ID)
	if err != nil {
		return err
	}
	if n > rekCollectionFaces {
		return &fault{kind: "limit", message: fmt.Sprintf("The simulator keeps at most %d faces in a collection.", rekCollectionFaces)}
	}
	collection.Document["FaceCount"] = n
	return updateRow(tx, collection)
}

// rekIdentifier derives an identifier of the documented form from its parts.
func rekIdentifier(parts ...string) string {
	h := rekHash([]byte(strings.Join(parts, "\x00")))
	return h[:8] + "-" + h[8:12] + "-5" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

func rekIndexFaces(q *request) (map[string]any, error) {
	if err := q.rekAuthorizeCollection(); err != nil {
		return nil, err
	}
	if err := rekUnfiltered(q.input); err != nil {
		return nil, err
	}
	if _, err := q.rekCollection(mskReader{q.ctx, q.e.store.db}); err != nil {
		return nil, err
	}
	img, err := q.rekInput("Image")
	if err != nil {
		return nil, err
	}
	most := int64(rekFacesPerImage)
	if n, sent := q.input["MaxFaces"].(int64); sent {
		most = min(most, n)
	}
	external := dataText(q.input["ExternalImageId"])
	records, unindexed := []any{}, []any{}
	err = q.commit(func(tx *sql.Tx) error {
		collection, err := q.rekCollection(tx)
		if err != nil {
			return err
		}
		faces, err := rekFaces(tx, img)
		if err != nil {
			return err
		}
		for i, face := range faces {
			detail := face.detail(q.input["DetectionAttributes"])
			if int64(i) >= most {
				unindexed = append(unindexed, map[string]any{"Reasons": []any{"EXCEEDS_MAX_FACES"}, "FaceDetail": detail})
				continue
			}
			stored, err := q.rekStoreFace(tx, collection, img, external, face)
			if err != nil {
				return err
			}
			records = append(records, map[string]any{"Face": stored, "FaceDetail": detail})
		}
		return q.rekCount(tx, collection)
	})
	if err != nil {
		return nil, err
	}
	return q.comprehendProject(map[string]any{"FaceModelVersion": rekFaceModel, "FaceRecords": records, "UnindexedFaces": unindexed})
}

// rekStoreFace keeps one face. Its name is a digest of the image, the external
// image ID and the declared face, so indexing the same image again finds it and
// stores no duplicate. Its identifier also depends on the collection and on the
// sequence of the row, so no other face ever has it, in another collection or
// after a deletion.
func (q *request) rekStoreFace(tx *sql.Tx, collection row, img rekImage, external string, face rekFace) (map[string]any, error) {
	identity, err := json.Marshal([]any{face.Vector, face.Detail["BoundingBox"]})
	if err != nil {
		return nil, err
	}
	name := rekHash([]byte(strings.Join([]string{img.sum, external, string(identity)}, "\x00")))
	kept, err := findBy(tx, rekModel, q.region, "face", collection.ID, name, "name")
	if err == nil || !errors.Is(err, sql.ErrNoRows) {
		return kept.Document, err
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return nil, err
	}
	id := rekIdentifier(collection.ARN, strconv.FormatInt(seq, 10), name)
	document := map[string]any{"FaceId": id, "ImageId": rekIdentifier(img.sum), "BoundingBox": face.Detail["BoundingBox"],
		"Confidence": face.Detail["Confidence"], "IndexFacesModelVersion": rekFaceModel, "vector": face.Vector}
	if external != "" {
		document["ExternalImageId"] = external
	}
	return document, insertUnchecked(tx, row{Service: rekModel, Region: q.region, Kind: "face", Parent: collection.ID, ID: id, Name: name,
		ARN: q.formatARN(q.b.spec.resource("face"), id, name, &collection), Document: document, Tags: map[string]string{}, Seq: seq})
}

func rekDeleteFaces(q *request) (map[string]any, error) {
	if err := q.rekAuthorizeCollection(); err != nil {
		return nil, err
	}
	deleted, missing := []any{}, []any{}
	err := q.commit(func(tx *sql.Tx) error {
		collection, err := q.rekCollection(tx)
		if err != nil {
			return err
		}
		seen := map[any]bool{}
		for _, id := range q.input["FaceIds"].([]any) {
			if seen[id] {
				continue
			}
			seen[id] = true
			result, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind='face' AND parent=? AND id=?", rekModel, q.region, collection.ID, id)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				missing = append(missing, map[string]any{"FaceId": id, "Reasons": []any{"FACE_NOT_FOUND"}})
				continue
			}
			deleted = append(deleted, id)
		}
		return q.rekCount(tx, collection)
	})
	if err != nil {
		return nil, err
	}
	return q.comprehendProject(map[string]any{"DeletedFaces": deleted, "UnsuccessfulFaceDeletions": missing})
}

// rekListFaces adds the face model version to the shared list.
func rekListFaces(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err == nil {
		out["FaceModelVersion"] = rekFaceModel
	}
	return out, err
}

func rekFaceListed(input, document map[string]any) bool {
	ids, sent := input["FaceIds"].([]any)
	return !sent || slices.Contains(ids, document["FaceId"])
}

// rekListCollections answers the parallel lists of identifiers and versions.
func rekListCollections(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	versions := []any{}
	for range out["CollectionIds"].([]any) {
		versions = append(versions, rekFaceModel)
	}
	out["FaceModelVersions"] = versions
	return out, nil
}

// rekFaceTags keeps tags off faces, which are not taggable resources.
func rekFaceTags(input map[string]any) error {
	if strings.Contains(dataText(input["ResourceArn"]), "/face/") {
		return invalid("A face cannot be tagged.")
	}
	return nil
}

// rekStored lists the faces of the collection a request names.
func (q *request) rekStored(db querier) ([]row, error) {
	collection, err := q.rekCollection(db)
	if err != nil {
		return nil, err
	}
	return list(db, rekModel, q.region, "face", collection.ID)
}

func rekVector(face row) []float64 {
	values, _ := face.Document["vector"].([]any)
	out := make([]float64, 0, len(values))
	for _, value := range values {
		number, _ := Number(value)
		out = append(out, number)
	}
	return out
}

// rekMatches compares a vector with stored faces and returns the ones at or
// above the threshold, the most similar first.
func rekMatches(faces []row, vector []float64, threshold float64) []any {
	matches := []map[string]any{}
	for _, face := range faces {
		if similarity := rekSimilarity(vector, rekVector(face)); similarity >= threshold {
			found := maps.Clone(face.Document)
			delete(found, "vector") // a stored job keeps only the official members
			matches = append(matches, map[string]any{"Similarity": similarity, "Face": found})
		}
	}
	return rekSorted(matches)
}

// rekSearched answers a search of faces for a vector.
func (q *request) rekSearched(faces []row, vector []float64, searched map[string]any) (map[string]any, error) {
	matches := rekMatches(faces, vector, rekThreshold(q.input, "FaceMatchThreshold"))
	if most, sent := q.input["MaxFaces"].(int64); sent && int64(len(matches)) > most {
		matches = matches[:most]
	}
	searched["FaceMatches"], searched["FaceModelVersion"] = matches, rekFaceModel
	return q.comprehendProject(searched)
}

func rekSearchFaces(q *request) (map[string]any, error) {
	if err := q.rekAuthorizeCollection(); err != nil {
		return nil, err
	}
	var faces []row
	if err := q.comprehendSnapshot(func(tx *sql.Tx) (err error) {
		faces, err = q.rekStored(tx)
		return err
	}); err != nil {
		return nil, err
	}
	id := q.input["FaceId"]
	at := slices.IndexFunc(faces, func(r row) bool { return r.ID == id })
	if at < 0 {
		return nil, &fault{kind: "notfound", message: fmt.Sprintf("The face %v is not in the collection.", id)}
	}
	vector := rekVector(faces[at])
	// "The response doesn't include the face you are searching for."
	return q.rekSearched(slices.Delete(faces, at, at+1), vector, map[string]any{"SearchedFaceId": id})
}

// rekSearchFacesByImage searches for the largest face of the image.
func rekSearchFacesByImage(q *request) (map[string]any, error) {
	if err := q.rekAuthorizeCollection(); err != nil {
		return nil, err
	}
	if err := rekUnfiltered(q.input); err != nil {
		return nil, err
	}
	img, err := q.rekInput("Image")
	if err != nil {
		return nil, err
	}
	var wanted []rekFace
	var faces []row
	if err := q.comprehendSnapshot(func(tx *sql.Tx) (err error) {
		if faces, err = q.rekStored(tx); err == nil {
			wanted, err = rekSomeFaces(tx, img, "Image")
		}
		return err
	}); err != nil {
		return nil, err
	}
	face := wanted[0]
	return q.rekSearched(faces, face.Vector, map[string]any{"SearchedFaceBoundingBox": face.Detail["BoundingBox"], "SearchedFaceConfidence": face.Detail["Confidence"]})
}
