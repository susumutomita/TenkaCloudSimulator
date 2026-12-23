package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The Savings Plans offerings and their rates are AWS price data that no
// official operation lets a caller author. The simulator has none of its own:
// they come only from a file the operator names at start-up, and every value
// in it is operator-supplied synthetic data, never an AWS price. The same file
// can hold the synthetic hourly usage that the plans are applied to.

const (
	// Local bounds of the operator file. They are the simulator's choice.
	savingsPlansFileLimit      = 1 << 20
	savingsPlansMaxOfferings   = 64
	savingsPlansMaxRates       = 64
	savingsPlansMaxProperties  = 8
	savingsPlansOneYear        = 31536000 // 365 days, as the user guide defines a year
	savingsPlansThreeYears     = 94608000 // 1,095 days
	savingsPlansMaxTextLength  = 255
	savingsPlansMaxRateDigits  = 12
	savingsPlansMaxRateDecimal = 10
	savingsPlansMaxUsage       = 256
	savingsPlansHourLayout     = "2006-01-02T15:00:00Z" // whole UTC hours only
)

// SavingsPlansProperty is a name and value pair of an offering or rate.
type SavingsPlansProperty struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SavingsPlansProduct names what a rate prices and what a usage consumed.
type SavingsPlansProduct struct {
	Unit        string                 `json:"unit"`
	ProductType string                 `json:"productType"`
	ServiceCode string                 `json:"serviceCode"`
	UsageType   string                 `json:"usageType"`
	Operation   string                 `json:"operation"`
	Properties  []SavingsPlansProperty `json:"properties"`
}

// SavingsPlansRate is one operator-supplied rate of an offering.
type SavingsPlansRate struct {
	Rate string `json:"rate"`
	SavingsPlansProduct
}

// SavingsPlansHourlyUsage is one synthetic usage that is the same in every
// hour from Start until End, both whole UTC hours.
type SavingsPlansHourlyUsage struct {
	Start        string `json:"start"`
	End          string `json:"end"`
	Quantity     string `json:"quantity"`
	OnDemandRate string `json:"onDemandRate"`
	SavingsPlansProduct

	from, to         time.Time
	units, listPrice *big.Rat
}

// SavingsPlansUsage is the operator's synthetic usage of every hour of the UTC
// days from Start until End. An hour of these days without an entry had no
// usage; a day outside them has no data. The two are never confused, because
// only whole days can be named.
type SavingsPlansUsage struct {
	Start  string                    `json:"start"`
	End    string                    `json:"end"`
	Hourly []SavingsPlansHourlyUsage `json:"hourly"`

	from, to time.Time
	currency string // of every offering in the file, so of every amount
}

// SavingsPlansOffering is one operator-supplied offering.
type SavingsPlansOffering struct {
	OfferingID      string                 `json:"offeringId"`
	ProductTypes    []string               `json:"productTypes"`
	PlanType        string                 `json:"planType"`
	Description     string                 `json:"description"`
	PaymentOption   string                 `json:"paymentOption"`
	DurationSeconds int64                  `json:"durationSeconds"`
	Currency        string                 `json:"currency"`
	ServiceCode     string                 `json:"serviceCode"`
	UsageType       string                 `json:"usageType"`
	Operation       string                 `json:"operation"`
	Properties      []SavingsPlansProperty `json:"properties"`
	Rates           []SavingsPlansRate     `json:"rates"`
}

// SavingsPlansCatalog is the validated content of the operator file.
type SavingsPlansCatalog struct {
	Offerings []SavingsPlansOffering `json:"offerings"`
	Usage     *SavingsPlansUsage     `json:"usage,omitempty"`
}

var (
	spOfferingID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	spDescriptor = regexp.MustCompile(`^[a-zA-Z0-9_ /.:-]+$`)
	spOperation  = regexp.MustCompile(`^[a-zA-Z0-9_ /.:-]*$`)
	spWords      = regexp.MustCompile(`^[a-zA-Z0-9_ -]+$`)
	spLetters    = regexp.MustCompile(`^[a-zA-Z]+$`)
	spSafe       = regexp.MustCompile(`^[a-zA-Z0-9_ /.:()-]+$`)
	spRateAmount = regexp.MustCompile(`^[0-9]{1,12}(\.[0-9]{1,10})?$`)
)

// spProductsOfPlan are the product types each plan type of the pinned model
// covers, from the Savings Plans user guide.
var spProductsOfPlan = map[string][]string{
	"Compute":     {"EC2", "Fargate", "Lambda"},
	"EC2Instance": {"EC2"},
	"SageMaker":   {"SageMaker"},
}

