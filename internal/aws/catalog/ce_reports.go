package catalog

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

func (q *request) costExplorerReport() (map[string]any, error) {
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("Cost Explorer needs a policy revision")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if decide == nil {
		return nil, errors.New("Cost Explorer has no policy evaluator")
	}
	primary := "arn:aws:billing::" + q.e.cfg.Account + ":billingview/primary"
	view := primary
	if supplied, ok := q.input["BillingViewArn"].(string); ok {
		view = supplied
	}
	if err = q.checkDecision(decide("ce:"+q.op.Name, view)); err != nil {
		return nil, err
	}
	if view != primary {
		return nil, Failure("ResourceNotFoundException", "The specified local billing view does not exist.")
	}
	now := q.now()
	request, err := readCEQuery(q.op.Name, q.input, now)
	if err != nil {
		return nil, err
	}
	if q.e.cfg.CostExplorerMicrosPerByteDay == 0 {
		return nil, ceUnavailable()
	}
	if err = q.checkDecision(decide("s3:ListAllMyBuckets", "*")); err != nil {
		return nil, err
	}
	start, end := request.Start.Unix(), min(request.End.Unix(), now.Unix()+1)
	if q.op.Name == "GetCostForecast" {
		start = now.Add(-7 * 24 * time.Hour).Unix()
		end = now.Unix() + 1
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	samples, err := ceSamples(q.ctx, tx, start, end)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if q.op.Name == "GetCostForecast" {
		if len(samples) < 2 {
			return nil, ceUnavailable()
		}
		samples = samples[len(samples)-2:]
	} else {
		latest := make(map[int64]ceSample)
		for _, s := range samples {
			latest[ceDay(time.Unix(s.At, 0)).Unix()] = s
		}
		samples = nil
		for at := request.Start; at.Before(request.End); at = at.AddDate(0, 0, 1) {
			s, found := latest[at.Unix()]
			if !found {
				return nil, ceUnavailable()
			}
			samples = append(samples, s)
		}
	}
	authorized := map[string]bool{}
	for _, s := range samples {
		for _, b := range s.Buckets {
			if authorized[b.Bucket] {
				continue
			}
			arn := "arn:aws:s3:::" + b.Bucket
			if err = q.checkDecision(decide("s3:ListBucket", arn)); err != nil {
				return nil, err
			}
			if request.Tags {
				if err = q.checkDecision(decide("s3:GetBucketTagging", arn)); err != nil {
					return nil, err
				}
			}
			authorized[b.Bucket] = true
		}
	}
	if q.op.Name == "GetCostForecast" {
		return q.ceForecast(request, samples), nil
	}
	if q.op.Name == "GetCostAndUsage" {
		return q.ceCostAndUsage(request, samples, ceDay(now))
	}
	return q.ceSuggestions(request, samples)
}

type ceAmount struct{ bytes, micros int64 }

func (a *ceAmount) add(b ceBucket, rate int64) { a.bytes += b.Bytes; a.micros += b.Bytes * rate }
func ceUSD(micros, divisor int64) string {
	whole := micros / (divisor * 1_000_000)
	fraction := (micros % (divisor * 1_000_000)) * (10 / divisor)
	if fraction == 0 {
		return strconv.FormatInt(whole, 10)
	}
	return strconv.FormatInt(whole, 10) + "." + strings.TrimRight(fmt.Sprintf("%07d", fraction), "0")
}
func (a ceAmount) metrics(keys []string) map[string]any {
	values := map[string]any{}
	for _, key := range keys {
		if key == "UsageQuantity" {
			values[key] = map[string]any{"Amount": strconv.FormatInt(a.bytes, 10), "Unit": "Bytes"}
		} else {
			values[key] = map[string]any{"Amount": ceUSD(a.micros, 1), "Unit": "USD"}
		}
	}
	return values
}
func ceInterval(at time.Time) map[string]any {
	return map[string]any{"Start": at.Format(time.DateOnly), "End": at.AddDate(0, 0, 1).Format(time.DateOnly)}
}

func (q *request) ceForecast(request ceQuery, samples []ceSample) map[string]any {
	var pair ceAmount
	for _, sample := range samples {
		for _, b := range sample.Buckets {
			if request.includes(b, q.e.cfg.Account) {
				pair.add(b, sample.Rate)
			}
		}
	}
	mean := ceUSD(pair.micros, 2)
	periods := make([]any, 0, 7)
	for at := request.Start; at.Before(request.End); at = at.AddDate(0, 0, 1) {
		periods = append(periods, map[string]any{"TimePeriod": ceInterval(at), "MeanValue": mean})
	}
	return map[string]any{"ForecastResultsByTime": periods, "Total": map[string]any{"Amount": ceUSD(pair.micros*int64(len(periods)), 2), "Unit": "USD"}}
}

func (q *request) ceCostAndUsage(request ceQuery, samples []ceSample, today time.Time) (map[string]any, error) {
	start, end, token, err := q.cePage(samples, len(samples), 4)
	if err != nil {
		return nil, err
	}
	days := make([]any, 0, end-start)
	for _, sample := range samples[start:end] {
		day := ceDay(time.Unix(sample.At, 0))
		result := map[string]any{"TimePeriod": ceInterval(day), "Estimated": day.Equal(today)}
		amounts := make(map[[2]string]ceAmount)
		var total ceAmount
		for _, bucket := range sample.Buckets {
			if !request.includes(bucket, q.e.cfg.Account) {
				continue
			}
			total.add(bucket, sample.Rate)
			var keys [2]string
			for i, g := range request.Groups {
				value, _ := g.value(bucket, q.e.cfg.Account)
				if g.Kind == "TAG" {
					value = g.Key + "$" + value
				}
				keys[i] = value
			}
			a := amounts[keys]
			a.add(bucket, sample.Rate)
			amounts[keys] = a
		}
		if len(request.Groups) == 0 {
			result["Total"] = total.metrics(request.Metrics)
		} else {
			var keys [][2]string
			for key := range amounts {
				keys = append(keys, key)
			}
			slices.SortFunc(keys, func(a, b [2]string) int {
				if k := strings.Compare(a[0], b[0]); k != 0 {
					return k
				}
				return strings.Compare(a[1], b[1])
			})
			groups := make([]any, 0, len(keys))
			for _, key := range keys {
				groups = append(groups, map[string]any{"Keys": key[:len(request.Groups)], "Metrics": amounts[key].metrics(request.Metrics)})
			}
			result["Groups"] = groups
			result["Total"] = map[string]any{}
		}
		days = append(days, result)
	}
	out := map[string]any{"ResultsByTime": days}
	if len(request.Groups) > 0 {
		out["GroupDefinitions"] = q.input["GroupBy"]
	}
	if token != "" {
		out["NextPageToken"] = token
	}
	return out, nil
}

func (q *request) ceSuggestions(request ceQuery, samples []ceSample) (map[string]any, error) {
	found := map[string]bool{}
	tagKey, hasTag := q.input["TagKey"].(string)
	dim := ceKey{"DIMENSION", dataText(q.input["Dimension"])}
	search := strings.ToLower(dataText(q.input["SearchString"]))
	for _, s := range samples {
		for _, b := range s.Buckets {
			if !request.includes(b, q.e.cfg.Account) {
				continue
			}
			if q.op.Name == "GetDimensionValues" {
				value, _ := dim.value(b, q.e.cfg.Account)
				found[value] = true
			} else if hasTag {
				if value, ok := b.Tags[tagKey]; ok {
					found[value] = true
				}
			} else {
				for key := range b.Tags {
					found[key] = true
				}
			}
		}
	}
	values := []string{}
	for v := range found {
		if strings.Contains(strings.ToLower(v), search) {
			values = append(values, v)
		}
	}
	slices.Sort(values)
	start, end, token, err := q.cePage(samples, len(values), 16)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"TotalSize": len(values), "ReturnSize": end - start}
	if q.op.Name == "GetTags" {
		out["Tags"] = values[start:end]
	} else {
		dims := make([]any, 0, end-start)
		for _, v := range values[start:end] {
			dims = append(dims, map[string]any{"Value": v})
		}
		out["DimensionValues"] = dims
	}
	if token != "" {
		out["NextPageToken"] = token
	}
	return out, nil
}

