package catalog

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMacieJobAnalyzesLocalObjectsAndReportsDetectedPatterns(t *testing.T) {
	l := newMacieLab(t)
	l.bucket("us-east-1", "reports")
	l.bucket("us-east-1", "empty")
	l.object("reports", "hr/staff.txt", "roster\nemployee id EMP-1234 and EMP-5678\nnext line EMP-0001\n")
	l.object("reports", "clean.txt", "nothing to see")
	l.object("reports", "data.csv", "employee,EMP-9999")
	employee := l.identifier("employee id", `EMP-\d{4}`, nil)

	created := l.ok("POST", "/jobs", macieJobInput("t1", []string{employee}, "reports", "empty"))
	jobID, jobARN := str(created["jobId"]), str(created["jobArn"])
	if len(created) != 2 || len(jobID) != 32 || jobARN != "arn:aws:macie2:us-east-1:000000000000:classification-job/"+jobID {
		t.Fatalf("create answer %v", created)
	}

	job := l.ok("GET", "/jobs/"+jobID, nil)
	want := map[string]any{
		"jobId": jobID, "jobArn": jobARN, "jobStatus": "COMPLETE", "jobType": "ONE_TIME", "name": "job t1", "clientToken": "t1",
		"createdAt": "2026-11-06T12:00:00.456Z", "lastRunTime": "2026-11-06T12:00:00.456Z", "initialRun": false,
		"managedDataIdentifierSelector": "NONE", "lastRunErrorStatus.code": "NONE", "customDataIdentifierIds.0": employee,
		"s3JobDefinition.bucketDefinitions.0.accountId": "000000000000", "s3JobDefinition.bucketDefinitions.0.buckets.1": "empty",
		"statistics.numberOfRuns": json.Number("1"), "statistics.approximateNumberOfObjectsToProcess": json.Number("0"),
	}
	for path, value := range want {
		if got := at(job, path); got != value {
			t.Errorf("job %s = %v, want %v", path, got, value)
		}
	}
	if _, has := job["userPausedDetails"]; has || len(job["tags"].(map[string]any)) != 0 {
		t.Errorf("job %v", job)
	}

	ids := l.findingIDs(nil)
	if len(ids) != 1 {
		t.Fatalf("findings %v", ids)
	}
	finding := l.findings(ids[0])[0]
	want = map[string]any{
		"id": ids[0], "accountId": "000000000000", "archived": false, "category": "CLASSIFICATION", "count": json.Number("1"),
		"createdAt": "2026-11-06T12:00:00.456Z", "updatedAt": "2026-11-06T12:00:00.456Z", "partition": "aws", "region": "us-east-1",
		"sample": false, "type": "SensitiveData:S3Object/CustomIdentifier",
		"severity.description": "Medium", "severity.score": json.Number("2"),
		"classificationDetails.jobId": jobID, "classificationDetails.jobArn": jobARN,
		"classificationDetails.originType":                                                                     "SENSITIVE_DATA_DISCOVERY_JOB",
		"classificationDetails.result.status.code":                                                             "COMPLETE",
		"classificationDetails.result.sizeClassified":                                                          json.Number("60"),
		"classificationDetails.result.additionalOccurrences":                                                   false,
		"classificationDetails.result.customDataIdentifiers.totalCount":                                        json.Number("3"),
		"classificationDetails.result.customDataIdentifiers.detections.0.count":                                json.Number("3"),
		"classificationDetails.result.customDataIdentifiers.detections.0.name":                                 "employee id",
		"classificationDetails.result.customDataIdentifiers.detections.0.arn":                                  "arn:aws:macie2:us-east-1:000000000000:custom-data-identifier/" + employee,
		"classificationDetails.result.customDataIdentifiers.detections.0.occurrences.lineRanges.0.start":       json.Number("2"),
		"classificationDetails.result.customDataIdentifiers.detections.0.occurrences.lineRanges.0.end":         json.Number("2"),
		"classificationDetails.result.customDataIdentifiers.detections.0.occurrences.lineRanges.0.startColumn": json.Number("13"),
		"classificationDetails.result.customDataIdentifiers.detections.0.occurrences.lineRanges.1.startColumn": json.Number("26"),
		"classificationDetails.result.customDataIdentifiers.detections.0.occurrences.lineRanges.2.start":       json.Number("3"),
		"classificationDetails.result.customDataIdentifiers.detections.0.occurrences.lineRanges.2.startColumn": json.Number("11"),
		"resourcesAffected.s3Bucket.arn":                                                                       "arn:aws:s3:::reports", "resourcesAffected.s3Bucket.name": "reports",
		"resourcesAffected.s3Bucket.createdAt": macieBucketTime,
		"resourcesAffected.s3Object.bucketArn": "arn:aws:s3:::reports", "resourcesAffected.s3Object.key": "hr/staff.txt",
		"resourcesAffected.s3Object.path": "reports/hr/staff.txt", "resourcesAffected.s3Object.eTag": "etag-hr/staff.txt",
		"resourcesAffected.s3Object.extension": "txt", "resourcesAffected.s3Object.lastModified": macieObjectTime,
		"resourcesAffected.s3Object.size": json.Number("60"),
	}
	for path, value := range want {
		if got := at(finding, path); got != value {
			t.Errorf("finding %s = %v (%T), want %v", path, got, got, value)
		}
	}
	for _, absent := range []string{"title", "description", "schemaVersion", "policyDetails"} {
		if _, has := finding[absent]; has {
			t.Errorf("finding carries %s, which the simulator cannot state", absent)
		}
	}

	buckets := l.ok("POST", "/datasources/s3", map[string]any{})["buckets"].([]any)
	if len(buckets) != 2 || at(buckets, "0.bucketName") != "empty" {
		t.Fatalf("buckets %v", buckets)
	}
	want = map[string]any{
		"accountId": "000000000000", "bucketArn": "arn:aws:s3:::reports", "bucketName": "reports", "bucketCreatedAt": macieBucketTime,
		"region": "us-east-1", "lastUpdated": "2026-11-06T12:00:00.456Z",
		"objectCount": json.Number("3"), "sizeInBytes": json.Number("91"),
		"classifiableObjectCount": json.Number("2"), "classifiableSizeInBytes": json.Number("74"),
		"unclassifiableObjectCount.fileType": json.Number("1"), "unclassifiableObjectCount.storageClass": json.Number("0"), "unclassifiableObjectCount.total": json.Number("1"),
		"unclassifiableObjectSizeInBytes.fileType": json.Number("17"), "unclassifiableObjectSizeInBytes.total": json.Number("17"),
		"jobDetails.isDefinedInJob": "TRUE", "jobDetails.isMonitoredByJob": "FALSE", "jobDetails.lastJobId": jobID,
		"jobDetails.lastJobRunTime": "2026-11-06T12:00:00.456Z",
	}
	for path, value := range want {
		if got := at(buckets[1], path); got != value {
			t.Errorf("bucket %s = %v, want %v", path, got, value)
		}
	}

	items := l.ok("POST", "/jobs/list", map[string]any{})["items"].([]any)
	if len(items) != 1 || at(items, "0.jobId") != jobID || at(items, "0.jobStatus") != "COMPLETE" || at(items, "0.createdAt") != "2026-11-06T12:00:00.456Z" ||
		at(items, "0.bucketDefinitions.0.buckets.0") != "reports" || at(items, "0.lastRunErrorStatus.code") != "NONE" || at(items, "0.name") != "job t1" {
		t.Fatalf("jobs %v", items)
	}
	if strings.Contains(l.call("POST", "/jobs/list", map[string]any{}).raw, "clientToken") {
		t.Fatal("a job summary has no clientToken member")
	}
}