var (
	spPaymentOptions = []string{"All Upfront", "Partial Upfront", "No Upfront"}
	spCurrencies     = []string{"CNY", "USD"}
	spRateUnits      = []string{"Hrs", "Lambda-GB-Second", "Request"}
	spRateServices   = []string{"AmazonEC2", "AmazonECS", "AmazonEKS", "AWSLambda", "AmazonSageMaker"}
	spOfferingProps  = []string{"region", "instanceFamily"}
	spRateProps      = []string{"region", "instanceType", "instanceFamily", "productDescription", "tenancy"}
)

// LoadSavingsPlansCatalog reads and validates the operator file. A file that
// is not a regular file, is too large or has any invalid content is refused
// whole: nothing is loaded from it.
func LoadSavingsPlansCatalog(path string) (*SavingsPlansCatalog, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("Savings Plans offerings file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Savings Plans offerings file must be a regular file, not a link or device")
	}
	if info.Size() > savingsPlansFileLimit {
		return nil, fmt.Errorf("Savings Plans offerings file is larger than %d bytes", savingsPlansFileLimit)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("Savings Plans offerings file: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, savingsPlansFileLimit+1))
	if err != nil {
		return nil, fmt.Errorf("Savings Plans offerings file: %w", err)
	}
	return ParseSavingsPlansCatalog(data)
}

// ParseSavingsPlansCatalog validates the document of the operator file.
func ParseSavingsPlansCatalog(data []byte) (*SavingsPlansCatalog, error) {
	if len(data) > savingsPlansFileLimit {
		return nil, fmt.Errorf("Savings Plans offerings file is larger than %d bytes", savingsPlansFileLimit)
	}
	// encoding/json keeps the last of two equal keys and matches names in any
	// letter case, so walk the tokens first: every key must be an exact member
	// name, appear once per object, and exactly one document must follow.
	if err := spStrict(data); err != nil {
		return nil, fmt.Errorf("Savings Plans offerings file is not valid: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var catalog SavingsPlansCatalog
	if err := decoder.Decode(&catalog); err != nil {
		return nil, fmt.Errorf("Savings Plans offerings file is not valid: %w", err)
	}
	if err := catalog.validate(); err != nil {
		return nil, fmt.Errorf("Savings Plans offerings file: %w", err)
	}
	return &catalog, nil
}

func (c *SavingsPlansCatalog) validate() error {
	if len(c.Offerings) > savingsPlansMaxOfferings {
		return fmt.Errorf("at most %d offerings are supported", savingsPlansMaxOfferings)
	}
	seen := map[string]bool{}
	for i := range c.Offerings {
		o := &c.Offerings[i]
		at := fmt.Sprintf("offering %d", i+1)
		if !spOfferingID.MatchString(o.OfferingID) {
			return fmt.Errorf("%s: offeringId must be a lowercase UUID", at)
		}
		if seen[o.OfferingID] {
			return fmt.Errorf("%s: offeringId %s is used twice", at, o.OfferingID)
		}
		seen[o.OfferingID] = true
		allowed, ok := spProductsOfPlan[o.PlanType]
		if !ok {
			return fmt.Errorf("%s: planType must be Compute, EC2Instance or SageMaker", at)
		}
		if len(o.ProductTypes) == 0 || len(o.ProductTypes) > len(allowed) {
			return fmt.Errorf("%s: productTypes must name each product of the plan type once", at)
		}
		for j, product := range o.ProductTypes {
			if !slices.Contains(allowed, product) || slices.Contains(o.ProductTypes[:j], product) {
				return fmt.Errorf("%s: productTypes must name each product of the %s plan type once (%s)", at, o.PlanType, strings.Join(allowed, ", "))
			}
		}
		if !slices.Contains(spPaymentOptions, o.PaymentOption) {
			return fmt.Errorf("%s: paymentOption must be All Upfront, Partial Upfront or No Upfront", at)
		}
		if o.DurationSeconds != savingsPlansOneYear && o.DurationSeconds != savingsPlansThreeYears {
			return fmt.Errorf("%s: durationSeconds must be %d (one year) or %d (three years)", at, savingsPlansOneYear, savingsPlansThreeYears)
		}
		if !slices.Contains(spCurrencies, o.Currency) {
			return fmt.Errorf("%s: currency must be CNY or USD", at)
		}
		if err := spText(at, "description", o.Description, spWords, true); err != nil {
			return err
		}
		if err := spText(at, "serviceCode", o.ServiceCode, spLetters, true); err != nil {
			return err
		}
		if err := spText(at, "usageType", o.UsageType, spDescriptor, true); err != nil {
			return err
		}
		if err := spText(at, "operation", o.Operation, spOperation, false); err != nil {
			return err
		}
		if err := spProperties(at, o.Properties, spOfferingProps); err != nil {
			return err
		}
		names := map[string]bool{}
		for _, p := range o.Properties {
			names[p.Name] = true
		}
		if o.PlanType == "EC2Instance" && (!names["region"] || !names["instanceFamily"]) {
			return fmt.Errorf("%s: an EC2Instance offering needs region and instanceFamily properties", at)
		}
		if o.PlanType != "EC2Instance" && len(o.Properties) != 0 {
			return fmt.Errorf("%s: only an EC2Instance offering takes properties", at)
		}
		if len(o.Rates) > savingsPlansMaxRates {
			return fmt.Errorf("%s: at most %d rates are supported", at, savingsPlansMaxRates)
		}
		for j := range o.Rates {
			if err := o.Rates[j].validate(fmt.Sprintf("%s rate %d", at, j+1), o); err != nil {
				return err
			}
		}
	}
	if c.Usage != nil {
		return c.Usage.validate(c.Offerings)
	}
	return nil
}

// validate also parses the periods and amounts the utilization is computed
// from. A usage no offering of the file has a rate for could never be covered,
// so it is refused.
func (u *SavingsPlansUsage) validate(offerings []SavingsPlansOffering) error {
	var startErr, endErr error
	u.from, startErr = time.Parse(time.DateOnly, u.Start)
	u.to, endErr = time.Parse(time.DateOnly, u.End)
	if startErr != nil || endErr != nil || !u.to.After(u.from) {
		return errors.New("usage: start and end must be UTC days (YYYY-MM-DD), end exclusive and after start")
	}
	if len(u.Hourly) == 0 || len(u.Hourly) > savingsPlansMaxUsage {
		return fmt.Errorf("usage: hourly must hold 1 to %d entries", savingsPlansMaxUsage)
	}
	for _, o := range offerings {
		if u.currency = offerings[0].Currency; o.Currency != u.currency {
			return errors.New("usage: every offering of a file with usage must have the same currency")
		}
	}
	for i := range u.Hourly {
		h := &u.Hourly[i]
		at := fmt.Sprintf("usage entry %d", i+1)
		h.from, startErr = time.Parse(savingsPlansHourLayout, h.Start)
		h.to, endErr = time.Parse(savingsPlansHourLayout, h.End)
		if startErr != nil || endErr != nil || !h.to.After(h.from) || h.from.Before(u.from) || h.to.After(u.to) {
			return fmt.Errorf("%s: start and end must be whole UTC hours (YYYY-MM-DDTHH:00:00Z) inside the usage period, end exclusive and after start", at)
		}
		for _, amount := range []struct {
			name, text string
			into       **big.Rat
		}{{"quantity", h.Quantity, &h.units}, {"onDemandRate", h.OnDemandRate, &h.listPrice}} {
			if !spRateAmount.MatchString(amount.text) || spDecimal(amount.text).Sign() == 0 {
				return fmt.Errorf("%s: %s must be a decimal above zero of at most %d digits and %d decimals", at, amount.name, savingsPlansMaxRateDigits, savingsPlansMaxRateDecimal)
			}
			*amount.into = spDecimal(amount.text)
		}
		if err := h.SavingsPlansProduct.validate(at); err != nil {
			return err
		}
		if !slices.ContainsFunc(offerings, func(o SavingsPlansOffering) bool { return o.rateFor(&h.SavingsPlansProduct) != nil }) {
			return fmt.Errorf("%s: no offering of the file has a rate for this usage, so no plan could cover it", at)
		}
	}
	return nil
}

// rateFor is the first rate of the offering that prices a usage: the same
// product, service code, usage type, operation and unit, with every property of
// the offering and of the rate present in the usage. nil means the offering
// does not cover it.
func (o *SavingsPlansOffering) rateFor(use *SavingsPlansProduct) *SavingsPlansRate {
	has := func(limits []SavingsPlansProperty) bool {
		return !slices.ContainsFunc(limits, func(p SavingsPlansProperty) bool { return !slices.Contains(use.Properties, p) })
	}
	for i := range o.Rates {
		r := &o.Rates[i]
		if r.ProductType == use.ProductType && r.ServiceCode == use.ServiceCode && r.UsageType == use.UsageType &&
			r.Operation == use.Operation && r.Unit == use.Unit && has(o.Properties) && has(r.Properties) {
			return r
		}
	}
	return nil
}

func (r *SavingsPlansRate) validate(at string, offering *SavingsPlansOffering) error {
	if !spRateAmount.MatchString(r.Rate) {
		return fmt.Errorf("%s: rate must be a decimal of at most %d digits and %d decimals", at, savingsPlansMaxRateDigits, savingsPlansMaxRateDecimal)
	}
	if !slices.Contains(offering.ProductTypes, r.ProductType) {
		return fmt.Errorf("%s: productType must be one of the offering's productTypes", at)
	}
	return r.SavingsPlansProduct.validate(at)
}

func (r *SavingsPlansProduct) validate(at string) error {
	if !slices.Contains(spRateUnits, r.Unit) {
		return fmt.Errorf("%s: unit must be Hrs, Lambda-GB-Second or Request", at)
	}
	if !slices.Contains(spRateServices, r.ServiceCode) {
		return fmt.Errorf("%s: serviceCode must be AmazonEC2, AmazonECS, AmazonEKS, AWSLambda or AmazonSageMaker", at)
	}
	fit, ok := spRateFits[r.ProductType]
	if !ok {
		return fmt.Errorf("%s: productType must be EC2, Fargate, Lambda or SageMaker", at)
	}
	if !slices.Contains(fit.services, r.ServiceCode) || !slices.Contains(fit.units, r.Unit) {
		return fmt.Errorf("%s: a %s rate uses service code %s and unit %s", at, r.ProductType, strings.Join(fit.services, " or "), strings.Join(fit.units, " or "))
	}
	if err := spText(at, "usageType", r.UsageType, spDescriptor, true); err != nil {
		return err
	}
	if err := spText(at, "operation", r.Operation, spOperation, false); err != nil {
		return err
	}
	return spProperties(at, r.Properties, spRateProps)
}

func spText(at, member, value string, pattern *regexp.Regexp, required bool) error {
	if (required && value == "") || len(value) > savingsPlansMaxTextLength || !pattern.MatchString(value) {
		return fmt.Errorf("%s: %s must match the official pattern and be at most %d characters", at, member, savingsPlansMaxTextLength)
	}
	return nil
}

func spProperties(at string, properties []SavingsPlansProperty, names []string) error {
	if len(properties) > savingsPlansMaxProperties {
		return fmt.Errorf("%s: at most %d properties are supported", at, savingsPlansMaxProperties)
	}
	seen := map[string]bool{}
	for _, p := range properties {
		if !slices.Contains(names, p.Name) || seen[p.Name] {
			return fmt.Errorf("%s: property names must be distinct and one of %s", at, strings.Join(names, ", "))
		}
		seen[p.Name] = true
		if len(p.Value) > savingsPlansMaxTextLength || !spSafe.MatchString(p.Value) {
			return fmt.Errorf("%s: property %s has a value outside the official pattern", at, p.Name)
		}
	}
	return nil
}

// spKeys are the exact member names of the file, read from the types.
var spKeys = func() map[string]bool {
	keys := map[string]bool{}
	for _, t := range []reflect.Type{reflect.TypeOf(SavingsPlansCatalog{}), reflect.TypeOf(SavingsPlansOffering{}), reflect.TypeOf(SavingsPlansRate{}), reflect.TypeOf(SavingsPlansProperty{}), reflect.TypeOf(SavingsPlansUsage{}), reflect.TypeOf(SavingsPlansHourlyUsage{})} {
		for _, field := range reflect.VisibleFields(t) {
			if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); name != "" {
				keys[name] = true
			}
		}
	}
	return keys
}()

const spMaxDepth = 8

func spStrict(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := spWalk(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("the file must hold exactly one JSON document")
	}
	return nil
}

func spWalk(decoder *json.Decoder, depth int) error {
	if depth > spMaxDepth {
		return errors.New("the document is nested too deeply")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	for decoder.More() {
		if delim == '{' {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, _ := key.(string)
			if !spKeys[name] {
				return fmt.Errorf("member %q is not a member of the file (names are exact and case-sensitive)", name)
			}
			if seen[name] {
				return fmt.Errorf("member %q appears twice in one object", name)
			}
			seen[name] = true
		}
		if err := spWalk(decoder, depth+1); err != nil {
			return err
		}
	}
	_, err = decoder.Token()
	return err
}

// spRateFits lists, for each product type, the service codes and units a rate
// of that product can use. They follow the user guide: EC2 and SageMaker
// usage is hourly, Fargate runs under ECS or EKS, Lambda is priced per GB-second
// and per request.
var spRateFits = map[string]struct{ services, units []string }{
	"EC2":       {[]string{"AmazonEC2"}, []string{"Hrs"}},
	"Fargate":   {[]string{"AmazonECS", "AmazonEKS"}, []string{"Hrs"}},
	"Lambda":    {[]string{"AWSLambda"}, []string{"Lambda-GB-Second", "Request"}},
	"SageMaker": {[]string{"AmazonSageMaker"}, []string{"Hrs"}},
}

// spDecimal parses a validated non-negative decimal text exactly.
func spDecimal(text string) *big.Rat {
	value, _ := new(big.Rat).SetString(text)
	return value
}
