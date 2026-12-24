package dataflow

import (
	"bytes"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// The template Word_Count, as its published source describes it:
// https://github.com/GoogleCloudPlatform/DataflowTemplates/blob/main/v1/src/main/java/com/google/cloud/teleport/templates/WordCount.java

// byteOrderMark is dropped at the start of an object, as TextIO does.
var byteOrderMark = []byte("\ufeff")

// compressed holds the endings that TextIO takes for a compressed file.
var compressed = []string{".gz", ".bz2", ".zip", ".zst", ".zstd", ".lzo_deflate", ".lzo", ".deflate", ".zlib", ".snappy"}

// location is an object, or a pattern of objects, in a bucket.
type location struct{ bucket, object string }

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,220}[a-z0-9]$`)

func parseLocation(text string) (location, bool) {
	path, scheme := strings.CutPrefix(text, "gs://")
	bucket, object, _ := strings.Cut(path, "/")
	return location{bucket, object}, scheme && bucketName.MatchString(bucket) && !strings.ContainsAny(object, "\x00\r\n")
}

// pattern returns the text with which every match begins and the test of a
// name. The wildcards *, **, ? and [...] mean what Apache Beam reads in them.
// A pattern of wildcards matches no name that ends with a slash.
func (l location) pattern() (string, func(string) bool, error) {
	first := strings.IndexAny(l.object, "*?[")
	if first < 0 {
		return l.object, func(name string) bool { return name == l.object }, nil
	}
	expression := strings.NewReplacer("**/*", ".*", "**", ".*", "*", "[^/]*", "?", "[^/]",
		".", `\.`, "+", `\+`, "{", `\{`, "}", `\}`, "(", `\(`, ")", `\)`, "|", `\|`, "^", `\^`, "$", `\$`).Replace(l.object)
	test, err := regexp.Compile(`\A(?:` + expression + `)\z`)
	return l.object[:first], func(name string) bool { return !strings.HasSuffix(name, "/") && test.MatchString(name) }, err
}

// wordCount holds the counts of one run.
type wordCount struct {
	words                                map[string]int64
	leastOutput                          int // the bytes of the output if every count had one digit
	objects, bytes, lines, empty, tokens int64
}

// add counts the words of one object. It reports false as soon as the output
// must be larger than its limit, which also bounds the words in memory. A line ends with \n, \r or \r\n. A word is a run
// of ASCII letters and apostrophes, and its letter case counts.
func (c *wordCount) add(data []byte) bool {
	c.objects++
	c.bytes += int64(len(data))
	data = bytes.TrimPrefix(data, byteOrderMark)
	for len(data) > 0 {
		line, rest := data, []byte(nil)
		if end := bytes.IndexAny(data, "\r\n"); end >= 0 {
			line, rest = data[:end], data[end+1:]
			if data[end] == '\r' {
				rest = bytes.TrimPrefix(rest, []byte("\n"))
			}
		}
		data = rest
		c.lines++
		if !slices.ContainsFunc(line, func(b byte) bool { return b > ' ' }) {
			c.empty++
			continue
		}
		for word := range bytes.FieldsFuncSeq(line, func(r rune) bool { return r != '\'' && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') }) {
			c.tokens++
			n, known := c.words[string(word)]
			if !known {
				c.leastOutput += len(word) + len(": 1\n")
			}
			c.words[string(word)] = n + 1
			if c.leastOutput > maxOutput {
				return false
			}
		}
	}
	return true
}

// shards formats the counts in the order of the words. Beam promises no order
// and leaves the number of files to the runner; it writes at least one. The
// result is nil when the output is larger than its limit.
func (c *wordCount) shards() [][]byte {
	all, written := [][]byte{{}}, 0
	for _, word := range slices.Sorted(maps.Keys(c.words)) {
		last := &all[len(all)-1]
		if len(*last) >= shardBytes {
			all = append(all, nil)
			last = &all[len(all)-1]
		}
		before := len(*last)
		*last = fmt.Appendf(*last, "%s: %d\n", word, c.words[word])
		if written += len(*last) - before; written > maxOutput {
			return nil
		}
	}
	return all
}

// shardName is the name that TextIO gives to a file of its output.
func shardName(prefix string, index, count int) string {
	return fmt.Sprintf("%s-%05d-of-%05d", prefix, index, count)
}
