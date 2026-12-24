package provision

import "strings"

const (
	distributionType = "AWS::CloudFront::Distribution"

	// DomainType is the resource that knows the domain name of a distribution.
	DomainType = "Custom::TenkaDistributionDomain"
	// DomainSuffix ends its logical ID, after the distribution's own.
	DomainSuffix = "TenkaDomain"

	domainName = "DomainName"
)

// reads reports whether the template asks for this attribute of a resource. With
// to, it lets every such call ask that resource instead.
func (t *Template) reads(id, asked, to string) bool {
	found := false
	var visit func(value any)
	visit = func(value any) {
		switch v := value.(type) {
		case []any:
			for _, item := range v {
				visit(item)
			}
		case map[string]any:
			if name, attribute := attributeOf(v); name == id && attribute == asked {
				found = true
				if to != "" {
					v["Fn::GetAtt"] = []any{to, asked}
				}
				return
			}
			replace := func(text string) string {
				old := "${" + id + "." + asked + "}"
				found = found || strings.Contains(text, old)
				if to == "" {
					return text
				}
				return strings.ReplaceAll(text, old, "${"+to+"."+asked+"}")
			}
			switch sub := v["Fn::Sub"].(type) {
			case string:
				v["Fn::Sub"] = replace(sub)
			case []any:
				// The call can give the name a value of its own.
				if len(sub) == 2 && fields(sub[1])[id+"."+asked] == nil {
					if text, ok := sub[0].(string); ok {
						sub[0] = replace(text)
					}
				}
			}
			for _, item := range v {
				visit(item)
			}
		}
	}
	visit(t.resources)
	visit(t.document["Outputs"])
	return found
}
