package catalog

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Place search of Amazon Location Service. The simulator has no place of
// Esri, HERE or Grab. The team operator supplies the places, the same for
// every place index and Region, and every answer names that source. AWS does
// not document how a provider matches text, so the matching rule here is the
// simulator's own.

const (
	// locationPlaceSource is the DataSource of every search, a supplemental
	// category of every place and the beginning of every PlaceId.
	locationPlaceSource = "SimulatorOperatorData"

	// Simulator limits.
	locationPlaceCount     = 1000
	locationPlaceLanguages = 10

	locationPlaceSupplements = 10 // the model's maximum of SupplementalCategories
)

var (
	// The categories a search can filter on, from the guide page "Place
	// categories and filtering results with Amazon Location".
	locationPlaceTypes = []string{"AddressType", "StreetType", "IntersectionType", "PointOfInterestType", "CountryType", "RegionType", "SubRegionType",
		"MunicipalityType", "NeighborhoodType", "PostalCodeType"}
	locationInterests = []string{"Airport", "Amusement Park", "Aquarium", "Art Gallery", "ATM", "Bakery", "Bank", "Bar", "Beauty Salon", "Bus Station", "Car Dealer",
		"Car Rental", "Car Repair", "Car Wash", "Cemetery", "Cinema", "City Hall", "Clothing Store", "Coffee Shop", "Consumer Electronics Store", "Convenience Store",
		"Court House", "Dentist", "Embassy", "Fire Station", "Fitness Center", "Gas Station", "Government Office", "Grocery", "Higher Education", "Hospital", "Hotel",
		"Laundry", "Library", "Liquor Store", "Lodging", "Market", "Medical Clinic", "Motel", "Museum", "Nightlife", "Nursing Home", "Park", "Parking", "Pet Store",
		"Pharmacy", "Plumbing", "Police Station", "Post Office", "Religious Place", "Restaurant", "School", "Shopping Mall", "Sports Center", "Storage", "Taxi Stand",
		"Tourist Attraction", "Train Station", "Veterinary Care", "Zoo"}
	// locationFilters names the categories that a search of a data provider's
	// index can filter on; Grab supports no filter.
	locationFilters = map[string][]string{"Esri": slices.Concat(locationPlaceTypes, locationInterests), "Here": locationPlaceTypes}

	// locationTranslated are the texts of a Place that differ by language;
	// with locationCodes they are the texts that a search reads.
	locationTranslated = []string{"Label", "Street", "Neighborhood", "Municipality", "SubMunicipality", "SubRegion", "Region"}
	locationCodes      = []string{"AddressNumber", "UnitType", "UnitNumber", "PostalCode", "Country"}

	// locationProviderMembers lists the members of a Place that only the
	// indexes of some data providers return, as the reference documents them.
	locationProviderMembers = map[string][]string{"TimeZone": {"Here", "Grab"}, "UnitType": {"Esri"}, "UnitNumber": {"Esri", "Grab"},
		"SubMunicipality": {"Esri"}, "Categories": {"Esri", "Here"}}

	locationCountry  = regexp.MustCompile(`^[A-Z]{3}$`)
	locationLanguage = regexp.MustCompile(`^[A-Za-z]{2,8}(-[A-Za-z0-9]{1,8})*$`)
	locationPlaceKey = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// --- The operator's places ---

// LocationPlaces is the whole set of places of the team.
type LocationPlaces struct {
	Places []LocationPlace `json:"places"`
}

// LocationPlace is one place: a Place of the official model, and its texts in
// other languages by BCP 47 tag, such as {"el": {"Label": "Αθήνα"}}.
type LocationPlace struct {
	Place     json.RawMessage              `json:"place"`
	Languages map[string]map[string]string `json:"languages"`
}

// LocationPlaceSet reports how many places every place index answers with now.
type LocationPlaceSet struct {
	Places int    `json:"places"`
	Source string `json:"source"`
}

// locPlace is a stored place; the keys of Languages are in lower case.
type locPlace struct {
	id        string
	Place     map[string]any
	Languages map[string]map[string]string
}

// LocationSetPlaces replaces every place with set. It is not an AWS API; the
// server exposes it to the simulator operator only. A refusal changes nothing.
func (e *Engine) LocationSetPlaces(ctx context.Context, set LocationPlaces) (done LocationPlaceSet, err error) {
	if set.Places == nil || len(set.Places) > locationPlaceCount {
		return done, controlRefusal(http.StatusBadRequest, "places must be a list of at most %d places; an empty list removes every place.", locationPlaceCount)
	}
	model, err := loadModel(location.Model)
	if err != nil {
		return done, err
	}
	ids, documents := []string{}, []string{}
	for i, declared := range set.Places {
		at := fmt.Sprintf("places[%d]", i)
		place, err := locationPlaceOf(model, declared, at)
		if err != nil {
			return done, operatorRefusal(err)
		}
		document, err := json.Marshal(place)
		if err != nil {
			return done, err
		}
		// The PlaceId of a place changes when the data about it changes.
		sum := sha256.Sum256(document)
		id := hex.EncodeToString(sum[:16])
		if slices.Contains(ids, id) {
			return done, controlRefusal(http.StatusBadRequest, "%s repeats another place.", at)
		}
		ids, documents = append(ids, id), append(documents, string(document))
	}
	done = LocationPlaceSet{Places: len(ids), Source: locationPlaceSource}
	return done, (&request{e: e, ctx: ctx}).commit(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM aws_location_places"); err != nil {
			return err
		}
		for i, id := range ids {
			if _, err := tx.Exec("INSERT INTO aws_location_places(seq, id, document) VALUES(?,?,?)", i+1, id, documents[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func locationPlaceOf(model *Model, declared LocationPlace, at string) (p locPlace, err error) {
	if p.Place, err = rekDecode(model, "Place", declared.Place, at+".place"); err != nil {
		return p, err
	}
	if dataText(p.Place["Label"]) == "" {
		return p, invalid("%s.place needs a Label.", at)
	}
	if _, err := locationPoint(lookupPath(p.Place, "Geometry.Point"), at+".place.Geometry.Point"); err != nil {
		return p, err
	}
	if country, sent := p.Place["Country"]; sent && !locationCountry.MatchString(dataText(country)) {
		return p, invalid("%s.place.Country must be an ISO 3166 code of three upper-case letters.", at)
	}
	categories, _ := p.Place["Categories"].([]any)
	for _, category := range categories {
		if !slices.Contains(locationFilters["Esri"], dataText(category)) {
			return p, invalid("%s.place.Categories holds %q, which is no Amazon Location category; use SupplementalCategories.", at, category)
		}
	}
	supplements, _ := p.Place["SupplementalCategories"].([]any)
	if len(supplements) == locationPlaceSupplements {
		return p, invalid("%s.place takes at most %d SupplementalCategories; the simulator adds %s.", at, locationPlaceSupplements-1, locationPlaceSource)
	}
	p.Place["SupplementalCategories"] = append(supplements, locationPlaceSource)
	if len(declared.Languages) > locationPlaceLanguages {
		return p, invalid("%s takes at most %d languages.", at, locationPlaceLanguages)
	}
	p.Languages = map[string]map[string]string{}
	for tag, texts := range declared.Languages {
		key := strings.ToLower(tag)
		if _, twice := p.Languages[key]; twice || !locationLanguage.MatchString(tag) || len(texts) == 0 {
			return p, invalid("%s.languages needs distinct BCP 47 language tags with at least one text each.", at)
		}
		for member, text := range texts {
			if !slices.Contains(locationTranslated, member) || text == "" {
				return p, invalid("%s.languages.%s takes the texts %s, none of them empty.", at, tag, strings.Join(locationTranslated, ", "))
			}
		}
		p.Languages[key] = texts
	}
	return p, nil
}

// view is the place as an index of the data provider returns it: in the
// language, where the operator supplied it, and without the members that AWS
// does not return for that provider. Without the language a more general one
// serves (en for en-GB), then the texts of the place itself.
func (p locPlace) view(provider, language string) map[string]any {
	view := maps.Clone(p.Place)
	for tag := strings.ToLower(language); tag != ""; tag = tag[:max(strings.LastIndexByte(tag, '-'), 0)] {
		if texts := p.Languages[tag]; texts != nil {
			for member, text := range texts {
				view[member] = text
			}
			break
		}
	}
	for member, providers := range locationProviderMembers {
		if !slices.Contains(providers, provider) {
			delete(view, member)
		}
	}
	return view
}

func (p locPlace) point() locPoint {
	point, _ := locationPoint(lookupPath(p.Place, "Geometry.Point"), "")
	return point
}

// words are the words of the place in every language. A search for suggestions
// takes partial words and leaves the categories out: "mun" would find every
// place of the MunicipalityType before Munich.
func (p locPlace) words(partial bool) []string {
	texts := []string{}
	for _, member := range slices.Concat(locationTranslated, locationCodes) {
		texts = append(texts, dataText(p.Place[member]))
	}
	if categories, _ := p.Place["Categories"].([]any); !partial {
		for _, category := range categories {
			texts = append(texts, dataText(category))
		}
	}
	for _, language := range p.Languages {
		texts = slices.AppendSeq(texts, maps.Values(language))
	}
	return locationWords(strings.Join(texts, "\n"))
}

// --- The matching rule of the simulator ---

// locationWords splits text into distinct runs of letters and digits in lower case.
func locationWords(text string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.In(r, unicode.L, unicode.M, unicode.N)
	})
	slices.Sort(words)
	return slices.Compact(words)
}

// locationRelevance is the share of the searched words that the place has. A
// word is had when it is a word of the place, when a word of the place begins
// with it and the search takes partial words, or, for Chinese and Japanese,
// which put no space between words, when a word of the place contains it.
func locationRelevance(searched, words []string, partial bool) float64 {
	found := 0
	for _, word := range searched {
		unspaced := strings.ContainsFunc(word, func(r rune) bool { return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana) })
		if slices.ContainsFunc(words, func(w string) bool {
			return w == word || partial && strings.HasPrefix(w, word) || unspaced && strings.Contains(w, word)
		}) {
			found++
		}
	}
	return float64(found) / float64(max(len(searched), 1))
}

// --- Operations ---

// locationPlaceRequest checks what the shapes of the place operations cannot express.
func locationPlaceRequest(input map[string]any) error {
	if _, sent := input["Key"]; sent {
		return invalid("The simulator has no API keys; sign the request instead of sending key.")
	}
	for _, member := range []string{"Position", "BiasPosition"} {
		if position, sent := input[member]; sent {
			if _, err := locationPoint(position, member); err != nil {
				return err
			}
		}
	}
	if box, sent := input["FilterBBox"].([]any); sent {
		if _, both := input["BiasPosition"]; both {
			return invalid("BiasPosition and FilterBBox are mutually exclusive.")
		}
		southwest, err := locationPoint(box[:2], "FilterBBox[0:2]")
		if err != nil {
			return err
		}
		northeast, err := locationPoint(box[2:], "FilterBBox[2:4]")
		if err != nil {
			return err
		}
		if southwest.lon > northeast.lon || southwest.lat > northeast.lat {
			return invalid("FilterBBox must hold its southwest corner and then its northeast corner.")
		}
	}
	if language, sent := input["Language"].(string); sent && !locationLanguage.MatchString(language) {
		return invalid("Language must be a BCP 47 language tag.")
	}
	return nil
}

// locIndex is the place index of a request.
type locIndex struct {
	provider string // Esri, Here or Grab
	storage  bool   // IntendedUse is Storage
}

// placeID identifies a place to GetPlace. It is valid in one Region, for the
// place indexes of one data provider.
func (q *request) placeID(index locIndex, id string) string {
	return strings.Join([]string{locationPlaceSource, q.region, index.provider, id}, ".")
}

// locationIndex authorizes the caller on the place index, then reads it and
// the places that query selects.
func (q *request) locationIndex(query string, args ...any) (index locIndex, places []locPlace, err error) {
	name := dataText(q.input["IndexName"])
	if err := q.authorize(q.locationARN("place-index", name)); err != nil {
		return index, nil, err
	}
	r, err := q.locationRow(q.e.store.db, "placeIndex", name)
	if err != nil {
		return index, nil, err
	}
	index = locIndex{provider: dataText(r.Document["DataSource"]), storage: lookupPath(r.Document, "DataSourceConfiguration.IntendedUse") == "Storage"}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT id, document FROM aws_location_places "+query, args...)
	if err != nil {
		return index, nil, err
	}
	defer rows.Close()
	documents := [][]byte{}
	for rows.Next() {
		var id string
		var document []byte
		if err := rows.Scan(&id, &document); err != nil {
			return index, nil, err
		}
		places, documents = append(places, locPlace{id: id}), append(documents, document)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return index, nil, err
	}
	for i, document := range documents { // the only connection is free again
		if err := json.Unmarshal(document, &places[i]); err != nil {
			return index, nil, err
		}
	}
	return index, places, nil
}

// locationErrorMembers are the members of an exception beside its message,
// under their names on the wire.
func locationErrorMembers(model *Model, code string, f *fault) map[string]any {
	enc := encoder{model: model, protocol: model.Metadata.Protocol}
	projected, _ := enc.project(code, f.fields, 0)
	members, _ := projected.(map[string]any)
	return members
}

type locHit struct {
	locPlace
	relevance, distance float64
}

// locationSearch returns the places that pass the request's filters and, for
// a search of text, have at least half of its words. The best come first: the
// most relevant, then the nearest to the position or bias position, then as
// the operator listed them. AWS returns limit places when the request sets no
// MaxResults. A search for suggestions takes partial words.
func (q *request) locationSearch(partial bool, limit int) (index locIndex, hits []locHit, err error) {
	index, places, err := q.locationIndex("ORDER BY seq")
	if err != nil {
		return index, nil, err
	}
	if partial && index.storage {
		return index, nil, invalid("Suggestions cannot be stored: this place index has the IntendedUse Storage.")
	}
	categories, _ := q.input["FilterCategories"].([]any)
	for _, category := range categories {
		if !slices.Contains(locationFilters[index.provider], dataText(category)) {
			return index, nil, invalid("A place index of %s cannot filter on the category %q.", index.provider, category)
		}
	}
	if len(places) == 0 {
		return index, nil, &fault{kind: "validation", code: "ValidationException", fields: map[string]any{"Reason": "Other", "FieldList": []any{}},
			message: "Nothing was searched: the simulator has no places of Esri, HERE or Grab, and its operator has supplied none."}
	}
	countries, _ := q.input["FilterCountries"].([]any)
	box, _ := q.input["FilterBBox"].([]any)
	text, worded := q.input["Text"].(string)
	words := locationWords(text)
	near, located := q.input["BiasPosition"]
	if !located {
		near, located = q.input["Position"]
	}
	from, _ := locationPoint(near, "")
	for _, place := range places {
		if err := q.ctx.Err(); err != nil {
			return index, nil, err
		}
		hit, at := locHit{locPlace: place}, place.point()
		own, _ := place.Place["Categories"].([]any)
		if countries != nil && !slices.Contains(countries, place.Place["Country"]) ||
			categories != nil && !slices.ContainsFunc(own, func(category any) bool { return slices.Contains(categories, category) }) ||
			box != nil && (at.lon < box[0].(float64) || at.lat < box[1].(float64) || at.lon > box[2].(float64) || at.lat > box[3].(float64)) {
			continue
		}
		if worded {
			if hit.relevance = locationRelevance(words, place.words(partial), partial); hit.relevance < 0.5 {
				continue
			}
		}
		if located {
			hit.distance = haversine(from, at)
		}
		hits = append(hits, hit)
	}
	slices.SortStableFunc(hits, func(a, b locHit) int {
		return cmp.Or(cmp.Compare(b.relevance, a.relevance), cmp.Compare(a.distance, b.distance))
	})
	if n, sent := q.input["MaxResults"].(int64); sent {
		limit = int(n)
	}
	return index, hits[:min(limit, len(hits))], nil
}

// locationFound answers a search with its results. The summary repeats the
// request; the output shape drops what AWS does not echo.
func (q *request) locationFound(results []any, box []any) (map[string]any, error) {
	summary := maps.Clone(q.input)
	summary["DataSource"] = locationPlaceSource
	if box != nil {
		summary["ResultBBox"] = box
	}
	return q.locationProject(map[string]any{"Summary": summary, "Results": results})
}

func locationSearchText(q *request) (map[string]any, error) {
	index, hits, err := q.locationSearch(false, 50)
	if err != nil {
		return nil, err
	}
	results, box := []any{}, []any(nil)
	for _, hit := range hits {
		result := map[string]any{"Place": hit.view(index.provider, dataText(q.input["Language"]))}
		if q.input["BiasPosition"] != nil {
			result["Distance"] = hit.distance
		}
		if index.provider != "Here" {
			result["Relevance"] = hit.relevance
		}
		if index.provider != "Esri" {
			result["PlaceId"] = q.placeID(index, hit.id)
		}
		results = append(results, result)
		at := hit.point()
		if box == nil {
			box = []any{at.lon, at.lat, at.lon, at.lat}
		}
		box = []any{min(box[0].(float64), at.lon), min(box[1].(float64), at.lat), max(box[2].(float64), at.lon), max(box[3].(float64), at.lat)}
	}
	return q.locationFound(results, box)
}

func locationSearchPosition(q *request) (map[string]any, error) {
	index, hits, err := q.locationSearch(false, 50)
	if err != nil {
		return nil, err
	}
	results := []any{}
	for _, hit := range hits {
		place := hit.view(index.provider, dataText(q.input["Language"]))
		delete(place, "UnitNumber") // "Is not returned for SearchPlaceIndexForPosition"
		result := map[string]any{"Place": place, "Distance": hit.distance}
		if index.provider != "Esri" {
			result["PlaceId"] = q.placeID(index, hit.id)
		}
		results = append(results, result)
	}
	return q.locationFound(results, nil)
}

func locationSearchSuggestions(q *request) (map[string]any, error) {
	index, hits, err := q.locationSearch(true, 5)
	if err != nil {
		return nil, err
	}
	results := []any{}
	for _, hit := range hits {
		place := hit.view(index.provider, dataText(q.input["Language"]))
		result := map[string]any{"Text": place["Label"], "PlaceId": q.placeID(index, hit.id), "SupplementalCategories": place["SupplementalCategories"]}
		if index.provider == "Here" { // only HERE returns the categories of a suggestion
			result["Categories"] = place["Categories"]
		}
		results = append(results, result)
	}
	return q.locationFound(results, nil)
}

func locationGetPlace(q *request) (map[string]any, error) {
	sent := dataText(q.input["PlaceId"])
	id := sent[strings.LastIndexByte(sent, '.')+1:]
	index, places, err := q.locationIndex("WHERE id=?", id)
	switch {
	case err != nil:
		return nil, err
	case index.provider == "Grab" && index.storage:
		return nil, invalid("GetPlace is unavailable for a place index of Grab with the IntendedUse Storage.")
	case sent != q.placeID(index, id) || !locationPlaceKey.MatchString(id):
		return nil, invalid("PlaceId is not from a search of this Region and data provider.")
	case len(places) == 0:
		return nil, locationNotFound("The place no longer exists, or the operator changed its data.")
	}
	return q.locationProject(map[string]any{"Place": places[0].view(index.provider, dataText(q.input["Language"]))})
}
