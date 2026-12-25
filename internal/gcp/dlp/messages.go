package dlp

import (
	"encoding/json"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// notServed completes the refusal of a member that no message here has.
const notServed = "the simulator does not serve this part of Sensitive Data Protection. /_simulator/docs/gcp-sensitive-data-protection.html says what it serves."

// likelihood is the enum of the API. Its numbers are in order.
type likelihood int

const (
	veryUnlikely likelihood = iota + 1
	unlikely
	possible
	likely
	veryLikely
)

var likelihoods = []string{"LIKELIHOOD_UNSPECIFIED", "VERY_UNLIKELY", "UNLIKELY", "POSSIBLE", "LIKELY", "VERY_LIKELY"}

func (l likelihood) MarshalJSON() ([]byte, error) { return json.Marshal(likelihoods[l]) }

func (l *likelihood) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "A likelihood", likelihoods)
	for i, known := range likelihoods {
		if known == name {
			*l = likelihood(i)
		}
	}
	return err
}

// enum is the name of an enum value, empty for the unspecified one.
type enum[N interface{ names() []string }] string

func (e *enum[N]) UnmarshalJSON(raw []byte) error {
	var of N
	names := of.names()
	name, err := rest.Enum(raw, "This enum value", names)
	if name == names[0] {
		name = ""
	}
	*e = enum[N](name)
	return err
}

type (
	matchingTypes  struct{}
	exclusionTypes struct{}
	byteTypes      struct{}
	weekdays       struct{}
	commonChars    struct{}
	timeParts      struct{}
	logical        struct{}
	relational     struct{}
)

func (matchingTypes) names() []string {
	return []string{"MATCHING_TYPE_UNSPECIFIED", "MATCHING_TYPE_FULL_MATCH", "MATCHING_TYPE_PARTIAL_MATCH", "MATCHING_TYPE_INVERSE_MATCH", "MATCHING_TYPE_RULE_SPECIFIC"}
}
func (exclusionTypes) names() []string {
	return []string{"EXCLUSION_TYPE_UNSPECIFIED", "EXCLUSION_TYPE_EXCLUDE"}
}
func (byteTypes) names() []string {
	return []string{"BYTES_TYPE_UNSPECIFIED", "", "", "", "", "TEXT_UTF8"} // the others are files, which are not read
}
func (weekdays) names() []string {
	return []string{"DAY_OF_WEEK_UNSPECIFIED", "MONDAY", "TUESDAY", "WEDNESDAY", "THURSDAY", "FRIDAY", "SATURDAY", "SUNDAY"}
}
func (commonChars) names() []string {
	return []string{"COMMON_CHARS_TO_IGNORE_UNSPECIFIED", "NUMERIC", "ALPHA_UPPER_CASE", "ALPHA_LOWER_CASE", "PUNCTUATION", "WHITESPACE"}
}
func (timeParts) names() []string {
	return []string{"TIME_PART_UNSPECIFIED", "YEAR", "MONTH", "DAY_OF_MONTH", "DAY_OF_WEEK", "WEEK_OF_YEAR", "HOUR_OF_DAY"}
}
func (logical) names() []string { return []string{"LOGICAL_OPERATOR_UNSPECIFIED", "AND"} }
func (relational) names() []string {
	return []string{"RELATIONAL_OPERATOR_UNSPECIFIED", "EQUAL_TO", "NOT_EQUAL_TO", "GREATER_THAN", "LESS_THAN", "GREATER_THAN_OR_EQUALS", "LESS_THAN_OR_EQUALS", "EXISTS"}
}

