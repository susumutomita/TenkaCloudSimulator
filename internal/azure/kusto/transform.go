package kusto

import "strings"

// transformFunctions are the functions that the documentation of Azure Monitor
// lists for transformations, with the names that Compile knows them by.
var transformFunctions = func() map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Fields(`tobool todatetime toreal toguid toint tolong tostring totimespan
 ago datetime_add datetime_diff datetime_part dayofmonth dayofweek dayofyear endofday endofmonth endofweek endofyear getmonth getyear
 hourofday make_datetime now startofday startofmonth startofweek startofyear weekofyear
 array_length bag_pack pack_array parse_json binary_and binary_or binary_xor
 abs bin ceiling exp exp10 exp2 isfinite isinf isnan log log10 log2 pow round sign case iff max_of min_of
 countof extract indexof isempty isnotempty split strcat strcat_delim strlen substring tolower toupper isnotnull isnull column_ifexists`) {
		out[name] = true
	}
	return out
}()

// notTransforms are the operators, besides between, that the same page leaves
// out.
var notTransforms = map[string]bool{"in~": true, "has_any": true, "has_all": true, "hasprefix": true, "hassuffix": true, "hasprefix_cs": true, "hassuffix_cs": true}
