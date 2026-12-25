package dlp

import (
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

var infoTypeName = regexp.MustCompile(`^[A-Za-z0-9$_-]{1,64}$`)

// plan is an inspectConfig that is ready to run.
type plan struct {
	kinds            []*kind // in the order of their names
	custom           []*custom
	sets             []ruleSet
	quotes, nameless bool
	most             int           // findings of a request
	mostOf           map[*kind]int // of one infoType
	mostOfOther      int           // of each infoType without a limit of its own, 0 for none
	dictionaries     int
	programs         int64 // instructions of the regular expressions
}

// kind is an infoType that is looked for.
type kind struct {
	name     string
	built    *detector // nil for a custom infoType
	least    likelihood
	reported bool // false for one that only rules use
}

// sensitivity is "HIGH" for a custom infoType, as documented.
func (k *kind) sensitivity() string {
	if k.built != nil {
		return "SENSITIVITY_" + k.built.sensitivity
	}
	return "SENSITIVITY_HIGH"
}

// custom is one way in which a caller lets an infoType be found.
type custom struct {
	kind       *kind
	words      *words
	pattern    *pattern
	groups     []int32
	surrogate  bool
	likelihood likelihood
	rules      []rule
}

type ruleSet struct {
	kinds []*kind
	rules []rule
}

// rule changes the likelihood of findings or excludes them. One of hotword,
// words, pattern and others says which findings.
type rule struct {
	hotword       *pattern
	before, after int
	words         *words
	pattern       *pattern
	others        []*kind
	least         likelihood // of a finding of others
	matching      enum[matchingTypes]
	exclude       bool
	fixed         likelihood
	relative      int32
}

func (p *plan) kind(name string) *kind {
	for _, k := range p.kinds {
		if k.name == name {
			return k
		}
	}
	return nil
}

// builtIn returns the detector of an infoType that a caller names.
func builtIn(t infoType, where string) (*detector, error) {
	if err := t.check(where); err != nil {
		return nil, err
	}
	d := detectorOf(t.Name)
	if d == nil {
		return nil, rest.Invalid("%s: the simulator does not detect the infoType %s. It detects those that infoTypes.list has, by rules and check digits.", where, t.Name)
	}
	return d, nil
}

func (t infoType) check(where string) error {
	if len(t.Name) > 64 || !infoTypeName.MatchString(t.Name) {
		return rest.Invalid("%s.name must have 1 to 64 of the characters A-Z, a-z, 0-9, $, _ and -.", where)
	}
	if t.Version != "" && t.Version != "latest" && t.Version != "stable" {
		return rest.Invalid("%s.version must be latest or stable: the simulator has one version of an infoType.", where)
	}
	return nil
}

func atMost(count, most int, where string) error {
	if count > most {
		return rest.Invalid("%s has more than %d elements.", where, most)
	}
	return nil
}

// newPlan checks a configuration completely before anything is inspected.
func newPlan(c *inspectConfig) (*plan, error) {
	p := &plan{quotes: c.IncludeQuote, nameless: c.ExcludeInfoTypes, most: maxFindings, mostOf: map[*kind]int{}}
	least := c.MinLikelihood
	if least == 0 {
		least = possible
	}
	for _, err := range []error{atMost(len(c.InfoTypes), maxInfoTypes, "infoTypes"), atMost(len(c.CustomInfoTypes), maxCustom, "customInfoTypes"),
		atMost(len(c.InfoTypes)+len(c.CustomInfoTypes), maxInfoTypes, "infoTypes with customInfoTypes"), atMost(len(c.RuleSet), maxRuleSets, "ruleSet"),
		atMost(len(c.MinLikelihoodPerInfoType), maxInfoTypes, "minLikelihoodPerInfoType")} {
		if err != nil {
			return nil, err
		}
	}
	for _, t := range c.InfoTypes {
		d, err := builtIn(t, "infoTypes")
		if err != nil {
			return nil, err
		}
		if p.kind(d.name) == nil {
			p.kinds = append(p.kinds, &kind{name: d.name, built: d, least: least, reported: true})
		}
	}
	if len(c.InfoTypes)+len(c.CustomInfoTypes) == 0 {
		for _, d := range detectors {
			p.kinds = append(p.kinds, &kind{name: d.name, built: d, least: least, reported: true})
		}
	}
	for i := range c.CustomInfoTypes {
		if err := p.addCustom(&c.CustomInfoTypes[i], least); err != nil {
			return nil, err
		}
	}
	for _, set := range c.RuleSet {
		if err := p.addRules(&set); err != nil {
			return nil, err
		}
	}
	for _, one := range c.MinLikelihoodPerInfoType {
		k := p.kind(one.InfoType.Name)
		if k == nil || !k.reported || one.MinLikelihood == 0 {
			return nil, rest.Invalid("minLikelihoodPerInfoType requires an infoType of this configuration and a minLikelihood.")
		}
		k.least = one.MinLikelihood
	}
	if err := p.limit(c.Limits); err != nil {
		return nil, err
	}
	slices.SortFunc(p.kinds, func(a, b *kind) int { return strings.Compare(a.name, b.name) })
	return p, nil
}

func (p *plan) limit(l *findingLimits) error {
	if l == nil {
		return nil
	}
	if l.MaxFindingsPerItem < 0 || l.MaxFindingsPerRequest < 0 || len(l.MaxFindingsPerInfoType) > maxInfoTypes {
		return rest.Invalid("limits must not be negative, nor have more than %d infoTypes.", maxInfoTypes)
	}
	if l.MaxFindingsPerRequest > 0 {
		p.most = min(int(l.MaxFindingsPerRequest), maxFindings)
	}
	for _, one := range l.MaxFindingsPerInfoType {
		k := p.kind(one.InfoType.Name)
		if one.MaxFindings <= 0 || one.InfoType.Name != "" && (k == nil || !k.reported) || k != nil && p.mostOf[k] > 0 || k == nil && p.mostOfOther > 0 {
			return rest.Invalid("limits.maxFindingsPerInfoType requires a positive maxFindings, and at most one for an infoType of this configuration.")
		}
		if k == nil {
			p.mostOfOther = int(one.MaxFindings)
		} else {
			p.mostOf[k] = int(one.MaxFindings)
		}
	}
	return nil
}

func (p *plan) addCustom(c *customInfoType, least likelihood) error {
	const where = "customInfoTypes"
	if err := c.InfoType.check(where + ".infoType"); err != nil {
		return err
	}
	ways := 0
	for _, set := range []bool{c.Dictionary != nil, c.Regex != nil, c.SurrogateType != nil} {
		if set {
			ways++
		}
	}
	if ways != 1 {
		return rest.Invalid("%s: %s must have one of dictionary, regex and surrogateType.", where, c.InfoType.Name)
	}
	k := p.kind(c.InfoType.Name)
	if k == nil {
		k = &kind{name: c.InfoType.Name, least: least, reported: true}
		p.kinds = append(p.kinds, k)
	}
	if c.ExclusionType != "" {
		if k.built != nil {
			return rest.Invalid("%s: %s is also in infoTypes, so exclusionType is not possible.", where, k.name)
		}
		k.reported = false
	}
	one := &custom{kind: k, surrogate: c.SurrogateType != nil, likelihood: c.Likelihood}
	if one.likelihood == 0 {
		one.likelihood = veryLikely
	}
	var err error
	if c.Dictionary != nil {
		if one.words, err = p.dictionary(c.Dictionary, where+".dictionary"); err != nil {
			return err
		}
	}
	if c.Regex != nil {
		if one.pattern, err = p.compile(where+".regex", c.Regex.Pattern); err != nil {
			return err
		}
		one.groups = c.Regex.GroupIndexes
		if len(one.groups) > maxGroups {
			return rest.Invalid("%s.regex.groupIndexes has more than %d elements.", where, maxGroups)
		}
		for i, group := range one.groups {
			if group < 0 || int(group) > one.pattern.first.NumSubexp() || slices.Contains(one.groups[:i], group) {
				return rest.Invalid("%s.regex.groupIndexes must have different groups of the pattern.", where)
			}
		}
	}
	if err := atMost(len(c.DetectionRules), maxDetectionRules, where+".detectionRules"); err != nil {
		return err
	}
	for _, d := range c.DetectionRules {
		r, err := p.hotword(d.HotwordRule, where+".detectionRules.hotwordRule")
		if err != nil {
			return err
		}
		one.rules = append(one.rules, r)
	}
	p.custom = append(p.custom, one)
	return nil
}

func (p *plan) hotword(h *hotwordRule, where string) (rule, error) {
	if h == nil || h.LikelihoodAdjustment == nil {
		return rule{}, rest.Invalid("%s requires hotwordRegex, proximity and likelihoodAdjustment.", where)
	}
	r, err := p.near(h.HotwordRegex, h.Proximity, where)
	if err != nil {
		return rule{}, err
	}
	return r, r.adjust(h.LikelihoodAdjustment, where)
}

func (p *plan) near(re *regex, window *proximity, where string) (r rule, err error) {
	if re == nil || window == nil || window.WindowBefore < 0 || window.WindowAfter < 0 || int64(window.WindowBefore)+int64(window.WindowAfter) > maxWindow {
		return r, rest.Invalid("%s requires a hotwordRegex and a proximity of at most %d characters in total.", where, maxWindow)
	}
	if len(re.GroupIndexes) > 0 {
		return r, rest.Invalid("%s.hotwordRegex.groupIndexes is not supported: only the regex of a custom infoType has groups.", where)
	}
	r.before, r.after = int(window.WindowBefore), int(window.WindowAfter)
	r.hotword, err = p.compile(where+".hotwordRegex", re.Pattern)
	return r, err
}

func (r *rule) adjust(a *likelihoodAdjustment, where string) error {
	if a == nil || (a.FixedLikelihood == 0) == (a.RelativeLikelihood == 0) {
		return rest.Invalid("%s.likelihoodAdjustment requires one of fixedLikelihood and relativeLikelihood.", where)
	}
	r.fixed, r.relative = a.FixedLikelihood, max(-4, min(4, a.RelativeLikelihood))
	return nil
}

func (p *plan) addRules(set *inspectionRuleSet) error {
	const where = "ruleSet"
	if len(set.InfoTypes) == 0 || len(set.InfoTypes) > maxInfoTypes || len(set.Rules) == 0 || len(set.Rules) > maxRules {
		return rest.Invalid("%s requires infoTypes and 1 to %d rules.", where, maxRules)
	}
	s := ruleSet{}
	for _, t := range set.InfoTypes {
		k := p.kind(t.Name)
		if k == nil {
			return rest.Invalid("%s.infoTypes must be infoTypes of this configuration.", where)
		}
		s.kinds = append(s.kinds, k)
	}
	last := []rule{}
	for i := range set.Rules {
		given := &set.Rules[i]
		var r rule
		var err error
		switch {
		case given.HotwordRule != nil && given.ExclusionRule == nil && given.AdjustmentRule == nil:
			r, err = p.hotword(given.HotwordRule, where+".hotwordRule")
		case given.ExclusionRule != nil && given.HotwordRule == nil && given.AdjustmentRule == nil:
			r, err = p.exclusion(given.ExclusionRule, s.kinds, where+".exclusionRule")
		case given.AdjustmentRule != nil && given.HotwordRule == nil && given.ExclusionRule == nil:
			r, err = p.adjustment(given.AdjustmentRule, s.kinds, where+".adjustmentRule")
		default:
			err = rest.Invalid("%s.rules must have one of hotwordRule, exclusionRule and adjustmentRule.", where)
		}
		if err != nil {
			return err
		}
		if r.exclude { // documented to run at the end
			last = append(last, r)
		} else {
			s.rules = append(s.rules, r)
		}
	}
	s.rules = append(s.rules, last...)
	p.sets = append(p.sets, s)
	return nil
}

func (p *plan) exclusion(e *exclusionRule, affected []*kind, where string) (r rule, err error) {
	ways := 0
	if e.Dictionary != nil {
		ways++
		r.words, err = p.dictionary(e.Dictionary, where+".dictionary")
	}
	if e.Regex != nil && err == nil {
		ways++
		if r.pattern, err = p.compile(where+".regex", e.Regex.Pattern); err == nil && len(e.Regex.GroupIndexes) > 0 {
			err = rest.Invalid("%s.regex.groupIndexes is not supported: only the regex of a custom infoType has groups.", where)
		}
	}
	if e.ExcludeInfoTypes != nil && err == nil {
		ways++
		r.others, err = p.others(e.ExcludeInfoTypes.InfoTypes, affected, where+".excludeInfoTypes")
	}
	if e.ExcludeByHotword != nil && err == nil {
		ways++
		r, err = p.near(e.ExcludeByHotword.HotwordRegex, e.ExcludeByHotword.Proximity, where+".excludeByHotword")
	}
	if err != nil {
		return r, err
	}
	if ways != 1 {
		return r, rest.Invalid("%s requires one of dictionary, regex, excludeInfoTypes and excludeByHotword.", where)
	}
	r.exclude, r.matching = true, e.MatchingType
	if r.matching == "" || r.matching == "MATCHING_TYPE_RULE_SPECIFIC" {
		return r, rest.Invalid("%s.matchingType must be MATCHING_TYPE_FULL_MATCH, MATCHING_TYPE_PARTIAL_MATCH or MATCHING_TYPE_INVERSE_MATCH: the fourth is only for images.", where)
	}
	if r.hotword != nil && r.matching == "MATCHING_TYPE_INVERSE_MATCH" {
		return r, rest.Invalid("%s: MATCHING_TYPE_INVERSE_MATCH is not supported with excludeByHotword.", where)
	}
	return r, nil
}

func (p *plan) adjustment(a *adjustmentRule, affected []*kind, where string) (r rule, err error) {
	by := a.AdjustByMatchingInfoTypes
	if by == nil || by.MinLikelihood == 0 || by.MatchingType != "MATCHING_TYPE_PARTIAL_MATCH" {
		return r, rest.Invalid("%s requires adjustByMatchingInfoTypes with a minLikelihood and MATCHING_TYPE_PARTIAL_MATCH.", where)
	}
	if r.others, err = p.others(by.InfoTypes, affected, where+".adjustByMatchingInfoTypes"); err != nil {
		return r, err
	}
	r.matching, r.least = by.MatchingType, by.MinLikelihood
	return r, r.adjust(a.LikelihoodAdjustment, where)
}

// others are the infoTypes whose findings a rule uses. One that the caller did
// not ask for is looked for without being reported.
func (p *plan) others(types []infoType, affected []*kind, where string) ([]*kind, error) {
	if len(types) == 0 || len(types) > maxInfoTypes {
		return nil, rest.Invalid("%s.infoTypes must have 1 to %d elements.", where, maxInfoTypes)
	}
	found := []*kind{}
	for _, t := range types {
		k := p.kind(t.Name)
		if k == nil {
			d, err := builtIn(t, where+".infoTypes")
			if err != nil {
				return nil, err
			}
			k = &kind{name: d.name, built: d, least: possible}
			p.kinds = append(p.kinds, k)
		}
		if slices.Contains(affected, k) {
			return nil, rest.Invalid("%s: %s cannot be compared with itself.", where, k.name)
		}
		found = append(found, k)
	}
	return found, nil
}

func (p *plan) dictionary(d *dictionary, where string) (*words, error) {
	if p.dictionaries++; p.dictionaries > maxDictionaries {
		return nil, rest.Invalid("A request can have at most %d dictionaries.", maxDictionaries)
	}
	if d.WordList == nil || len(d.WordList.Words) == 0 {
		return nil, rest.Invalid("%s requires a wordList with words.", where)
	}
	bytes := 0
	for _, phrase := range d.WordList.Words {
		bytes += len(phrase)
	}
	if bytes > maxDictionaryBytes {
		return nil, rest.Invalid("%s.wordList has more than %d bytes.", where, maxDictionaryBytes)
	}
	w := &words{next: map[step]int{}, ends: []bool{false}}
	for _, phrase := range d.WordList.Words {
		if !w.add(phrase) {
			return nil, rest.Invalid("%s.wordList: a phrase must have at least 2 letters or digits and at most %d parts.", where, maxPhraseParts)
		}
	}
	return w, nil
}
