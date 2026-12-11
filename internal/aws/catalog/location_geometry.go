package catalog

import (
	"fmt"
	"math"
)

// Geofence geometry of Amazon Location Service. Positions are WGS 84
// [longitude, latitude] pairs. Polygon containment is evaluated in the plane
// of longitude and latitude degrees, a point on a ring counts as on that
// ring's side of the boundary that keeps it inside the geofence, and circle
// containment uses the haversine great-circle distance on a sphere of the
// mean Earth radius. These are the simulator's evaluation rules; the
// official documentation does not state AWS's own.

const (
	locationEarthRadius      = 6371008.8 // mean Earth radius in meters
	locationMaxVertices      = 1000      // GeofenceGeometry Polygon and MultiPolygon documentation
	locationMaxCircleRadius  = 100000    // Circle Radius documentation, in meters
	locationMaxEdgeCrossings = 5         // MultiPolygon documentation: edges of other Polygons one edge may intersect
	locationMaxCrossingEdges = 100000    // MultiPolygon documentation: total intersecting edges
)

type locPoint struct{ lon, lat float64 }

type locRing []locPoint

// locPolygon holds the exterior ring first and then its interior rings.
type locPolygon []locRing

// locShape is a parsed geofence or filter geometry: a circle, or one or more
// polygons (a Polygon is a MultiPolygon of one).
type locShape struct {
	circle   *locCircle
	polygons []locPolygon
}

type locCircle struct {
	center locPoint
	radius float64
}

func locationNumber(value any) (float64, bool) {
	n, ok := value.(float64)
	return n, ok && !math.IsNaN(n) && !math.IsInf(n, 0)
}

// locationPoint parses one [longitude, latitude] position and refuses
// coordinates outside the WGS 84 ranges.
func locationPoint(value any, at string) (locPoint, error) {
	pair, _ := value.([]any)
	if len(pair) != 2 {
		return locPoint{}, invalid("%s must be a [longitude, latitude] pair.", at)
	}
	lon, okLon := locationNumber(pair[0])
	lat, okLat := locationNumber(pair[1])
	if !okLon || !okLat || lon < -180 || lon > 180 || lat < -90 || lat > 90 {
		return locPoint{}, invalid("%s must hold a longitude between -180 and 180 and a latitude between -90 and 90.", at)
	}
	return locPoint{lon, lat}, nil
}

func locationRing(value any, at string) (locRing, error) {
	items, _ := value.([]any)
	if len(items) < 4 {
		return nil, invalid("%s must be a linear ring of 4 or more vertices.", at)
	}
	ring := make(locRing, len(items))
	for i, item := range items {
		p, err := locationPoint(item, fmt.Sprintf("%s[%d]", at, i))
		if err != nil {
			return nil, err
		}
		ring[i] = p
	}
	if ring[0] != ring[len(ring)-1] {
		return nil, invalid("%s must end with its first vertex to close the ring.", at)
	}
	for i := 1; i < len(ring); i++ {
		if ring[i] == ring[i-1] {
			return nil, invalid("%s repeats vertex %d; no ring is permitted to intersect itself.", at, i)
		}
	}
	return ring, nil
}

// signedArea is twice the signed planar area of a closed ring: positive for
// a counter-clockwise ring.
func (r locRing) signedArea() float64 {
	sum := 0.0
	for i := 0; i+1 < len(r); i++ {
		sum += r[i].lon*r[i+1].lat - r[i+1].lon*r[i].lat
	}
	return sum
}

func locationPolygon(value any, at string, check bool) (locPolygon, error) {
	items, _ := value.([]any)
	if len(items) == 0 {
		return nil, invalid("%s must hold an exterior ring.", at)
	}
	polygon := make(locPolygon, len(items))
	for i, item := range items {
		ring, err := locationRing(item, fmt.Sprintf("%s[%d]", at, i))
		if err != nil {
			return nil, err
		}
		area := ring.signedArea()
		switch {
		case !check:
		case i == 0 && area <= 0:
			return nil, invalid("%s: the vertices of the exterior ring must be listed in counter-clockwise sequence.", at)
		case i > 0 && area >= 0:
			return nil, invalid("%s: the vertices of interior ring %d must be listed in clockwise sequence.", at, i)
		}
		polygon[i] = ring
	}
	if !check {
		return polygon, nil
	}
	if err := polygon.checkRings(at); err != nil {
		return nil, err
	}
	return polygon, nil
}

func (p locPolygon) vertices() int {
	n := 0
	for _, ring := range p {
		n += len(ring)
	}
	return n
}

type locEdge struct{ a, b locPoint }

