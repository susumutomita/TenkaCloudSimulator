package mediacdn

import (
	"container/list"
	"mime"
	"slices"
	"strings"
	"sync"
	"time"
)

// The local size of the cache. An entry that was not used for the longest time
// makes room for a new one, as Media CDN may evict content before its TTL.
const maxCacheBytes, maxCacheEntries = 32 << 20, 2000

// answer is what an origin answered.
type answer struct {
	Object
	status int
	origin string // the ID of the origin, or "" if none answered
}

// entry is a cached answer, with the host and path of the request that filled it.
type entry struct {
	answer
	service         int64
	key, host, path string
	filled, expires time.Time
}

// cache holds answers in the memory of the process, so a restart empties it.
type cache struct {
	mu      sync.Mutex
	used    *list.List // of *entry, the last used one first
	bytes   int
	epoch   int                   // counts what removes entries on request
	invalid map[int64][]time.Time // the invalidations of the last minute by service
}

// size is what an entry counts for in maxCacheBytes. The key and the path come
// from the client and can be longer than the body.
func (e *entry) size() int {
	return len(e.Data) + len(e.ContentType) + len(e.ETag) + len(e.key) + len(e.host) + len(e.path)
}

func newCache() *cache { return &cache{used: list.New(), invalid: map[int64][]time.Time{}} }

func (c *cache) find(keep func(*entry) bool) []*list.Element {
	out := []*list.Element{}
	for at := c.used.Front(); at != nil; at = at.Next() {
		if keep(at.Value.(*entry)) {
			out = append(out, at)
		}
	}
	return out
}

func (c *cache) remove(at *list.Element) {
	c.bytes -= at.Value.(*entry).size()
	c.used.Remove(at)
}

// get returns a fresh entry, and the epoch for the put that may follow.
func (c *cache) get(service int64, key string, now time.Time) (*entry, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, at := range c.find(func(e *entry) bool { return e.service == service && e.key == key }) {
		if e := at.Value.(*entry); now.Before(e.expires) {
			c.used.MoveToFront(at)
			return e, c.epoch
		}
		c.remove(at)
	}
	return nil, c.epoch
}

// put stores an answer that was read after get returned epoch. An invalidation
// in between may have meant that answer, so then nothing is stored.
func (c *cache) put(e *entry, epoch int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch != c.epoch || e.size() > maxCacheBytes {
		return
	}
	for _, at := range c.find(func(old *entry) bool { return old.service == e.service && old.key == e.key }) {
		c.remove(at)
	}
	c.used.PushFront(e)
	c.bytes += e.size()
	for c.bytes > maxCacheBytes || c.used.Len() > maxCacheEntries {
		c.remove(c.used.Back())
	}
}

// drop removes what a deleted service had.
func (c *cache) drop(service int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.epoch++
	delete(c.invalid, service)
	for _, at := range c.find(func(e *entry) bool { return e.service == service }) {
		c.remove(at)
	}
}

// invalidate removes the entries of a service that match host, path and, if
// there are any, one of the tags. It returns false beyond the documented rate.
func (c *cache) invalidate(service int64, host, path string, tags []string, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	recent := slices.DeleteFunc(c.invalid[service], func(at time.Time) bool { return now.Sub(at) >= time.Minute })
	if len(recent) >= maxInvalidations {
		return false
	}
	c.invalid[service] = append(recent, now)
	c.epoch++
	for _, at := range c.find(func(e *entry) bool {
		prefix, wild := strings.CutSuffix(path, "*")
		return e.service == service && (host == "" || hostMatches(host, e.host)) &&
			(path == "" || path == e.path || wild && strings.HasPrefix(e.path, prefix)) &&
			(len(tags) == 0 || slices.ContainsFunc(tags, e.tagged))
	}) {
		c.remove(at)
	}
	return true
}

// tagged reports whether the entry has a built-in cache tag.
func (e *entry) tagged(tag string) bool {
	name, value, _ := strings.Cut(tag, "=")
	switch name {
	case "status":
		return value == statusText(e.status)
	case "origin":
		return value == e.origin
	}
	kind, _, _ := mime.ParseMediaType(e.ContentType)
	return strings.EqualFold(value, kind)
}
