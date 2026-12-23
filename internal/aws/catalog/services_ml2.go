package catalog

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Reviewed bounded specifications for four more machine learning services:
// Amazon Forecast, Amazon Fraud Detector, Amazon Personalize and Amazon
// CodeGuru Profiler. Stored configuration is bound here; what a service
// computes from it is in its own file (forecast_import.go and
// forecast_baseline.go for Amazon Forecast).

// ml2RefuseNonEmpty refuses a list member that would reference or hold data
// the stored model cannot resolve, and drops it when it is empty.
func ml2RefuseNonEmpty(input map[string]any, code, message string, members ...string) error {
	for _, member := range members {
		if values, ok := input[member].([]any); ok {
			if len(values) > 0 {
				return Failure(code, message)
			}
			delete(input, member)
		}
	}
	return nil
}

// ml2ReservedTagKeys refuses the aws: key prefix the Forecast tagging
// documentation reserves, in any letter case.
func ml2ReservedTagKeys(input map[string]any, member, keyMember, code string) error {
	tags, _ := input[member].([]any)
	for _, tag := range tags {
		pair, _ := tag.(map[string]any)
		if key, _ := pair[keyMember].(string); strings.HasPrefix(strings.ToLower(key), "aws:") {
			return Failure(code, "Tag keys must not start with aws:, which is reserved.")
		}
	}
	return nil
}

var (
	forecastFrequency = regexp.MustCompile(`^([1-9][0-9]?)?(Y|M|W|D|H|min)$`)
	// forecastFrequencyMax are the documented valid values of each unit.
	forecastFrequencyMax = map[string]int{"min": 59, "H": 23, "D": 6, "W": 4, "M": 11, "Y": 1}
)

