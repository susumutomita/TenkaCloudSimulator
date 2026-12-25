package textsearch

import (
	"slices"
	"strings"
	"testing"
)

// slow finds the places with strings.Index.
func slow(text, part string, overlap bool) (places []int) {
	step := len(part)
	if overlap {
		step = 1
	}
	for from := 0; from <= len(text); {
		at := strings.Index(text[from:], part)
		if at < 0 {
			break
		}
		places, from = append(places, from+at), from+at+step
	}
	return places
}

func all(text, part string, overlap bool) (places []int) {
	Each(text, part, overlap, func(at int) bool { places = append(places, at); return true })
	return places
}

// The short texts of two letters have all kinds of repetitions.
func TestEach(t *testing.T) {
	texts := []string{""}
	for i := 0; len(texts[i]) < 10; i++ {
		texts = append(texts, texts[i]+"a", texts[i]+"b")
	}
	for _, part := range texts {
		if part == "" || len(part) > 6 {
			continue
		}
		for _, text := range texts {
			for _, overlap := range []bool{false, true} {
				if got, want := all(text, part, overlap), slow(text, part, overlap); !slices.Equal(got, want) {
					t.Fatalf("%q in %q (overlap %t): %v, want %v", part, text, overlap, got, want)
				}
			}
		}
	}
	calls := 0
	if Each("aaa", "a", false, func(int) bool { calls++; return calls < 2 }); calls != 2 || all("a", "", true) != nil {
		t.Fatal("the search did not end where it should:", calls)
	}
}

// strings.Index compares the whole part at one byte in sixteen of this text.
func TestLongParts(t *testing.T) {
	word := "ab" + strings.Repeat("c", 14)
	text, part := strings.Repeat(word, 1<<16), strings.Repeat(word, 1<<15)
	if got := all(text, part+"z", true); got != nil {
		t.Fatal(got)
	}
	if got := all(text, part, false); !slices.Equal(got, []int{0, len(part)}) {
		t.Fatal(got)
	}
	if got := all(text, part, true); len(got) != 1<<15+1 {
		t.Fatal(len(got))
	}
}
