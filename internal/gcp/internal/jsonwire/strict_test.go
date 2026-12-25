package jsonwire

import "testing"

// The standard decoder reads all these spellings into one member.
func TestRepeatedMembers(t *testing.T) {
	for _, repeated := range []string{"pageSize", "PAGESIZE", "pageſize"} {
		var given struct {
			PageSize int `json:"pageSize"`
		}
		if err := Object([]byte(`{"pageSize":1,"`+repeated+`":2}`), &given); err == nil {
			t.Error(repeated, "is taken as another member:", given.PageSize)
		}
	}
}
