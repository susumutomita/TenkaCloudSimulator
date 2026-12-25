package files

import (
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const (
	pageSize     = 5000   // is the limit of Azure
	defaultQuota = 5120   // GiB
	maxQuota     = 102400 // GiB
	defaultTier  = "TransactionOptimized"
)

var tiers = []string{defaultTier, "Hot", "Cool"}

// settings reads the quota and the tier of a share. What the request leaves out
// stays.
func (c *call) settings(s *share) (err error) {
	if text := c.Header.Get("x-ms-share-quota"); text != "" {
		if s.quota, err = number("InvalidHeaderValue", "x-ms-share-quota", text, 1, maxQuota); err != nil {
			return err
		}
	}
	if text := c.Header.Get("x-ms-access-tier"); text != "" {
		i := slices.IndexFunc(tiers, func(tier string) bool { return strings.EqualFold(tier, text) })
		if i < 0 {
			return because("InvalidHeaderValue", "x-ms-access-tier must be TransactionOptimized, Hot or Cool.")
		}
		s.tier, s.tiered = tiers[i], c.now
	}
	return nil
}

func (s *share) answer(status int) *response {
	return answer(status).with("ETag", tag(s.tick)).with("Last-Modified", http1(s.modified))
}

func (c *call) createShare() (*response, error) {
	if text := c.Header.Get("x-ms-enabled-protocols"); text != "" && !strings.EqualFold(text, "SMB") {
		return nil, because("NotImplemented", "The simulator has no NFS shares. A share can be called only through this API.")
	}
	s := &share{name: c.share, quota: defaultQuota, tier: defaultTier, modified: c.now}
	metadata, err := c.metadata()
	if err == nil {
		s.metadata, err = metadata, c.settings(s)
	}
	if err != nil {
		return nil, err
	}
	var known, all int
	if err := c.tx.QueryRow("SELECT count(*) FILTER(WHERE name=?),count(*) FROM azure_files_shares", s.name).Scan(&known, &all); err != nil {
		return nil, err
	}
	if known > 0 {
		return nil, refuse("ShareAlreadyExists")
	}
	if all >= maxShares {
		return nil, because("QuotaExceeded", "The simulator stores at most %d shares.", maxShares)
	}
	if s.tick, err = c.next(); err != nil {
		return nil, err
	}
	result, err := c.tx.Exec("INSERT INTO azure_files_shares(name,tick,modified,quota,tier,tiered,metadata) VALUES(?,?,?,?,?,?,?)", s.name, s.tick, s.modified, s.quota, s.tier, s.tiered, pack(s.metadata))
	if err != nil {
		return nil, err
	}
	if s.id, err = result.LastInsertId(); err != nil {
		return nil, err
	}
	root := &entry{directory: true, facts: facts{c.now, c.now, c.now, directoryBit}}
	return s.answer(http.StatusCreated), c.save(s, root)
}

func (c *call) getShare() (*response, error) {
	s, err := c.findShare()
	if err != nil {
		return nil, err
	}
	out := s.answer(http.StatusOK).with("x-ms-share-quota", strconv.FormatInt(s.quota, 10)).with("x-ms-access-tier", s.tier).with("x-ms-enabled-protocols", "SMB").
		with("x-ms-lease-status", "unlocked").with("x-ms-lease-state", "available")
	if s.tiered != 0 {
		out.with("x-ms-access-tier-change-time", http1(s.tiered))
	}
	for name, value := range s.metadata {
		out.with("x-ms-meta-"+name, value)
	}
	return out, nil
}

func (c *call) setShare() (*response, error) {
	s, err := c.findShare()
	if err != nil {
		return nil, err
	}
	if err := c.settings(s); err != nil {
		return nil, err
	}
	if err := c.saveShare(s); err != nil {
		return nil, err
	}
	return s.answer(http.StatusOK), nil
}

func (c *call) setShareMetadata() (*response, error) {
	s, err := c.findShare()
	if err != nil {
		return nil, err
	}
	if s.metadata, err = c.metadata(); err != nil {
		return nil, err
	}
	if err := c.saveShare(s); err != nil {
		return nil, err
	}
	return s.answer(http.StatusOK), nil
}

func (c *call) deleteShare() (*response, error) {
	s, err := c.findShare()
	if err != nil {
		return nil, err
	}
	_, err = c.tx.Exec("DELETE FROM azure_files_shares WHERE id=?", s.id)
	return answer(http.StatusAccepted), err
}

func (c *call) statistics() (*response, error) {
	s, err := c.findShare()
	if err != nil {
		return nil, err
	}
	stats := struct {
		XMLName         xml.Name `xml:"ShareStats"`
		ShareUsageBytes int64
	}{}
	if err := c.tx.QueryRow("SELECT coalesce(sum(size),0) FROM azure_files_entries WHERE share=?", s.id).Scan(&stats.ShareUsageBytes); err != nil {
		return nil, err
	}
	out, err := document(stats)
	return out.with("ETag", tag(s.tick)).with("Last-Modified", http1(s.modified)), err
}

// page reads the parameters of a list. after is the last item that the caller
// has, and datasets are what include asks for.
func (c *call) page(known ...string) (limit int, after string, datasets []string, err error) {
	limit = pageSize
	if text, sent := c.query["maxresults"]; sent {
		n, err := number("OutOfRangeQueryParameterValue", "maxresults", text[0], 1, 1<<31)
		if err != nil {
			return 0, "", nil, err
		}
		limit = int(min(n, pageSize))
	}
	marker, err := base64.RawURLEncoding.DecodeString(c.query.Get("marker"))
	if err != nil {
		return 0, "", nil, because("InvalidQueryParameterValue", "marker must be the NextMarker of the page before.")
	}
	if text := c.query.Get("include"); text != "" {
		for _, name := range strings.Split(text, ",") {
			i := slices.IndexFunc(known, func(one string) bool { return strings.EqualFold(one, name) })
			if i < 0 {
				return 0, "", nil, because("NotImplemented", "The simulator does not know this value of include. It has no snapshots and no deleted shares.")
			}
			datasets = append(datasets, known[i])
		}
	}
	return limit, string(marker), datasets, nil
}

// frame is what every list repeats from the request.
type frame struct {
	Marker     string `xml:",omitempty"`
	Prefix     string `xml:",omitempty"`
	MaxResults string `xml:",omitempty"`
}

func (c *call) frame() frame {
	return frame{c.query.Get("marker"), c.query.Get("prefix"), c.query.Get("maxresults")}
}

func marker(last string) string { return base64.RawURLEncoding.EncodeToString([]byte(last)) }

// pairs is metadata as elements with the names of the metadata.
type pairs map[string]string

func (p pairs) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	if err := e.EncodeToken(start); err != nil {
		return err
	}
	names := []string{}
	for name := range p {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := e.EncodeElement(p[name], xml.StartElement{Name: xml.Name{Local: name}}); err != nil {
			return err
		}
	}
	return e.EncodeToken(start.End())
}