type (
	empty struct{}

	infoType struct {
		Name    string `json:"name,omitempty"`
		Version string `json:"version,omitempty"`
	}
	fieldID struct {
		Name string `json:"name,omitempty"`
	}

	inspectConfig struct {
		InfoTypes                []infoType           `json:"infoTypes,omitempty"`
		MinLikelihood            likelihood           `json:"minLikelihood,omitempty"`
		MinLikelihoodPerInfoType []infoTypeLikelihood `json:"minLikelihoodPerInfoType,omitempty"`
		Limits                   *findingLimits       `json:"limits,omitempty"`
		IncludeQuote             bool                 `json:"includeQuote,omitempty"`
		ExcludeInfoTypes         bool                 `json:"excludeInfoTypes,omitempty"`
		CustomInfoTypes          []customInfoType     `json:"customInfoTypes,omitempty"`
		RuleSet                  []inspectionRuleSet  `json:"ruleSet,omitempty"`
	}
	infoTypeLikelihood struct {
		InfoType      infoType   `json:"infoType"`
		MinLikelihood likelihood `json:"minLikelihood"`
	}
	findingLimits struct {
		MaxFindingsPerItem     int32           `json:"maxFindingsPerItem,omitempty"`
		MaxFindingsPerRequest  int32           `json:"maxFindingsPerRequest,omitempty"`
		MaxFindingsPerInfoType []infoTypeLimit `json:"maxFindingsPerInfoType,omitempty"`
	}
	infoTypeLimit struct {
		InfoType    infoType `json:"infoType"`
		MaxFindings int32    `json:"maxFindings"`
	}
	customInfoType struct {
		InfoType       infoType             `json:"infoType"`
		Likelihood     likelihood           `json:"likelihood,omitempty"`
		Dictionary     *dictionary          `json:"dictionary,omitempty"`
		Regex          *regex               `json:"regex,omitempty"`
		SurrogateType  *empty               `json:"surrogateType,omitempty"`
		DetectionRules []detectionRule      `json:"detectionRules,omitempty"`
		ExclusionType  enum[exclusionTypes] `json:"exclusionType,omitempty"`
	}
	dictionary struct {
		WordList *wordList `json:"wordList,omitempty"`
	}
	wordList struct {
		Words []string `json:"words,omitempty"`
	}
	regex struct {
		Pattern      string  `json:"pattern,omitempty"`
		GroupIndexes []int32 `json:"groupIndexes,omitempty"`
	}
	detectionRule struct {
		HotwordRule *hotwordRule `json:"hotwordRule,omitempty"`
	}
	hotwordRule struct {
		HotwordRegex         *regex                `json:"hotwordRegex,omitempty"`
		Proximity            *proximity            `json:"proximity,omitempty"`
		LikelihoodAdjustment *likelihoodAdjustment `json:"likelihoodAdjustment,omitempty"`
	}
	proximity struct {
		WindowBefore int32 `json:"windowBefore,omitempty"`
		WindowAfter  int32 `json:"windowAfter,omitempty"`
	}
	likelihoodAdjustment struct {
		FixedLikelihood    likelihood `json:"fixedLikelihood,omitempty"`
		RelativeLikelihood int32      `json:"relativeLikelihood,omitempty"`
	}
	inspectionRuleSet struct {
		InfoTypes []infoType       `json:"infoTypes,omitempty"`
		Rules     []inspectionRule `json:"rules,omitempty"`
	}
	inspectionRule struct {
		HotwordRule    *hotwordRule    `json:"hotwordRule,omitempty"`
		ExclusionRule  *exclusionRule  `json:"exclusionRule,omitempty"`
		AdjustmentRule *adjustmentRule `json:"adjustmentRule,omitempty"`
	}
	exclusionRule struct {
		Dictionary       *dictionary         `json:"dictionary,omitempty"`
		Regex            *regex              `json:"regex,omitempty"`
		ExcludeInfoTypes *excludeInfoTypes   `json:"excludeInfoTypes,omitempty"`
		ExcludeByHotword *excludeByHotword   `json:"excludeByHotword,omitempty"`
		MatchingType     enum[matchingTypes] `json:"matchingType,omitempty"`
	}
	excludeInfoTypes struct {
		InfoTypes []infoType `json:"infoTypes,omitempty"`
	}
	excludeByHotword struct {
		HotwordRegex *regex     `json:"hotwordRegex,omitempty"`
		Proximity    *proximity `json:"proximity,omitempty"`
	}
	adjustmentRule struct {
		AdjustByMatchingInfoTypes *adjustByMatchingInfoTypes `json:"adjustByMatchingInfoTypes,omitempty"`
		LikelihoodAdjustment      *likelihoodAdjustment      `json:"likelihoodAdjustment,omitempty"`
	}
	adjustByMatchingInfoTypes struct {
		InfoTypes     []infoType          `json:"infoTypes,omitempty"`
		MinLikelihood likelihood          `json:"minLikelihood,omitempty"`
		MatchingType  enum[matchingTypes] `json:"matchingType,omitempty"`
	}

	contentItem struct {
		Value    *string   `json:"value,omitempty"`
		Table    *table    `json:"table,omitempty"`
		ByteItem *byteItem `json:"byteItem,omitempty"`
	}
	byteItem struct {
		Type enum[byteTypes] `json:"type,omitempty"`
		Data rest.Bytes      `json:"data,omitempty"`
	}
	table struct {
		Headers []fieldID `json:"headers,omitempty"`
		Rows    []row     `json:"rows,omitempty"`
	}
	row struct {
		Values []value `json:"values,omitempty"`
	}

	deidentifyConfig struct {
		InfoTypeTransformations     *infoTypeTransformations     `json:"infoTypeTransformations,omitempty"`
		RecordTransformations       *recordTransformations       `json:"recordTransformations,omitempty"`
		TransformationErrorHandling *transformationErrorHandling `json:"transformationErrorHandling,omitempty"`
	}
	infoTypeTransformations struct {
		Transformations []infoTypeTransformation `json:"transformations,omitempty"`
	}
	infoTypeTransformation struct {
		InfoTypes               []infoType `json:"infoTypes,omitempty"`
		PrimitiveTransformation *primitive `json:"primitiveTransformation,omitempty"`
	}
	recordTransformations struct {
		FieldTransformations []fieldTransformation `json:"fieldTransformations,omitempty"`
		RecordSuppressions   []recordSuppression   `json:"recordSuppressions,omitempty"`
	}
	fieldTransformation struct {
		Fields                  []fieldID                `json:"fields,omitempty"`
		Condition               *recordCondition         `json:"condition,omitempty"`
		PrimitiveTransformation *primitive               `json:"primitiveTransformation,omitempty"`
		InfoTypeTransformations *infoTypeTransformations `json:"infoTypeTransformations,omitempty"`
	}
	recordSuppression struct {
		Condition *recordCondition `json:"condition,omitempty"`
	}
	recordCondition struct {
		Expressions *expressions `json:"expressions,omitempty"`
	}
	expressions struct {
		LogicalOperator enum[logical] `json:"logicalOperator,omitempty"`
		Conditions      *conditions   `json:"conditions,omitempty"`
	}
	conditions struct {
		Conditions []condition `json:"conditions,omitempty"`
	}
	condition struct {
		Field    fieldID          `json:"field"`
		Operator enum[relational] `json:"operator,omitempty"`
		Value    *value           `json:"value,omitempty"`
	}
	transformationErrorHandling struct {
		ThrowError         *empty `json:"throwError,omitempty"`
		LeaveUntransformed *empty `json:"leaveUntransformed,omitempty"`
	}

	primitive struct {
		ReplaceConfig             *replaceConfig            `json:"replaceConfig,omitempty"`
		RedactConfig              *empty                    `json:"redactConfig,omitempty"`
		CharacterMaskConfig       *characterMaskConfig      `json:"characterMaskConfig,omitempty"`
		CryptoHashConfig          *cryptoHashConfig         `json:"cryptoHashConfig,omitempty"`
		CryptoDeterministicConfig *deterministicConfig      `json:"cryptoDeterministicConfig,omitempty"`
		DateShiftConfig           *dateShiftConfig          `json:"dateShiftConfig,omitempty"`
		TimePartConfig            *timePartConfig           `json:"timePartConfig,omitempty"`
		FixedSizeBucketingConfig  *fixedSizeBucketingConfig `json:"fixedSizeBucketingConfig,omitempty"`
		BucketingConfig           *bucketingConfig          `json:"bucketingConfig,omitempty"`
		ReplaceWithInfoTypeConfig *empty                    `json:"replaceWithInfoTypeConfig,omitempty"`
		ReplaceDictionaryConfig   *dictionary               `json:"replaceDictionaryConfig,omitempty"`
		// Only to say why it is refused.
		CryptoReplaceFfxFpeConfig json.RawMessage `json:"cryptoReplaceFfxFpeConfig,omitempty"`
	}
	replaceConfig struct {
		NewValue *value `json:"newValue,omitempty"`
	}
	characterMaskConfig struct {
		MaskingCharacter   string          `json:"maskingCharacter,omitempty"`
		NumberToMask       int32           `json:"numberToMask,omitempty"`
		ReverseOrder       bool            `json:"reverseOrder,omitempty"`
		CharactersToIgnore []charsToIgnore `json:"charactersToIgnore,omitempty"`
	}
	charsToIgnore struct {
		CharactersToSkip         string            `json:"charactersToSkip,omitempty"`
		CommonCharactersToIgnore enum[commonChars] `json:"commonCharactersToIgnore,omitempty"`
	}
	cryptoKey struct {
		Transient *transientKey `json:"transient,omitempty"`
		Unwrapped *unwrappedKey `json:"unwrapped,omitempty"`
		// Only to say why it is refused.
		KmsWrapped json.RawMessage `json:"kmsWrapped,omitempty"`
	}
	transientKey struct {
		Name string `json:"name,omitempty"`
	}
	unwrappedKey struct {
		Key rest.Bytes `json:"key,omitempty"`
	}
	cryptoHashConfig struct {
		CryptoKey *cryptoKey `json:"cryptoKey,omitempty"`
	}
	deterministicConfig struct {
		CryptoKey         *cryptoKey `json:"cryptoKey,omitempty"`
		SurrogateInfoType *infoType  `json:"surrogateInfoType,omitempty"`
		Context           *fieldID   `json:"context,omitempty"`
	}
	dateShiftConfig struct {
		UpperBoundDays int32      `json:"upperBoundDays,omitempty"`
		LowerBoundDays int32      `json:"lowerBoundDays,omitempty"`
		Context        *fieldID   `json:"context,omitempty"`
		CryptoKey      *cryptoKey `json:"cryptoKey,omitempty"`
	}
	timePartConfig struct {
		PartToExtract enum[timeParts] `json:"partToExtract,omitempty"`
	}
	fixedSizeBucketingConfig struct {
		LowerBound *value  `json:"lowerBound,omitempty"`
		UpperBound *value  `json:"upperBound,omitempty"`
		BucketSize float64 `json:"bucketSize,omitempty"`
	}
	bucketingConfig struct {
		Buckets []bucket `json:"buckets,omitempty"`
	}
	bucket struct {
		Min              *value `json:"min,omitempty"`
		Max              *value `json:"max,omitempty"`
		ReplacementValue *value `json:"replacementValue,omitempty"`
	}
)
