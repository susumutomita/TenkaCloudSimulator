// Package textsearch finds a text in another one for expression and query
// languages, whose users choose both.
package textsearch

// Each calls found for each place, in bytes, where part occurs in text, until
// found returns false. With overlap a place can begin inside of the one before.
// An empty part has no place.
//
// strings.Index compares a long part anew at every place that looks alike, for
// minutes when the texts are chosen for it. This search (Knuth, Morris and
// Pratt) reads each byte once, so its price is known before it starts. The
// caller pays first: len(text)+len(part) steps, and 4*len(part) bytes of memory.
func Each(text, part string, overlap bool, found func(at int) bool) {
	if part == "" || len(part) > len(text) {
		return
	}
	// again[i] is how much of part still fits after a mismatch behind part[i].
	again := make([]int32, len(part))
	for i, k := 1, 0; i < len(part); i++ {
		for k > 0 && part[i] != part[k] {
			k = int(again[k-1])
		}
		if part[i] == part[k] {
			k++
		}
		again[i] = int32(k)
	}
	for i, k := 0, 0; i < len(text); i++ {
		for k > 0 && text[i] != part[k] {
			k = int(again[k-1])
		}
		if text[i] == part[k] {
			k++
		}
		if k < len(part) {
			continue
		}
		if !found(i + 1 - k) {
			return
		}
		if k = 0; overlap {
			k = int(again[len(part)-1])
		}
	}
}