// forecast serves datasets, dataset groups, dataset import jobs that read a
// CSV object from the local S3 store, and predictors and forecasts computed
// from the imported data by the simulator's own baseline (forecastAlgorithm).
var forecast = &Service{
	Model: "forecast", Title: "Amazon Forecast", IAMPrefix: "forecast", Issues: []int{169},
	Resources: []*Resource{
		{Kind: "dataset", Shape: "DescribeDatasetResponse", Summary: "DatasetSummary", ID: "name",
			ARN:       "arn:{partition}:forecast:{region}:{account}:dataset/{name}",
			ARNMember: "DatasetArn", NameMember: "DatasetName", Unique: true, Limit: 1500, TagOnCreate: "TagResource",
			Generate: map[string]any{"Status": "ACTIVE", "CreationTime": "$now", "LastModificationTime": "$now"}},
		{Kind: "datasetGroup", Shape: "DescribeDatasetGroupResponse", Summary: "DatasetGroupSummary", ID: "name",
			ARN:       "arn:{partition}:forecast:{region}:{account}:dataset-group/{name}",
			ARNMember: "DatasetGroupArn", NameMember: "DatasetGroupName", Unique: true, Limit: 500, TagOnCreate: "TagResource",
			CheckCreate: forecastCheckGroupCreate, InUse: "ResourceInUseException",
			Generate: map[string]any{"Status": "ACTIVE", "CreationTime": "$now", "LastModificationTime": "$now"}},
		{Kind: "predictor", Shape: "DescribePredictorResponse", Summary: "PredictorSummary", ID: "name",
			ARN:       "arn:{partition}:forecast:{region}:{account}:predictor/{name}",
			ARNMember: "PredictorArn", NameMember: "PredictorName", Unique: true, Limit: 500, TagOnCreate: "TagResource",
			Refs: map[string]string{"InputDataConfig.DatasetGroupArn": "datasetGroup"}, CheckRef: forecastSameRegion, InUse: "ResourceInUseException",
			Generate: map[string]any{"Status": "ACTIVE", "CreationTime": "$now", "LastModificationTime": "$now",
				"ForecastTypes": []any{"0.1", "0.5", "0.9"}, "PerformAutoML": false, "PerformHPO": false, "IsAutoPredictor": false}},
		{Kind: "forecast", Shape: "DescribeForecastResponse", Summary: "ForecastSummary", ID: "name",
			ARN:       "arn:{partition}:forecast:{region}:{account}:forecast/{name}",
			ARNMember: "ForecastArn", NameMember: "ForecastName", Unique: true, Limit: 100, TagOnCreate: "TagResource",
			Refs: map[string]string{"PredictorArn": "predictor"}, CheckRef: forecastSameRegion,
			Generate: map[string]any{"Status": "ACTIVE", "CreationTime": "$now", "LastModificationTime": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateDataset", Kind: Create, Resource: "dataset", Check: forecastDataset},
		{Name: "DescribeDataset", Kind: Read, Resource: "dataset", Lookup: "DatasetArn"},
		{Name: "ListDatasets", Kind: List, Resource: "dataset"},
		{Name: "DeleteDataset", Kind: Delete, Resource: "dataset", Lookup: "DatasetArn", CheckDelete: forecastDatasetInUse},
		{Name: "CreateDatasetGroup", Kind: Create, Resource: "datasetGroup", Check: forecastDatasetGroup},
		{Name: "DescribeDatasetGroup", Kind: Read, Resource: "datasetGroup", Lookup: "DatasetGroupArn"},
		{Name: "ListDatasetGroups", Kind: List, Resource: "datasetGroup"},
		{Name: "UpdateDatasetGroup", Kind: Native, Handle: forecastUpdateDatasetGroup},
		{Name: "DeleteDatasetGroup", Kind: Delete, Resource: "datasetGroup", Lookup: "DatasetGroupArn"},
		{Name: "CreateDatasetImportJob", Kind: Native, Handle: forecastCreateDatasetImportJob},
		{Name: "DescribeDatasetImportJob", Kind: Native, Handle: forecastDescribeDatasetImportJob},
		{Name: "ListDatasetImportJobs", Kind: Native, Handle: forecastList("datasetImportJob", "DatasetImportJobs", "DatasetArn", "Status")},
		{Name: "DeleteDatasetImportJob", Kind: Native, Handle: forecastDeleteDatasetImportJob},
		{Name: "CreatePredictor", Kind: Create, Resource: "predictor", Check: forecastPredictorInput, Fixed: map[string]any{"AlgorithmArn": forecastAlgorithm},
			AuthorizeResource: forecastSource("InputDataConfig.DatasetGroupArn"), Record: forecastTrain},
		{Name: "DescribePredictor", Kind: Read, Resource: "predictor", Lookup: "PredictorArn"},
		{Name: "ListPredictors", Kind: List, Resource: "predictor", Handle: forecastList("predictor", "Predictors", "DatasetGroupArn", "Status"), Described: true},
		{Name: "DeletePredictor", Kind: Delete, Resource: "predictor", Lookup: "PredictorArn"},
		{Name: "CreateForecast", Kind: Create, Resource: "forecast", Check: forecastForecastInput, AuthorizeResource: forecastSource("PredictorArn"), Record: forecastGenerate},
		{Name: "DescribeForecast", Kind: Read, Resource: "forecast", Lookup: "ForecastArn"},
		{Name: "ListForecasts", Kind: List, Resource: "forecast", Handle: forecastList("forecast", "Forecasts", "DatasetGroupArn", "PredictorArn", "Status"), Described: true},
		{Name: "DeleteForecast", Kind: Delete, Resource: "forecast", Lookup: "ForecastArn"},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn", Check: forecastTagResource},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn", Check: forecastUntagResource},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Amazon Forecast is no longer available to new customers (notice on the Amazon Forecast Developer Guide pages); existing customers can continue to use it, and the simulator serves it as for an existing customer. Datasets, dataset groups, dataset import jobs, predictors and forecasts are served; QueryForecast belongs to the separate forecastquery service. The simulator has none of the Amazon Forecast algorithms (ETS, ARIMA, Prophet, NPTS, DeepAR+, CNN-QR). CreatePredictor accepts one AlgorithmArn, " + forecastAlgorithm + ", a baseline this simulator defines, and refuses every other one, PerformAutoML and PerformHPO with InvalidInputException. CreateAutoPredictor and every other auto predictor, explainability, monitor, what-if and export operation, StopResource, ResumeResource, GetAccuracyMetrics and DeleteResourceTree return UnknownOperationException with HTTP 501.",
		"The simulator's baseline, which is not an Amazon Forecast algorithm: CreatePredictor reads the imported target time series; a record replaces an earlier one with the same item, dimensions and timestamp. It sums the target values per item and forecast period (dimensions are summed), sets missing values and periods without a record up to the dataset's last period to 0, and keeps the result. Periods start at the documented default time boundaries: the minute, the hour, midnight, Monday, the first of the month, January 1. For each step of the horizon CreateForecast takes as sample the item's values at the same position of the season (a day for min and H, 7 days for D, 52 weeks for W, 12 months for M, none for Y), or all its values when it has less than two seasons. mean is the average of the sample and a quantile is the smallest sample value that at least that share of the sample does not exceed.",
		"CreatePredictor needs a dataset group with exactly one dataset, the target time series: a group that also holds related data or item metadata is refused, because the baseline would not use it. The dataset needs the item, timestamp and target attributes of its domain, any other attribute must be a string, and its data must have been imported by a release that keeps the values (else import again with ImportMode FULL). ForecastFrequency is D, W, Y or a count of min, H or M that divides an hour, a day or a year, and not finer than the dataset's DataFrequency. ForecastHorizon is at most 500 and at most one third of the dataset's periods. ForecastTypes holds up to five distinct values, mean or 0.01 to 0.99 (0.1, 0.5 and 0.9 when omitted; a forecast takes its predictor's). Every other member (ForecastDimensions, Featurizations, SupplementaryFeatures, TrainingParameters, EvaluationParameters, HPOConfig, OptimizationMetric, AutoMLOverrideStrategy, EncryptionConfig, TimeSeriesSelector) is refused. All these refusals are InvalidInputException.",
		"CreatePredictor and CreateForecast finish inside the request: the result is ACTIVE at once, and what cannot be computed is refused and stores nothing instead of becoming CREATE_FAILED. A predictor keeps the data it was trained on; later imports change only predictors created afterwards. Deleting a dataset group with predictors or a predictor with forecasts answers ResourceInUseException. IAM: CreatePredictor is authorized on the dataset group, CreateForecast on the predictor, both also as forecast:TagResource on the new resource when Tags are given, Describe and Delete on the resource, the lists on *. The lists take the documented filters (DatasetGroupArn and Status, for forecasts also PredictorArn). Simulator bounds: 100,000 periods per predictor, 100,000 values per forecast, 8 MiB of imported data per target dataset (a job beyond it fails) and 64 MiB of imported data, predictors and forecasts together (LimitExceededException).",
		"CreateDatasetImportJob reads one CSV object (Path s3://bucket/key, at most 1 MiB, a simulator bound) from the local S3 store in the request's transaction, through the RoleArn: the caller must be allowed forecast:CreateDatasetImportJob on the job, iam:PassRole on the role and, when Tags are given, forecast:TagResource; the role must be in the account (InvalidInputException otherwise), trust forecast.amazonaws.com and be allowed s3:GetObject on the object. Every row must have one field per schema attribute in schema order, without a header; integer and float fields must parse (a missing value counts in CountNull, NaN in CountNan), other fields must be non-empty, timestamps must match TimestampFormat (yyyy-MM-dd for Y, M, W and D data, else yyyy-MM-dd HH:mm:ss, the documented default) and no field may hold a control character. A job that cannot read or use the data is stored CREATE_FAILED with a Message and changes nothing else; otherwise it is ACTIVE at once with FieldStatistics computed from the object (Min, Max, Avg and the population Stddev only for numeric fields) and DataSize, the dataset's imported bytes in decimal gigabytes, which ImportMode FULL replaces and INCREMENTAL adds to. These statistics definitions are the simulator's own. The imported objects of TARGET_TIME_SERIES datasets are kept for CreatePredictor; of other datasets only the statistics are.",
		"CreateDatasetImportJob refuses with InvalidInputException what the simulator does not implement: a bucket or folder Path, KMSKeyArn, TimeZone, GeolocationFormat, UseGeolocationForTimeZone, Format PARQUET and any other TimestampFormat; a schema with a geolocation attribute fails the job. Job names are unique per dataset (ResourceAlreadyExistsException) and a Region holds at most 1,000 import jobs (LimitExceededException), the documented quota. ListDatasetImportJobs lists in creation order, takes the documented DatasetArn and Status filters with IS and IS_NOT, MaxResults 1-100 (100 when omitted, a simulator choice) and a NextToken (InvalidNextTokenException for one it did not issue). Deleting a dataset that has import jobs answers ResourceInUseException; DeleteDatasetImportJob removes only the job.",
		"A dataset group holds at most three datasets, one of each dataset type, whose Domain equals the group's (the quotas page and the Dataset Groups section of the Importing Datasets page): CreateDatasetGroup and UpdateDatasetGroup answer ResourceNotFoundException for a dataset that does not exist in the Region and InvalidInputException otherwise; UpdateDatasetGroup is authorized on the group and on every named dataset. Deleting a dataset does not update groups that hold it, as documented.",
		"A dataset is stored as given: the Domain and DatasetType combination and the fields the schema must contain for them are not checked. EncryptionConfig is refused because the simulator stores no encrypted data. DataFrequency is required for RELATED_TIME_SERIES datasets and follows the CreateDataset API reference text: an integer followed by min, H, D, W, M or Y within the range of that unit (min 1-59, H 1-23, D 1-6, W 1-4, M 1-11, Y 1), or one of the bare units Y, M, W, D and H the model lists. The published pattern admits only those bare units and five minute values, so it is replaced by this rule, and the shared Arn pattern, which no IAM role ARN can match, is replaced by an IAM role pattern for RoleArn and dropped for filter values.",
		"Names are unique per Region. Quotas from the Amazon Forecast quotas page: 1,500 datasets, 500 dataset groups, 500 predictors and 100 forecasts per Region. Creating a dataset or dataset group with Tags is also authorized as forecast:TagResource on the new resource. Tags follow the documented rules that keys must not start with aws: (any letter case) and that a resource holds at most 50; the length limits and character patterns come from the official shapes. TagResource and UntagResource refuse keys with the reserved prefix.",
	},
}

func forecastDataset(input map[string]any) error {
	if input["DatasetType"] == "RELATED_TIME_SERIES" {
		if _, ok := input["DataFrequency"]; !ok {
			return Failure("InvalidInputException", "DataFrequency is required for RELATED_TIME_SERIES datasets.")
		}
	}
	if _, ok := input["EncryptionConfig"]; ok {
		return Failure("InvalidInputException", "EncryptionConfig is not supported: the simulator stores no encrypted data and uses no KMS key.")
	}
	if frequency, ok := input["DataFrequency"].(string); ok {
		match := forecastFrequency.FindStringSubmatch(frequency)
		if match == nil || match[1] == "" && match[2] == "min" {
			return Failure("InvalidInputException", "DataFrequency must be an integer followed by min, H, D, W, M or Y, such as 1D or 15min.")
		}
		if count, _ := strconv.Atoi(match[1]); count > forecastFrequencyMax[match[2]] {
			return Failure("InvalidInputException", "DataFrequency "+frequency+" is outside the valid range of its unit: min 1-59, H 1-23, D 1-6, W 1-4, M 1-11, Y 1.")
		}
	}
	return ml2ReservedTagKeys(input, "Tags", "Key", "InvalidInputException")
}

func forecastDatasetGroup(input map[string]any) error {
	return ml2ReservedTagKeys(input, "Tags", "Key", "InvalidInputException")
}

func forecastTagResource(input map[string]any) error {
	return ml2ReservedTagKeys(input, "Tags", "Key", "InvalidInputException")
}

func forecastUntagResource(input map[string]any) error {
	keys, _ := input["TagKeys"].([]any)
	for _, key := range keys {
		if text, _ := key.(string); strings.HasPrefix(strings.ToLower(text), "aws:") {
			return Failure("InvalidInputException", "Tag keys that start with aws: are reserved and cannot be removed.")
		}
	}
	return nil
}

// fraudVariableTypes are the documented valid values of a variable type.
var fraudVariableTypes = []string{"AUTH_CODE", "AVS", "BILLING_ADDRESS_L1", "BILLING_ADDRESS_L2", "BILLING_CITY", "BILLING_COUNTRY",
	"BILLING_NAME", "BILLING_PHONE", "BILLING_STATE", "BILLING_ZIP", "CARD_BIN", "CATEGORICAL", "CURRENCY_CODE", "EMAIL_ADDRESS",
	"FINGERPRINT", "FRAUD_LABEL", "FREE_FORM_TEXT", "IP_ADDRESS", "NUMERIC", "ORDER_ID", "PAYMENT_TYPE", "PHONE_NUMBER", "PRICE",
	"PRODUCT_CATEGORY", "SHIPPING_ADDRESS_L1", "SHIPPING_ADDRESS_L2", "SHIPPING_CITY", "SHIPPING_COUNTRY", "SHIPPING_NAME",
	"SHIPPING_PHONE", "SHIPPING_STATE", "SHIPPING_ZIP", "USERAGENT"}

// fraudNamed describes the three Put resources that carry only a name and a
// description; each is written with a Put and read with a Get by name.
func fraudNamed(kind, shape, path string) *Resource {
	return &Resource{Kind: kind, Shape: shape, ID: "name", ARN: "arn:{partition}:frauddetector:{region}:{account}:" + path + "/{name}",
		ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
		Generate: map[string]any{"createdTime": "$now", "lastUpdatedTime": "$now"}}
}

// fraudQuota sets the documented per-Region quota of a resource kind.
func fraudQuota(res *Resource, limit int) *Resource {
	res.Limit = limit
	return res
}

// fraudDetector serves entity types, labels, outcomes, variables, list
// metadata, event types, detectors, rules, detector versions and model
// metadata, and evaluates rules locally. Everything that is trained or that
// stores events stays unbound.
var fraudDetector = &Service{
	Model: "frauddetector", Title: "Amazon Fraud Detector", IAMPrefix: "frauddetector", Issues: []int{170},
	Resources: []*Resource{
		fraudNamed("entityType", "EntityType", "entity-type"),
		fraudNamed("label", "Label", "label"),
		fraudQuota(fraudNamed("outcome", "Outcome", "outcome"), 5000),
		{Kind: "variable", Shape: "Variable", ID: "name", ARN: "arn:{partition}:frauddetector:{region}:{account}:variable/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 5000,
			Generate: map[string]any{"createdTime": "$now", "lastUpdatedTime": "$now"}},
		{Kind: "list", Shape: "AllowDenyList", ID: "name", ARN: "arn:{partition}:frauddetector:{region}:{account}:list/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 100,
			Generate: map[string]any{"createdTime": "$now", "updatedTime": "$now"}},
		// Event types and detectors are written by native handlers; the generic
		// list and delete operations serve the rows those handlers store.
		{Kind: fraudEventTypeKind, Shape: "EventType", ID: "name", ARN: "arn:{partition}:frauddetector:{region}:{account}:event-type/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true},
		{Kind: fraudDetectorKind, Shape: "Detector", ID: "name", ARN: "arn:{partition}:frauddetector:{region}:{account}:detector/{name}",
			ARNMember: "arn", NameMember: "detectorId", Unique: true},
	},
	Ops: []Op{
		{Name: "PutEntityType", Kind: Put, Resource: "entityType", Lookup: "name", Touch: []string{"lastUpdatedTime"}, Check: fraudReservedTags},
		{Name: "GetEntityTypes", Kind: List, Resource: "entityType", Names: "name"},
		{Name: "DeleteEntityType", Kind: Delete, Resource: "entityType", Lookup: "name", By: "id",
			CheckInUse: fraudNamedInUse(fraudEventTypeKind, "event type", "entityTypes", "entity type")},
		{Name: "PutLabel", Kind: Put, Resource: "label", Lookup: "name", Touch: []string{"lastUpdatedTime"}, Check: fraudReservedTags},
		{Name: "GetLabels", Kind: List, Resource: "label", Names: "name"},
		{Name: "DeleteLabel", Kind: Delete, Resource: "label", Lookup: "name", By: "id",
			CheckInUse: fraudNamedInUse(fraudEventTypeKind, "event type", "labels", "label")},
		{Name: "PutOutcome", Kind: Put, Resource: "outcome", Lookup: "name", Touch: []string{"lastUpdatedTime"}, Check: fraudReservedTags},
		{Name: "GetOutcomes", Kind: List, Resource: "outcome", Names: "name"},
		{Name: "DeleteOutcome", Kind: Delete, Resource: "outcome", Lookup: "name", By: "id",
			CheckInUse: fraudNamedInUse(fraudRuleKind, "rule version", "outcomes", "outcome")},
		{Name: "CreateVariable", Kind: Create, Resource: "variable", Check: fraudVariable},
		{Name: "UpdateVariable", Kind: Update, Resource: "variable", Lookup: "name", Fields: []string{"defaultValue", "description", "variableType"},
			Touch: []string{"lastUpdatedTime"}, Check: fraudVariable, Merged: fraudMergedVariable},
		{Name: "GetVariables", Kind: List, Resource: "variable", Names: "name"},
		{Name: "DeleteVariable", Kind: Delete, Resource: "variable", Lookup: "name", By: "id",
			CheckInUse: fraudNamedInUse(fraudEventTypeKind, "event type", "eventVariables", "variable")},
		{Name: "PutEventType", Kind: Native, Handle: fraudPutEventType, Check: fraudEventTypeInput},
		{Name: "GetEventTypes", Kind: List, Resource: fraudEventTypeKind, Names: "name"},
		{Name: "DeleteEventType", Kind: Delete, Resource: fraudEventTypeKind, Lookup: "name", By: "id", CheckInUse: fraudEventTypeUsed},
		{Name: "PutDetector", Kind: Native, Handle: fraudPutDetector, Check: fraudReservedTags},
		{Name: "GetDetectors", Kind: List, Resource: fraudDetectorKind, Names: "detectorId"},
		{Name: "DescribeDetector", Kind: Native, Handle: fraudDescribeDetector},
		{Name: "DeleteDetector", Kind: Delete, Resource: fraudDetectorKind, Lookup: "detectorId", By: "id", CheckInUse: fraudDetectorUsed},
		{Name: "CreateRule", Kind: Native, Handle: fraudCreateRule, Check: fraudRuleInput},
		{Name: "GetRules", Kind: Native, Handle: fraudGetRules, Check: fraudGetRulesInput},
		{Name: "UpdateRuleMetadata", Kind: Native, Handle: fraudUpdateRuleMetadata},
		{Name: "UpdateRuleVersion", Kind: Native, Handle: fraudUpdateRuleVersion, Check: fraudRuleInput},
		{Name: "DeleteRule", Kind: Native, Handle: fraudDeleteRule},
		{Name: "CreateDetectorVersion", Kind: Native, Handle: fraudCreateDetectorVersion, Check: fraudVersionInput},
		{Name: "GetDetectorVersion", Kind: Native, Handle: fraudGetDetectorVersion},
		{Name: "UpdateDetectorVersion", Kind: Native, Handle: fraudUpdateDetectorVersion, Check: fraudVersionInput},
		{Name: "UpdateDetectorVersionMetadata", Kind: Native, Handle: fraudUpdateDetectorVersionMetadata},
		{Name: "UpdateDetectorVersionStatus", Kind: Native, Handle: fraudUpdateDetectorVersionStatus, Check: fraudStatusInput},
		{Name: "DeleteDetectorVersion", Kind: Native, Handle: fraudDeleteDetectorVersion},
		{Name: "CreateModel", Kind: Native, Handle: fraudCreateModel, Check: fraudModelInput},
		{Name: "GetModels", Kind: Native, Handle: fraudGetModels, Check: fraudModelInput},
		{Name: "UpdateModel", Kind: Native, Handle: fraudUpdateModel},
		{Name: "DeleteModel", Kind: Native, Handle: fraudDeleteModel},
		{Name: "GetEventPrediction", Kind: Native, Handle: fraudGetEventPrediction, Check: fraudPredictionInput},
		{Name: "CreateList", Kind: Create, Resource: "list", Check: fraudList},
		{Name: "UpdateList", Kind: Update, Resource: "list", Lookup: "name", Fields: []string{"description"}, Touch: []string{"updatedTime"}, Check: fraudList},
		{Name: "GetListsMetadata", Kind: List, Resource: "list", Names: "name"},
		{Name: "DeleteList", Kind: Delete, Resource: "list", Lookup: "name"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceARN", Check: fraudReservedTags},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceARN"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceARN"},
	},
	Bounds: []string{
		"Amazon Fraud Detector stopped accepting new customers on November 7, 2025 (\"Amazon Fraud Detector availability change\" in the user guide); the simulator behaves like the account of an existing customer. AWS lists endpoints in us-east-1, us-east-2, us-west-2, ap-southeast-1, ap-southeast-2 and eu-west-1; the simulator serves the service in each of its own Regions, including ap-northeast-1 where AWS has no endpoint, and keeps every Region's resources apart.",
		"Entity types, labels, outcomes, variables, list metadata, event types, detectors, rule versions, detector versions and models are stored records, and GetEventPrediction evaluates the rules of one detector version locally. Nothing is trained and no event is stored: model versions, external (SageMaker) models, SendEvent, GetEvent, DeleteEvent, UpdateEventLabel, event statistics, batch import and prediction jobs, GetEventPredictionMetadata, ListEventPredictions, BatchCreateVariable, BatchGetVariable, GetListElements and the KMS encryption key are not bound and return UnknownOperationException with HTTP 501.",
		"PutEventType creates an event type or replaces the members it sends; its variables, labels and entity types must exist, eventVariables and entityTypes need at least one entry, and a name may appear once per list (the simulator refuses a repeated name). The user guide states that variables and labels cannot be removed from an event type, so a PutEventType that leaves one out fails with ValidationException. eventIngestion must be sent as DISABLED, because AWS stores the events of GetEventPrediction unless ingestion is disabled and the simulator stores none; eventOrchestration.eventBridgeEnabled must be false or absent, because nothing is sent to EventBridge. ingestedEventStatistics is never returned. A Region holds at most 100 event types (documented quota). DeleteEventType fails with ConflictException while a detector or a model uses the event type.",
		"PutDetector creates a detector for an existing event type or replaces its description and adds tags; the simulator refuses to move an existing detector to another event type (ValidationException; the AWS behavior was not verified). A Region holds at most 100 detectors (documented quota). DeleteDetector fails with ConflictException while the detector has detector versions or rule versions. DescribeDetector lists the versions of a detector in creation order; AWS documents no default page size for it, and the simulator returns up to 1000 summaries per page, the smallest maxResults the model accepts.",
		"CreateRule stores version 1 of a rule and UpdateRuleVersion stores the version after the rule's newest stored one (at most 99999, the five digits of the version member), each with its own tags, so the number of a deleted newest version is used again (a simulator choice; the AWS behavior was not verified); a description that is not sent is not copied from the earlier version. The detector and every outcome must exist, language is DETECTORPL, and the expression must be shorter than 4,000 characters (user guide, \"Rules\") and valid for the variables of the detector's event type. A Region holds at most 5,000 rules (documented quota \"Rules per account\"; the simulator counts rules, not rule versions). UpdateRuleMetadata replaces the description of one rule version. DeleteRule fails with ConflictException while an ACTIVE or INACTIVE detector version uses the rule version; a DRAFT version does not hold it and can then be neither activated nor evaluated. GetRules returns one rule version, the versions of one rule or every rule version of a detector, 100 per page by default.",
		"Rule expressions follow the \"Rule language reference\" page and nothing else: $variable, numbers, double-quoted strings, null, the comparisons == != > >= < <=, in and not in with a bracketed list of numbers or strings, + - * / %, !, and, or, parentheses, # comments, regex_match(pattern, string) as a match of the whole string with Go's RE2 syntax, uppercase, lowercase, getcurrentdatetime, isbefore, isafter and getepochmilliseconds. Lists (@name) are refused because the simulator stores no list entries; single-quoted strings, true/false literals, if-else and any other function are refused with ValidationException when the rule is written. Choices the reference does not settle are the simulator's own: > >= < <= compare numbers only; / always yields a Float; a Boolean is compared with the strings \"True\" and \"False\" as in the reference's examples; a DateTime is compared with a string literal in the form 2019-11-30T13:01:01Z; getcurrentdatetime() is the engine clock; getepochmilliseconds returns milliseconds as its description says (the page's example value is not in milliseconds); an Integer overflow, a division by zero, a Float that is not finite or a null operand of anything but == and != fails the prediction with ValidationException.",
		"CreateDetectorVersion stores a DRAFT version with the number after the newest stored one (at most 99999; the number of a deleted newest version is used again, a simulator choice) of at least one existing rule version of the same detector, one version per rule; ruleExecutionMode defaults to FIRST_MATCHED. modelVersions and externalModelEndpoints must be empty or absent, because no model version or external model can exist. A detector holds at most 100 DRAFT versions (documented quota); a refused quota answers ValidationException because the operations model no limit exception. UpdateDetectorVersion changes only a DRAFT version, sets ruleExecutionMode to FIRST_MATCHED when it is not sent and keeps a description that is not sent. UpdateDetectorVersionMetadata changes the description in any status. UpdateDetectorVersionStatus performs the documented changes DRAFT to ACTIVE, ACTIVE to INACTIVE and INACTIVE to ACTIVE and refuses every other one with ValidationException; activation requires every rule version to exist. AWS documents that only one detector version can be ACTIVE at a time; the simulator moves the previously ACTIVE version to INACTIVE in the same transaction, which was not verified against AWS. DeleteDetectorVersion fails with ConflictException for an ACTIVE version.",
		"GetEventPrediction evaluates the named detector version in any status, or the ACTIVE version when none is named (ResourceNotFoundException when the detector does not exist, or when it has no ACTIVE version and the caller may call GetEventPrediction on arn:aws:frauddetector:<region>:<account>:detector-version/<detectorId>/*; otherwise AccessDeniedException, so a refused caller cannot tell whether a version is ACTIVE), and returns ruleResults with empty modelScores and externalModelOutputs. FIRST_MATCHED returns the first rule, in the version's order, whose expression is true; ALL_MATCHED returns every such rule in that order. eventTypeName must be the detector's event type, each entity type must belong to it, eventTimestamp must have the form 2020-07-13T23:18:21Z with optional fractional seconds, every sent variable must belong to the event type and match its data type (INTEGER as a 64-bit whole number, FLOAT as a finite decimal, BOOLEAN as true or false in any letter case, DATETIME like eventTimestamp); these checks and the timestamp form are the simulator's reading of the API reference. A variable that is not sent takes its default value; a DATETIME variable with an empty default is null. eventId, entity IDs and eventTimestamp are validated and not stored, externalModelEndpointDataBlobs must be empty, and no MODEL_SCORE variable exists. The request body is limited to 256 KiB, the documented size of a prediction request.",
		"CreateModel, GetModels, UpdateModel and DeleteModel keep model metadata (ID, type, description, event type); a model is identified by its type and ID, the event type must exist, and a Region holds at most 50 models (documented quota). The requirements a model type places on the event type are not checked, no model can be trained (CreateModelVersion is not bound), and no model score variable is created.",
		"Entity types, labels and outcomes are written with PutEntityType, PutLabel and PutOutcome, which create the record or replace its description and add tags, and are read with the matching Get operation, which returns one record by name or all of them. Names are 1 to 64 lowercase letters, digits, underscores or hyphens as the official shapes state. A Region holds at most 100 entity types, 100 labels, 5,000 outcomes and 5,000 variables (documented quotas). DeleteEntityType, DeleteLabel and DeleteVariable fail with ConflictException while an event type names the record, and DeleteOutcome while a rule version names it.",
		"Variables must use the EVENT data source because model output variables are created by models, which do not exist here; the variable type must be one of the documented values and is not compared with the data type. The default value must match the data type as the user guide requires (an empty default is accepted for STRING and DATETIME). A variable stored by an earlier release with a default that does not match is listed unchanged; UpdateVariable refuses to change it until a matching defaultValue is sent, and a prediction that needs the default fails with ValidationException. UpdateVariable changes the default value, description and variable type.",
		"Lists are stored as metadata only: CreateList and UpdateList accept no elements (an empty list is ignored, so UpdateList with REPLACE and no elements clears nothing because nothing is stored), GetListElements is not implemented and a list cannot be used in a rule. A list variable type is assigned only by CreateList, because UpdateList cannot compare it with the stored one and is limited to the description. A Region holds at most 100 lists (documented quota).",
		"A Get of an unknown name fails with ResourceNotFoundException. Operations that model no not-found fault (the Delete operations other than DeleteDetectorVersion, UpdateDetectorVersionMetadata, CreateRule, PutDetector, CreateModel) answer ValidationException for a missing resource. Every modeled client error, AccessDeniedException included, is HTTP 400 as the Errors section of each operation in the API reference states.",
		"Authorization checks the operation's own action on the resource types the service authorization reference lists: for example PutDetector on the detector and its event type, CreateRule, CreateDetectorVersion and UpdateDetectorVersion on the detector, CreateModel on the model and its event type, and GetEventPrediction on the detector, the event type and the detector version. A list is authorized on the type's ARN with a * path. The reference documents only the prefix of each ARN; the paths rule/detectorId/ruleId/version, detector-version/detectorId/version and model/modelType/modelId are the simulator's and were not verified against AWS.",
		"Tags apply to every stored kind by ARN (entity-type, label, outcome, variable, list, event-type, detector, rule, detector-version and model). ListTagsForResource returns all tags without pagination, tags given to a Put of an existing record are added to its tags, and a resource holds at most 50 tags, a simulator limit below the 200 of the official tag list. A tag key that begins with aws:, in any letter case, is refused with ValidationException by every operation that takes tags, as in other catalog services; the model's pattern allows it and the AWS behavior was not verified.",
	},
}

func fraudVariable(input map[string]any) error {
	if err := fraudReservedTags(input); err != nil {
		return err
	}
	if source, ok := input["dataSource"].(string); ok && source != "EVENT" {
		return Failure("ValidationException", "dataSource must be EVENT: model and external model score variables are created by models, which the simulator does not run.")
	}
	if kind, ok := input["variableType"].(string); ok && !slices.Contains(fraudVariableTypes, kind) {
		return Failure("ValidationException", "variableType must be one of "+strings.Join(fraudVariableTypes, ", ")+".")
	}
	if _, creating := input["dataType"]; creating {
		return fraudVariableDefault(input["dataType"], input["defaultValue"])
	}
	return nil
}

func fraudList(input map[string]any) error {
	if err := fraudReservedTags(input); err != nil {
		return err
	}
	if err := ml2RefuseNonEmpty(input, "ValidationException",
		"List elements are not supported: the simulator stores list metadata only.", "elements"); err != nil {
		return err
	}
	if kind, ok := input["variableType"].(string); ok && !slices.Contains(fraudVariableTypes, kind) {
		return Failure("ValidationException", "variableType must be one of "+strings.Join(fraudVariableTypes, ", ")+".")
	}
	delete(input, "updateMode")
	return nil
}

var personalizeDatasetTypes = []string{"interactions", "items", "users", "actions", "action_interactions"}

// personalize serves schemas, dataset groups, datasets and filters, bulk
// interaction imports from local S3, Popularity-Count solutions and versions,
// and campaigns (personalize.go). personalizeRuntime serves GetRecommendations.
var personalize = &Service{
	Model: "personalize", Title: "Amazon Personalize", IAMPrefix: "personalize", Issues: []int{179},
	Resources: []*Resource{
		{Kind: "schema", Shape: "DatasetSchema", Summary: "DatasetSchemaSummary", ID: "name",
			ARN:       "arn:{partition}:personalize:{region}:{account}:schema/{name}",
			ARNMember: "schemaArn", NameMember: "name", Unique: true, Limit: 100, InUse: "ResourceInUseException",
			Generate: map[string]any{"creationDateTime": "$now", "lastUpdatedDateTime": "$now"}},
		{Kind: "datasetGroup", Shape: "DatasetGroup", Summary: "DatasetGroupSummary", ID: "name",
			ARN:       "arn:{partition}:personalize:{region}:{account}:dataset-group/{name}",
			ARNMember: "datasetGroupArn", NameMember: "name", Unique: true, Limit: 100, InUse: "ResourceInUseException", TagOnCreate: "TagResource",
			Generate: map[string]any{"status": "ACTIVE", "creationDateTime": "$now", "lastUpdatedDateTime": "$now"}},
		{Kind: "dataset", Shape: "Dataset", Summary: "DatasetSummary", ID: "uuid",
			ARN:       "arn:{partition}:personalize:{region}:{account}:dataset/{id}",
			ARNMember: "datasetArn", NameMember: "name", Limit: 500, TagOnCreate: "TagResource",
			Refs:     map[string]string{"schemaArn": "schema", "datasetGroupArn": "datasetGroup"},
			Generate: map[string]any{"status": "ACTIVE", "creationDateTime": "$now", "lastUpdatedDateTime": "$now"}},
		{Kind: "filter", Shape: "Filter", Summary: "FilterSummary", ID: "name",
			ARN:       "arn:{partition}:personalize:{region}:{account}:filter/{name}",
			ARNMember: "filterArn", NameMember: "name", Unique: true, Limit: 100, TagOnCreate: "TagResource",
			Refs:     map[string]string{"datasetGroupArn": "datasetGroup"},
			Generate: map[string]any{"status": "ACTIVE", "creationDateTime": "$now", "lastUpdatedDateTime": "$now"}},
		{Kind: "datasetImportJob", Shape: "DatasetImportJob", Summary: "DatasetImportJobSummary", ID: "name",
			ARN:       "arn:{partition}:personalize:{region}:{account}:dataset-import-job/{name}",
			ARNMember: "datasetImportJobArn", NameMember: "jobName", Unique: true, Limit: personalizeMaxImportJobs},
		{Kind: "solution", Shape: "Solution", Summary: "SolutionSummary", ID: "name",
			ARN:       "arn:{partition}:personalize:{region}:{account}:solution/{name}",
			ARNMember: "solutionArn", NameMember: "name", Unique: true, Limit: 100,
			Refs: map[string]string{"datasetGroupArn": "datasetGroup"}},
		{Kind: "solutionVersion", Shape: "SolutionVersion", Summary: "SolutionVersionSummary", ID: "hex:8",
			ARN:       "arn:{partition}:personalize:{region}:{account}:solution/{parentName}/{id}",
			ARNMember: "solutionVersionArn", Limit: personalizeMaxVersionsTotal},
		{Kind: "campaign", Shape: "Campaign", Summary: "CampaignSummary", ID: "name",
			ARN:       "arn:{partition}:personalize:{region}:{account}:campaign/{name}",
			ARNMember: "campaignArn", NameMember: "name", Unique: true, Limit: 100},
	},
	Ops: []Op{
		{Name: "CreateSchema", Kind: Create, Resource: "schema", Check: personalizeSchema},
		{Name: "DescribeSchema", Kind: Read, Resource: "schema", Lookup: "schemaArn"},
		{Name: "ListSchemas", Kind: List, Resource: "schema"},
		{Name: "DeleteSchema", Kind: Delete, Resource: "schema", Lookup: "schemaArn"},
		{Name: "CreateDatasetGroup", Kind: Create, Resource: "datasetGroup", Check: personalizeDatasetGroup},
		{Name: "DescribeDatasetGroup", Kind: Read, Resource: "datasetGroup", Lookup: "datasetGroupArn"},
		{Name: "ListDatasetGroups", Kind: List, Resource: "datasetGroup"},
		{Name: "DeleteDatasetGroup", Kind: Delete, Resource: "datasetGroup", Lookup: "datasetGroupArn"},
		{Name: "CreateDataset", Kind: Create, Resource: "dataset", Check: personalizeDataset},
		{Name: "DescribeDataset", Kind: Read, Resource: "dataset", Lookup: "datasetArn"},
		{Name: "ListDatasets", Kind: List, Resource: "dataset", Filters: map[string]string{"datasetGroupArn": "datasetGroupArn"}},
		{Name: "UpdateDataset", Kind: Update, Resource: "dataset", Lookup: "datasetArn", Fields: []string{"schemaArn"}, Touch: []string{"lastUpdatedDateTime"}},
		{Name: "DeleteDataset", Kind: Delete, Resource: "dataset", Lookup: "datasetArn"},
		{Name: "CreateFilter", Kind: Create, Resource: "filter"},
		{Name: "DescribeFilter", Kind: Read, Resource: "filter", Lookup: "filterArn"},
		{Name: "ListFilters", Kind: List, Resource: "filter", Filters: map[string]string{"datasetGroupArn": "datasetGroupArn"}},
		{Name: "DeleteFilter", Kind: Delete, Resource: "filter", Lookup: "filterArn"},
		{Name: "CreateDatasetImportJob", Kind: Native, Check: personalizeImportCheck, Handle: personalizeCreateImportJob},
		{Name: "DescribeDatasetImportJob", Kind: Read, Resource: "datasetImportJob", Lookup: "datasetImportJobArn"},
		{Name: "ListDatasetImportJobs", Kind: List, Resource: "datasetImportJob", Filters: map[string]string{"datasetArn": "datasetArn"}, ListRequiresWildcard: true},
		{Name: "CreateSolution", Kind: Native, Check: personalizeSolutionCheck, Handle: personalizeCreateSolution},
		{Name: "DescribeSolution", Kind: Read, Resource: "solution", Lookup: "solutionArn"},
		{Name: "ListSolutions", Kind: List, Resource: "solution", Filters: map[string]string{"datasetGroupArn": "datasetGroupArn"}, ListRequiresWildcard: true},
		{Name: "DeleteSolution", Kind: Native, Handle: personalizeDeleteSolution},
		{Name: "CreateSolutionVersion", Kind: Native, Check: personalizeVersionCheck, Handle: personalizeCreateVersion},
		{Name: "DescribeSolutionVersion", Kind: Read, Resource: "solutionVersion", Lookup: "solutionVersionArn"},
		{Name: "ListSolutionVersions", Kind: List, Resource: "solutionVersion", Filters: map[string]string{"solutionArn": "solutionArn"}, ListRequiresWildcard: true},
		{Name: "CreateCampaign", Kind: Native, Check: personalizeCampaignConfig, Handle: personalizeCreateCampaign},
		{Name: "DescribeCampaign", Kind: Read, Resource: "campaign", Lookup: "campaignArn"},
		{Name: "ListCampaigns", Kind: List, Resource: "campaign", Filters: map[string]string{"solutionArn": "solutionArn"}, ListRequiresWildcard: true},
		{Name: "UpdateCampaign", Kind: Native, Check: personalizeCampaignConfig, Handle: personalizeUpdateCampaign},
		{Name: "DeleteCampaign", Kind: Delete, Resource: "campaign", Lookup: "campaignArn"},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"Schemas, dataset groups, datasets and filters are stored ACTIVE records. Dataset import jobs, solutions, solution versions and campaigns run locally and synchronously: each is ACTIVE (or CREATE FAILED with failureReason) when its create call returns, never CREATE PENDING or IN_PROGRESS, so DescribeX needs no waiting. Dataset export, batch inference, batch segment and data deletion jobs, recommenders, metric attributions, event trackers, UpdateSolution, StopSolutionVersionCreation, GetSolutionMetrics, ListMetricAttributionMetrics and the AWS-owned recipe, algorithm and feature transformation catalogs (DescribeRecipe, ListRecipes, DescribeAlgorithm, DescribeFeatureTransformation) return UnknownOperationException with HTTP 501. GetRecommendations is served by personalize-runtime; personalize-events is not served.",
		"CreateDatasetImportJob imports one CSV object from the simulator's own S3 (s3://bucket/key in the job's Region; http(s) locations and folder imports are refused with InvalidInputException) into an Interactions dataset only (other dataset types are refused). The job's roleArn must be a local IAM role that trusts personalize.amazonaws.com and whose identity policy allows s3:GetObject on the object and s3:ListBucket on the bucket; the simulator's S3 has no bucket policies, so the bucket policy the Personalize guide also requires is not evaluated. Without roleArn, or when the role, bucket or object is missing or access is denied, the job is stored CREATE FAILED with the reason. importMode defaults to FULL, which replaces the dataset's bulk interactions; INCREMENTAL appends and is refused with InvalidInputException until a FULL import of the dataset has succeeded. publishAttributionMetricsToS3 true is refused (no metric attributions).",
		"The CSV must be UTF-8 (a leading byte-order mark is ignored) with an unquoted header of unique schema field names; every non-nullable schema field needs a column. The dataset schema must have USER_ID and ITEM_ID of type string and TIMESTAMP of type long, and EVENT_TYPE, when present, of type string; every field must be a primitive or a union of null and one primitive. Values are checked against their field type (TIMESTAMP is Unix epoch seconds from 0 to 253402300799; booleans are True, False, true, false, 1 or 0; USER_ID and ITEM_ID are non-empty and at most 256 characters); control characters are refused. Any problem fails the whole job and leaves the dataset's interactions as they were. Only USER_ID, ITEM_ID, EVENT_TYPE and TIMESTAMP are kept, because Popularity-Count uses nothing else. Simulator limits: an object of at most 8 MiB and at most 100,000 interactions per dataset. Deleting a dataset deletes its interactions; its import jobs stay listed (at most 1,000 import jobs per Region, a simulator limit).",
		"A solution must use the Popularity-Count recipe (arn:aws:personalize:::recipe/aws-popularity-count) with performAutoTraining false: automatic training (the documented default of true), AutoML, HPO, incremental updates, a non-empty solutionConfig and any other recipe are refused with InvalidInputException. performHPO and performAutoML are reported false. eventType restricts training to that event type. A dataset group holds at most 10 solutions (the limits page value; the General Reference lists 20) and 5 campaigns (LimitExceededException); a Region holds at most 100 solutions and 100 campaigns (simulator limits).",
		"CreateSolutionVersion trains synchronously: it counts, per item, the distinct users of the dataset group's one Interactions dataset (after the eventType filter) and keeps the 500 most popular items, ordered by that count and then by item ID in byte order (the tie order is the simulator's choice). Training needs the documented minimums of 1,000 interactions, 25 users with at least 2 interactions each and 1 percent of all users with at least 2 interactions; otherwise, or when the group has no or more than one Interactions dataset, the version is CREATE FAILED with the reason. trainingMode defaults to FULL; UPDATE and AUTOTRAIN are refused. A version ARN is the solution ARN followed by / and 8 generated hexadecimal characters (the simulator's form). latestSolutionVersion of the solution reports the newest version. At most 100 versions per solution and 1,000 per Region are kept (simulator limits; LimitExceededException).",
		"CreateCampaign deploys an ACTIVE solution version (another status is InvalidInputException); minProvisionedTPS defaults to 1 and is stored without effect. SolutionArn/$LATEST, syncWithLatestSolutionVersion true, enableMetadataWithRecommendations true, itemExplorationConfig and rankingInfluence are refused with InvalidInputException. UpdateCampaign replaces the version, minProvisionedTPS or campaignConfig at once and reports latestCampaignUpdate ACTIVE; moving a campaign into a dataset group that already has 5 campaigns is InvalidInputException (UpdateCampaign models no LimitExceededException). DeleteSolution is ResourceInUseException while a campaign uses one of its versions, and otherwise deletes the solution and its versions; DeleteDatasetGroup is ResourceInUseException while a solution uses the group.",
		"IAM follows the service authorization reference: CreateDatasetImportJob on the dataset and the job ARN plus iam:PassRole on roleArn; CreateSolution on the dataset group and the solution; CreateSolutionVersion on the solution; CreateCampaign on the campaign and the solution; CreateDatasetGroup adds iam:PassRole on roleArn; CreateDataset and CreateFilter add the dataset group; every create with tags adds personalize:TagResource on the new resource; List operations are authorized on *. Authorization precedes every read, so a denied caller learns nothing about a missing resource.",
		"A schema must be a JSON object in Avro record form with a name and a non-empty list of fields that each have a name and a type; the field names and types the dataset type requires, and the schema domain against the dataset group domain, are not checked when the schema or dataset is created. A dataset group may carry a role only together with a KMS key and a KMS key only together with a role; neither is used because no data is encrypted.",
		"A dataset is stored with the dataset type as given (Interactions, Items, Users, Actions or Action_Interactions, in any letter case), and its ARN is arn:aws:personalize:region:account:dataset/id with a generated identifier, unlike the AWS form that holds the dataset group name and dataset type; a dataset group holds at most one dataset of each type in AWS, which is not enforced (training refuses a group with two Interactions datasets). A dataset and a filter must reference an existing dataset group and a dataset an existing schema; UpdateDataset replaces the schema ARN and never reports a latestDatasetUpdate or a trackingId.",
		"Deleting a schema that a dataset uses, or a dataset group that a dataset, filter or solution uses, fails with ResourceInUseException and changes nothing. Filters keep their expression without evaluating it, and GetRecommendations refuses filterArn.",
		"Schema, dataset group, filter, import job, solution and campaign names are unique per Region. Local limits: 100 schemas, 100 dataset groups, 500 datasets and 100 filters per Region (the documented quotas of 500 schemas and 5 dataset groups are not applied). At most 50 tags per resource (a simulator limit; TooManyTagsException); tags apply to every stored kind by ARN and keep the official key and value shapes. List operations return creation order with a page of at most maxResults and 100 by default (the simulator's choice).",
	},
}

func personalizeSchema(input map[string]any) error {
	var avro struct {
		Type   string `json:"type"`
		Name   string `json:"name"`
		Fields []struct {
			Name string `json:"name"`
			Type any    `json:"type"`
		} `json:"fields"`
	}
	text, _ := input["schema"].(string)
	if err := json.Unmarshal([]byte(text), &avro); err != nil || avro.Type != "record" || avro.Name == "" || len(avro.Fields) == 0 {
		return Failure("InvalidInputException", "The schema must be Avro JSON: an object of type record with a name and a list of fields.")
	}
	for _, field := range avro.Fields {
		if field.Name == "" || field.Type == nil {
			return Failure("InvalidInputException", "Every schema field needs a name and a type.")
		}
	}
	return nil
}

func personalizeDatasetGroup(input map[string]any) error {
	_, role := input["roleArn"]
	_, key := input["kmsKeyArn"]
	if role != key {
		return Failure("InvalidInputException", "roleArn is valid only together with kmsKeyArn, and kmsKeyArn needs the role that may use the key.")
	}
	return nil
}

func personalizeDataset(input map[string]any) error {
	if kind, _ := input["datasetType"].(string); !slices.Contains(personalizeDatasetTypes, strings.ToLower(kind)) {
		return Failure("InvalidInputException", "datasetType must be Interactions, Items, Users, Actions or Action_Interactions.")
	}
	return nil
}

// codeGuruProfiler serves profiling groups and the agent data path: agents
// read their configuration, post JSON profiles, and callers list and read the
// UTC-aligned aggregated profiles built from them. No finding is produced.
var codeGuruProfiler = &Service{
	Model: "codeguruprofiler", Title: "Amazon CodeGuru Profiler", IAMPrefix: "codeguru-profiler", Issues: []int{165},
	Resources: []*Resource{
		{Kind: "profilingGroup", Shape: "ProfilingGroupDescription", ID: "name",
			ARN:       "arn:{partition}:codeguru-profiler:{region}:{account}:profilingGroup/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 500,
			Aliases:  map[string]string{"profilingGroupName": "name"},
			Generate: map[string]any{"computePlatform": "Default", "createdAt": "$now", "updatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateProfilingGroup", Kind: Create, Resource: "profilingGroup"},
		{Name: "DescribeProfilingGroup", Kind: Read, Resource: "profilingGroup", Lookup: "profilingGroupName"},
		{Name: "ListProfilingGroups", Kind: List, Resource: "profilingGroup", ListValue: "name", Check: profilingList},
		{Name: "UpdateProfilingGroup", Kind: Update, Resource: "profilingGroup", Lookup: "profilingGroupName",
			Fields: []string{"agentOrchestrationConfig"}, Touch: []string{"updatedAt"}},
		{Name: "DeleteProfilingGroup", Kind: Delete, Resource: "profilingGroup", Lookup: "profilingGroupName"},
		{Name: "ConfigureAgent", Kind: Native, Handle: cgpConfigureAgent},
		{Name: "PostAgentProfile", Kind: Native, Handle: cgpPostAgentProfile},
		{Name: "ListProfileTimes", Kind: Native, Handle: cgpListProfileTimes},
		{Name: "GetProfile", Kind: Native, Handle: cgpGetProfile},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"ConfigureAgent answers shouldProfile from the group's agentOrchestrationConfig.profilingEnabled (true when it was never set) and periodInSeconds 300, a simulator choice; it returns no agentParameters. It records profilingStatus.latestAgentOrchestratedAt beside the group, without rewriting the group record, so agent traffic never makes UpdateProfilingGroup, DeleteProfilingGroup or the tag operations conflict; DescribeProfilingGroup, ListProfilingGroups and UpdateProfilingGroup report the status, and CreateProfilingGroup, including a client-token replay, never does. fleetInstanceId and metadata are validated against the official model and not stored, because no served operation reads them.",
		"PostAgentProfile reads the JSON agent profile format of the AWS CodeGuru Profiler Python agent (start, end, callgraph, agentMetadata, debugInfo; call-graph nodes with counts, file, line and children). It refuses Content-Type application/x-amzn-ion, gzip bodies, unknown members, control characters and non-integer counts with ValidationException. agentMetadata and debugInfo are accepted and not aggregated. The profile is merged into one stored aggregate for the UTC-aligned five-minute bucket of the time it is received (not the start and end it reports), and profilingStatus.latestAgentProfileReportedAt is recorded; latestAggregatedProfile is never reported. A profileToken seen in the last 24 hours with the same body is accepted without storing the profile again, and with a different body is refused with ValidationException.",
		"Simulator limits, not AWS quotas: a posted profile has at most 5,000 call-graph nodes and 1,000 levels and fits the 256 KiB catalog request bound; one five-minute aggregate has at most 20,000 nodes; stored aggregates use at most 64 MiB per team; a group keeps at most 10,000 profile tokens from the last 24 hours. Each refusal is a ValidationException that stores nothing.",
		"Hourly and daily aggregates are computed from the stored five-minute aggregates on read. The retention documented in the GetProfile API reference (5 minutes: 15 days, 1 hour: 60 days, 1 day: 3 years) is evaluated against the engine clock on every read; five-minute aggregates older than the daily retention are deleted on the group's next PostAgentProfile.",
		"ListProfileTimes lists, for the requested period, the start of every retained aggregate that starts at or after startTime and before endTime, in TimestampDescending order unless orderBy is TimestampAscending. Without maxResults every match is returned; with it, an opaque nextToken bound to the request and caller names the last time returned, and the next page continues after that time, so an aggregate created between pages neither repeats nor shifts a row.",
		"GetProfile needs Accept: application/json and returns the aggregate as JSON with start, end (epoch milliseconds of the first and last aggregate used) and callgraph, in the format the agent posts; this output format is the simulator's, and Amazon Ion is refused with ValidationException. The range comes from 1 or 2 of startTime, endTime and period (period alone ends now; an ISO 8601 duration of weeks, days, hours, minutes and seconds) and is at most 7 days. Each five-minute aggregate is added once, through the finest period whose aggregate is still retained and lies wholly inside the range; counts are summed per type, file and line come from the first profile that reported the frame, and frames deeper than maxDepth are dropped with their counts. A range with no retained aggregate returns an empty callgraph with the requested start and end, a simulator choice.",
		"Recommendations, anomalies and findings are not computed: GetRecommendations, ListFindingsReports, GetFindingsReportAccountSummary, BatchGetFrameMetricData and SubmitFeedback return UnknownOperationException with HTTP 501. Notification channels (AddNotificationChannels, GetNotificationConfiguration, RemoveNotificationChannel) and resource-based permissions (PutPermission, GetPolicy, RemovePermission) are not implemented and return UnknownOperationException with HTTP 501.",
		"ListProfilingGroups returns both profilingGroupNames and profilingGroups in every response, whatever includeDescription says, where AWS returns only the one that matches it. The compute platform defaults to Default and the agent orchestration setting is absent unless supplied. A Region holds at most 500 profiling groups, the default quota on the CodeGuru Profiler endpoints and quotas page; the 501st CreateProfilingGroup is refused with ServiceQuotaExceededException. Deleting a group deletes its aggregates and profile tokens.",
		"Tags apply to profiling groups by ARN (arn:aws:codeguru-profiler:region:account:profilingGroup/name). CodeGuru Reviewer (no new repository associations since November 7, 2025) and CodeGuru Security (discontinued on November 20, 2025) are not served.",
	},
}

// profilingList accepts includeDescription, which only selects which of the
// two lists AWS returns; the simulator returns both.
func profilingList(input map[string]any) error {
	delete(input, "includeDescription")
	return nil
}
