package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The one document this simulator transforms is an ASC X12 purchase order
// (transaction set 850, version 004010) in the layout of the AWS B2B Data
// Interchange inbound tutorial. The mapping is built in; the JSONata template
// stored on a transformer is not evaluated.
const (
	b2biMaxInput     = 64 << 10
	b2biMaxLineItems = 200
)

type b2biAddress struct {
	Name       string `json:"name,omitempty"`
	Address    string `json:"address,omitempty"`
	City       string `json:"city,omitempty"`
	State      string `json:"state,omitempty"`
	PostalCode string `json:"postalCode,omitempty"`
	Country    string `json:"country,omitempty"`
}

type b2biLine struct {
	LineNumber    string `json:"lineNumber,omitempty"`
	Quantity      string `json:"quantity,omitempty"`
	UnitOfMeasure string `json:"unitOfMeasure,omitempty"`
	UnitPrice     string `json:"unitPrice,omitempty"`
	ProductID     string `json:"productId,omitempty"`
	Description   string `json:"description,omitempty"`
}

type b2biOrder struct {
	PONumber  string       `json:"poNumber"`
	OrderDate string       `json:"orderDate,omitempty"`
	ShipTo    *b2biAddress `json:"shipTo,omitempty"`
	LineItems []b2biLine   `json:"lineItems"`
}

// b2biTransform parses one X12 850 interchange and returns the purchase-order
// JSON. A returned error is the message of a failed transformer job.
func b2biTransform(input []byte) ([]byte, error) {
	text := bytes.TrimPrefix(input, []byte("\xef\xbb\xbf"))
	text = bytes.TrimLeft(text, " \t\r\n")
	if len(text) < 106 || !bytes.HasPrefix(text, []byte("ISA")) {
		return nil, fmt.Errorf("The file does not start with a 106-character ISA segment.")
	}
	element, terminator := text[3], text[105]
	if element == terminator {
		return nil, fmt.Errorf("The ISA segment declares unusable delimiters.")
	}
	var segments [][]string
	for _, raw := range bytes.Split(text, []byte{terminator}) {
		line := strings.Trim(string(raw), " \t\r\n")
		if line == "" {
			continue
		}
		segments = append(segments, strings.Split(line, string(element)))
	}
	if len(segments) < 7 {
		return nil, fmt.Errorf("The interchange is too short to hold a purchase order.")
	}
	field := func(s []string, i int) string {
		if i < len(s) {
			return s[i]
		}
		return ""
	}
	isa, gs, st := segments[0], segments[1], segments[2]
	if len(isa) != 17 || isa[0] != "ISA" {
		return nil, fmt.Errorf("The ISA segment must have 16 elements.")
	}
	if gs[0] != "GS" || field(gs, 8) != "004010" {
		return nil, fmt.Errorf("Only functional groups of version 004010 (GS08) are supported.")
	}
	if st[0] != "ST" || field(st, 1) != "850" || field(st, 2) == "" {
		return nil, fmt.Errorf("Only transaction set 850 (ST01) is supported.")
	}
	last := len(segments) - 1
	iea, ge := segments[last], segments[last-1]
	if iea[0] != "IEA" || field(iea, 1) != "1" || field(iea, 2) != isa[13] {
		return nil, fmt.Errorf("IEA must close exactly one functional group with the ISA13 control number.")
	}
	if ge[0] != "GE" || field(ge, 1) != "1" || field(ge, 2) != field(gs, 6) {
		return nil, fmt.Errorf("GE must close exactly one transaction set with the GS06 control number.")
	}
	se := segments[last-2]
	if se[0] != "SE" || field(se, 2) != field(st, 2) {
		return nil, fmt.Errorf("SE must close the transaction set with the ST02 control number.")
	}
	body := segments[2 : last-1] // ST ... SE
	if count, err := strconv.Atoi(field(se, 1)); err != nil || count != len(body) {
		return nil, fmt.Errorf("SE01 does not equal the %d segments from ST to SE.", len(body))
	}
	order := b2biOrder{LineItems: []b2biLine{}}
	var haveBEG bool
	var ship *b2biAddress // address under construction for the ST (ship-to) name loop
	var line *b2biLine
	for _, s := range body[1 : len(body)-1] {
		switch s[0] {
		case "ST", "SE", "ISA", "GS", "GE", "IEA":
			return nil, fmt.Errorf("Segment %s is not allowed inside the transaction set.", s[0])
		case "BEG":
			if haveBEG {
				return nil, fmt.Errorf("The transaction set has more than one BEG segment.")
			}
			haveBEG = true
			order.PONumber = field(s, 3)
			if order.PONumber == "" {
				return nil, fmt.Errorf("BEG03 (purchase order number) is required.")
			}
			if date := field(s, 5); date != "" {
				parsed, err := time.Parse("20060102", date)
				if err != nil {
					return nil, fmt.Errorf("BEG05 must be a CCYYMMDD date.")
				}
				order.OrderDate = parsed.Format("2006-01-02")
			}
		case "N1":
			ship = nil
			line = nil
			if field(s, 1) == "ST" {
				if order.ShipTo != nil {
					return nil, fmt.Errorf("The purchase order has more than one N1*ST ship-to loop.")
				}
				ship = &b2biAddress{Name: field(s, 2)}
				order.ShipTo = ship
			}
		case "N3":
			if ship != nil {
				ship.Address = field(s, 1)
			}
		case "N4":
			if ship != nil {
				ship.City, ship.State, ship.PostalCode, ship.Country = field(s, 1), field(s, 2), field(s, 3), field(s, 4)
			}
		case "PO1":
			ship = nil
			if len(order.LineItems) == b2biMaxLineItems {
				return nil, fmt.Errorf("The purchase order exceeds the simulator limit of %d line items.", b2biMaxLineItems)
			}
			item := b2biLine{LineNumber: field(s, 1), Quantity: field(s, 2), UnitOfMeasure: field(s, 3), UnitPrice: field(s, 4)}
			if item.Quantity == "" {
				return nil, fmt.Errorf("PO102 (quantity) is required on every line item.")
			}
			// Product identifiers arrive as qualifier/value pairs from PO106.
			for i := 6; i+1 < len(s); i += 2 {
				if s[i] == "BP" {
					item.ProductID = s[i+1]
				}
			}
			order.LineItems = append(order.LineItems, item)
			line = &order.LineItems[len(order.LineItems)-1]
		case "PID":
			if line != nil && field(s, 1) == "F" {
				line.Description = field(s, 5)
			}
		}
	}
	if !haveBEG {
		return nil, fmt.Errorf("The purchase order has no BEG segment.")
	}
	if len(order.LineItems) == 0 {
		return nil, fmt.Errorf("The purchase order has no PO1 line item.")
	}
	out, err := json.MarshalIndent(map[string]any{"purchaseOrder": order}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}
