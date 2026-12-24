package jsonwire

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// Int64 is an int64, which protobuf JSON writes as a string and also reads
// from a number.
type Int64 int64

func (n Int64) MarshalJSON() ([]byte, error) { return json.Marshal(strconv.FormatInt(int64(n), 10)) }

func (n *Int64) UnmarshalJSON(raw []byte) error {
	text := string(raw)
	if text == "null" {
		return nil
	}
	if len(text) > 1 && text[0] == '"' {
		text = text[1 : len(text)-1]
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return Refusal(fmt.Sprintf("%.32q is not a 64-bit integer.", text))
	}
	*n = Int64(value)
	return nil
}