func (p locPolygon) edges() []locEdge {
	var edges []locEdge
	for _, ring := range p {
		for i := 0; i+1 < len(ring); i++ {
			edges = append(edges, locEdge{ring[i], ring[i+1]})
		}
	}
	return edges
}

// checkRings enforces the documented topology: no ring intersects itself,
// rings do not touch or cross each other, every interior ring lies inside the
// exterior ring, and no interior ring contains another one.
func (p locPolygon) checkRings(at string) error {
	type ringEdge struct {
		ring, index, size int
		edge              locEdge
	}
	var all []ringEdge
	for r, ring := range p {
		for i := 0; i+1 < len(ring); i++ {
			all = append(all, ringEdge{r, i, len(ring) - 1, locEdge{ring[i], ring[i+1]}})
		}
	}
	for i := range all {
		for j := i + 1; j < len(all); j++ {
			x, y := all[i], all[j]
			adjacent := x.ring == y.ring && (y.index == x.index+1 || x.index == 0 && y.index == x.size-1)
			if adjacent {
				// Consecutive edges share one vertex; they must not fold back on each other.
				shared, other1, other2 := x.edge.b, x.edge.a, y.edge.b
				if x.index == 0 && y.index == x.size-1 {
					shared, other1, other2 = x.edge.a, x.edge.b, y.edge.a
				}
				if orientation(other1, shared, other2) == 0 && (other1.lon-shared.lon)*(other2.lon-shared.lon)+(other1.lat-shared.lat)*(other2.lat-shared.lat) > 0 {
					return invalid("%s: no ring is permitted to intersect itself.", at)
				}
				continue
			}
			if segmentsIntersect(x.edge, y.edge) {
				if x.ring == y.ring {
					return invalid("%s: no ring is permitted to intersect itself.", at)
				}
				return invalid("%s: rings must not touch or cross each other.", at)
			}
		}
	}
	for i := 1; i < len(p); i++ {
		if !p[0].contains(p[i][0]) {
			return invalid("%s: all interior rings must be fully contained within the exterior ring.", at)
		}
		for j := 1; j < len(p); j++ {
			if i != j && p[j].contains(p[i][0]) {
				return invalid("%s: interior rings must not contain other interior rings.", at)
			}
		}
	}
	return nil
}

func orientation(a, b, c locPoint) int {
	v := (b.lon-a.lon)*(c.lat-a.lat) - (b.lat-a.lat)*(c.lon-a.lon)
	switch {
	case v > 0:
		return 1
	case v < 0:
		return -1
	}
	return 0
}

func onSegment(a, b, p locPoint) bool {
	return math.Min(a.lon, b.lon) <= p.lon && p.lon <= math.Max(a.lon, b.lon) && math.Min(a.lat, b.lat) <= p.lat && p.lat <= math.Max(a.lat, b.lat)
}

// segmentsIntersect reports whether two closed segments share any point.
func segmentsIntersect(s, t locEdge) bool {
	o1, o2 := orientation(s.a, s.b, t.a), orientation(s.a, s.b, t.b)
	o3, o4 := orientation(t.a, t.b, s.a), orientation(t.a, t.b, s.b)
	if o1 != o2 && o3 != o4 {
		return true
	}
	return o1 == 0 && onSegment(s.a, s.b, t.a) || o2 == 0 && onSegment(s.a, s.b, t.b) ||
		o3 == 0 && onSegment(t.a, t.b, s.a) || o4 == 0 && onSegment(t.a, t.b, s.b)
}

// contains reports whether a point lies strictly inside a ring (even-odd rule).
func (r locRing) contains(p locPoint) bool {
	inside := false
	for i := 0; i+1 < len(r); i++ {
		a, b := r[i], r[i+1]
		if (a.lat > p.lat) != (b.lat > p.lat) && p.lon < (b.lon-a.lon)*(p.lat-a.lat)/(b.lat-a.lat)+a.lon {
			inside = !inside
		}
	}
	return inside
}

func (r locRing) onBoundary(p locPoint) bool {
	for i := 0; i+1 < len(r); i++ {
		if orientation(r[i], r[i+1], p) == 0 && onSegment(r[i], r[i+1], p) {
			return true
		}
	}
	return false
}

// covers reports whether a polygon holds a point; its boundary belongs to it.
func (p locPolygon) covers(point locPoint) bool {
	if !p[0].contains(point) && !p[0].onBoundary(point) {
		return false
	}
	for _, hole := range p[1:] {
		if hole.contains(point) {
			return false
		}
	}
	return true
}

