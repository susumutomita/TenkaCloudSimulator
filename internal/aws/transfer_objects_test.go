package aws

import (
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

func TestTransferSessionRefusesAConditionThatItCannotEvaluate(t *testing.T) {
	for condition, usable := range map[string]bool{`{}`: true, `"x"`: false, `7`: false, `[{"StringEquals":{"s3:prefix":"a"}}]`: false,
		`{"StringEquals":"a"}`: false, `{"StringEquals":{"aws:username":"a"}}`: false, `{"StringLike":{"s3:prefix":[]}}`: false} {
		may, err := transferSession(catalog.TransferUser{Policy: `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*","Condition":` + condition + `}]}`})
		if (err == nil) != usable || usable && !may("s3:GetObject", "arn:aws:s3:::b/k", "") {
			t.Errorf("Condition %s: %v", condition, err)
		}
	}
}