type listedShare struct {
	Name       string
	Properties struct {
		LastModified         string `xml:"Last-Modified"`
		Etag                 string
		Quota                int64
		AccessTier           string
		AccessTierChangeTime string `xml:",omitempty"`
		LeaseStatus          string
		LeaseState           string
		EnabledProtocols     string
	}
	Metadata pairs `xml:",omitempty"`
}

func (c *call) listShares() (*response, error) {
	limit, after, datasets, err := c.page("metadata")
	if err != nil {
		return nil, err
	}
	list := struct {
		XMLName         xml.Name `xml:"EnumerationResults"`
		ServiceEndpoint string   `xml:",attr"`
		frame
		Shares     []listedShare `xml:"Shares>Share"`
		NextMarker string
	}{ServiceEndpoint: c.base.String() + "/", frame: c.frame()}
	rows, err := c.tx.Query(shareColumns+"name>? ORDER BY name", after)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s share
		if err := s.scan(rows.Scan); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(s.name, c.query.Get("prefix")) {
			continue
		}
		if n := len(list.Shares); n == limit {
			list.NextMarker = marker(list.Shares[n-1].Name)
			break
		}
		item := listedShare{Name: s.name}
		p := &item.Properties
		p.LastModified, p.Etag, p.Quota, p.AccessTier = http1(s.modified), tag(s.tick), s.quota, s.tier
		p.LeaseStatus, p.LeaseState, p.EnabledProtocols = "unlocked", "available", "SMB"
		if s.tiered != 0 {
			p.AccessTierChangeTime = http1(s.tiered)
		}
		if slices.Contains(datasets, "metadata") {
			item.Metadata = s.metadata
		}
		list.Shares = append(list.Shares, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return document(list)
}