// crossings counts, for a MultiPolygon, how many edges of other component
// Polygons each edge intersects. Shared collinear edges are not counted.
func crossings(polygons []locPolygon) (perEdge, total int) {
	edges := make([][]locEdge, len(polygons))
	for i, p := range polygons {
		edges[i] = p.edges()
	}
	crossing := map[[2]int]bool{}
	for i := range edges {
		for a, x := range edges[i] {
			count := 0
			for j := range edges {
				if i == j {
					continue
				}
				for _, y := range edges[j] {
					if orientation(x.a, x.b, y.a) == 0 && orientation(x.a, x.b, y.b) == 0 {
						continue
					}
					if segmentsIntersect(x, y) {
						count++
					}
				}
			}
			perEdge = max(perEdge, count)
			if count > 0 {
				crossing[[2]int{i, a}] = true
			}
		}
	}
	return perEdge, len(crossing)
}

// locationGeometry parses and validates a GeofenceGeometry: exactly one of
// Polygon, Circle and MultiPolygon. Geobuf is refused because the simulator
// does not decode it.
func locationGeometry(value any, at string) (locShape, error) {
	return locationShapeOf(value, at, true)
}

// locationShapeOf parses a geometry; check false skips the topology rules
// for a geometry that was validated when it was stored.
func locationShapeOf(value any, at string, check bool) (locShape, error) {
	geometry, _ := value.(map[string]any)
	present := 0
	for _, member := range []string{"Polygon", "Circle", "Geobuf", "MultiPolygon"} {
		if _, ok := geometry[member]; ok {
			present++
		}
	}
	if present != 1 {
		return locShape{}, invalid("%s must specify exactly one of Polygon, Circle, Geobuf and MultiPolygon.", at)
	}
	if _, ok := geometry["Geobuf"]; ok {
		return locShape{}, invalid("%s.Geobuf: this simulator does not decode Geobuf geometries; send Polygon or MultiPolygon.", at)
	}
	if circle, ok := geometry["Circle"].(map[string]any); ok {
		center, err := locationPoint(circle["Center"], at+".Circle.Center")
		if err != nil {
			return locShape{}, err
		}
		radius, ok := locationNumber(circle["Radius"])
		if !ok || radius <= 0 || radius > locationMaxCircleRadius {
			return locShape{}, invalid("%s.Circle.Radius must be greater than zero and no larger than 100,000 meters.", at)
		}
		return locShape{circle: &locCircle{center, radius}}, nil
	}
	if polygon, ok := geometry["Polygon"]; ok {
		parsed, err := locationPolygon(polygon, at+".Polygon", check)
		if err != nil {
			return locShape{}, err
		}
		if parsed.vertices() > locationMaxVertices {
			return locShape{}, invalid("%s.Polygon must consist of no more than 1,000 vertices.", at)
		}
		return locShape{polygons: []locPolygon{parsed}}, nil
	}
	items, _ := geometry["MultiPolygon"].([]any)
	shape := locShape{}
	vertices := 0
	for i, item := range items {
		parsed, err := locationPolygon(item, fmt.Sprintf("%s.MultiPolygon[%d]", at, i), check)
		if err != nil {
			return locShape{}, err
		}
		vertices += parsed.vertices()
		shape.polygons = append(shape.polygons, parsed)
	}
	if vertices > locationMaxVertices {
		return locShape{}, invalid("%s.MultiPolygon must consist of no more than 1,000 vertices.", at)
	}
	if !check {
		return shape, nil
	}
	perEdge, total := crossings(shape.polygons)
	if perEdge > locationMaxEdgeCrossings {
		return locShape{}, invalid("%s.MultiPolygon: each edge of a component Polygon must intersect no more than 5 edges from other Polygons.", at)
	}
	if total > locationMaxCrossingEdges {
		return locShape{}, invalid("%s.MultiPolygon: the total number of intersecting edges must be no more than 100,000.", at)
	}
	return shape, nil
}

// covers reports whether a geofence geometry holds a position.
func (s locShape) covers(p locPoint) bool {
	if s.circle != nil {
		return haversine(s.circle.center, p) <= s.circle.radius
	}
	for _, polygon := range s.polygons {
		if polygon.covers(p) {
			return true
		}
	}
	return false
}

// haversine is the great-circle distance in meters.
func haversine(a, b locPoint) float64 {
	rad := math.Pi / 180
	dLat, dLon := (b.lat-a.lat)*rad, (b.lon-a.lon)*rad
	h := math.Sin(dLat/2)*math.Sin(dLat/2) + math.Cos(a.lat*rad)*math.Cos(b.lat*rad)*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * locationEarthRadius * math.Asin(math.Min(1, math.Sqrt(h)))
}
