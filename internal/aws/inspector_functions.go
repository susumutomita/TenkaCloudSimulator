package aws

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalInspectorFunctions reads, inside the catalog's transaction, the stored
// functions of one Region that Amazon Inspector can scan. It writes nothing.
func LocalInspectorFunctions(ctx context.Context, tx *sql.Tx, region string) ([]catalog.InspectorFunction, error) {
	rows, err := tx.QueryContext(ctx, "SELECT name, document FROM aws_lambda_functions WHERE region=? ORDER BY name", region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var functions []catalog.InspectorFunction
	for rows.Next() {
		var name string
		var document []byte
		if err := rows.Scan(&name, &document); err != nil {
			return nil, err
		}
		// A damaged record yields no code, which the scan reports for this
		// function alone.
		var f LambdaFunction
		_ = json.Unmarshal(document, &f)
		modified, _ := time.Parse("2006-01-02T15:04:05.000-0700", f.Modified)
		hash := sha256.Sum256(f.Code)
		functions = append(functions, catalog.InspectorFunction{Name: name, ARN: lambdaARN(region, name), Role: f.Role, Runtime: "PYTHON_3_12",
			CodeSHA256: base64.StdEncoding.EncodeToString(hash[:]), Modified: modified, Tags: f.Tags, Code: f.Code})
	}
	return functions, rows.Err()
}