type ceCursor struct {
	Op, Principal, Scope, Observed string
	Offset                         int
}

func (q *request) cePage(samples []ceSample, count, limit int) (int, int, string, error) {
	data, _ := json.Marshal(samples)
	cursor := ceCursor{Op: q.op.Name, Principal: q.principal, Scope: fingerprint(q.input, "NextPageToken"), Observed: fmt.Sprintf("%x", sha256.Sum256(data))}
	mac := func(data []byte) []byte {
		hash := hmac.New(sha256.New, q.e.cePageKey[:])
		hash.Write(data)
		return hash.Sum(nil)
	}
	invalidToken := Failure("InvalidNextTokenException", "The Cost Explorer page token is not valid for this query.")
	first := 0
	if raw, ok := q.input["NextPageToken"].(string); ok {
		wire, err := base64.RawURLEncoding.Strict().DecodeString(raw)
		if err != nil || len(wire) <= sha256.Size || len(wire) > 1024 {
			return 0, 0, "", invalidToken
		}
		body, signature := wire[:len(wire)-sha256.Size], wire[len(wire)-sha256.Size:]
		var previous ceCursor
		if !hmac.Equal(mac(body), signature) || json.Unmarshal(body, &previous) != nil || previous.Principal != q.principal || previous.Op != q.op.Name {
			return 0, 0, "", invalidToken
		}
		if previous.Scope != cursor.Scope || previous.Observed != cursor.Observed {
			return 0, 0, "", Failure("RequestChangedException", "The Cost Explorer query or its measured data changed between pages.")
		}
		if previous.Offset <= 0 || previous.Offset >= count {
			return 0, 0, "", invalidToken
		}
		first = previous.Offset
	}
	last := min(first+limit, count)
	next := ""
	if last < count {
		cursor.Offset = last
		body, _ := json.Marshal(cursor)
		next = base64.RawURLEncoding.EncodeToString(append(body, mac(body)...))
	}
	return first, last, next, nil
}
