package arm

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"strings"
	"time"
)

// Stored is one resource of the catalog for a data plane. The key is its
// lower-case ID, which a table of the data plane can refer to.
type Stored struct {
	Key      string
	Type     string // lower-case full type
	Document map[string]any
}

// Read returns the resource with the key, or sql.ErrNoRows.
func Read(tx *sql.Tx, key string) (Stored, error) {
	r, err := find(tx, key)
	return Stored{r.Key, r.Type, r.Document}, err
}

// Tree returns everything below a resource, in the order of creation.
func Tree(tx *sql.Tx, key string) ([]Stored, error) {
	// "0" follows "/", so the range holds exactly the keys below the resource.
	list, err := rows(tx, "key>? AND key<? ORDER BY seq", key+"/", key+"0")
	below := make([]Stored, 0, len(list))
	for _, r := range list {
		below = append(below, Stored{r.Key, r.Type, r.Document})
	}
	return below, err
}

// Stamp is equal for two reads only if nothing at or below the resource was
// created, changed or deleted between them: a creation takes a new sequence
// number, a change a new generation, and a deletion lowers the count.
func Stamp(tx *sql.Tx, key string) (stamp [3]int64, err error) {
	err = tx.QueryRow("SELECT count(*), coalesce(sum(generation),0), coalesce(max(seq),0) FROM azure_arm_resources WHERE key=? OR key>? AND key<?", key, key+"/", key+"0").
		Scan(&stamp[0], &stamp[1], &stamp[2])
	return stamp, err
}

// storageAccount reports whether a lower-case ID names the storage account of
// the simulator.
func (e *Engine) storageAccount(key string) bool {
	rest, ours := strings.CutPrefix(key, strings.ToLower("/subscriptions/"+e.cfg.Subscription+"/resourceGroups/"))
	group, account, found := strings.Cut(rest, "/providers/microsoft.storage/storageaccounts/")
	return ours && found && group != "" && !strings.Contains(group, "/") && account != "" && account == e.cfg.StorageAccount
}

// Observe sets the live members of a type, such as the number of messages of
// a queue. The function gets every document of the type that is returned to a
// client. It is called outside a transaction and may start its own. Nothing
// that it adds is stored.
func (e *Engine) Observe(resourceType string, add func(ctx context.Context, key string, document map[string]any) error) {
	e.types[strings.ToLower(resourceType)].live = add
}

func (q *request) observed(document map[string]any) (map[string]any, error) {
	if q.rt().live == nil {
		return document, nil
	}
	id, _ := document["id"].(string)
	return document, q.rt().live(q.r.Context(), strings.ToLower(id), document)
}

// Duration reads an ISO 8601 duration as .NET does: a year has 365 days and a
// month 30. Everything above 292 years, such as the TimeSpan.MaxValue that
// Azure uses for "never", is the longest time.Duration.
func Duration(text string) (time.Duration, bool) {
	if len(text) > 64 || !durationPattern.MatchString(text) || strings.HasPrefix(text, "-") || strings.HasSuffix(text, "T") {
		return 0, false
	}
	units := map[string]float64{"Y": 365 * 86400, "M": 30 * 86400, "W": 7 * 86400, "D": 86400, "TH": 3600, "TM": 60, "TS": 1}
	seconds, digits, clock := 0.0, "", ""
	for _, c := range text[1:] {
		switch {
		case c == 'T':
			clock = "T"
		case c == '.' || c >= '0' && c <= '9':
			digits += string(c)
		default:
			n, err := strconv.ParseFloat(digits, 64)
			if err != nil {
				return 0, false
			}
			seconds, digits = seconds+n*units[clock+string(c)], ""
		}
	}
	if seconds >= float64(math.MaxInt64)/1e9 {
		return math.MaxInt64, true
	}
	return time.Duration(seconds * 1e9), len(text) > 1
}
