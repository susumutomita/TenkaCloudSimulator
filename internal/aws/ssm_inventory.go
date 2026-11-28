// Custom inventory records contain customer-supplied data for a live, locally
// managed instance. No command or data collection is dispatched to the guest.
package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const inventoryRequestLimit = 64 << 10

var inventoryName = regexp.MustCompile(`^Custom:[A-Za-z][A-Za-z0-9_]{0,92}$`)
var inventoryAttribute = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,63}$`)

type inventoryItem struct {
	TypeName      string
	SchemaVersion string
	CaptureTime   string
	Content       []map[string]string
}

type inventoryRequest struct {
	InstanceID string
	TypeName   string
	Item       *inventoryItem
	MaxResults int
	NextToken  string
}

func inventoryObject(data []byte, allowed ...string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if strictDocumentJSON(data, &fields) != nil || fields == nil {
		return nil, ssmFailure{"ValidationException", "Expected one inventory JSON object with no null or repeated fields."}
	}
	for key := range fields {
		ok := false
		for _, name := range allowed {
			if name == key {
				ok = true
				break
			}
		}
		if !ok {
			return nil, ssmFailure{"ValidationException", "Unsupported field in the bounded inventory request."}
		}
	}
	return fields, nil
}

func decodeInventory(operation string, data []byte) (inventoryRequest, error) {
	var in inventoryRequest
	var fields map[string]json.RawMessage
	var err error
	switch operation {
	case "PutInventory":
		fields, err = inventoryObject(data, "InstanceId", "Items")
	case "ListInventoryEntries":
		fields, err = inventoryObject(data, "InstanceId", "TypeName", "MaxResults", "NextToken", "Filters")
	default:
		return in, ssmFailure{"UnknownOperationException", "Unknown inventory operation."}
	}
	if err != nil {
		return in, err
	}
	if json.Unmarshal(fields["InstanceId"], &in.InstanceID) != nil || !nativeCommandInstance.MatchString(in.InstanceID) {
		return in, ssmFailure{"InvalidInstanceId", "A local managed EC2 instance identifier is required."}
	}
	if operation == "PutInventory" {
		var items []json.RawMessage
		if json.Unmarshal(fields["Items"], &items) != nil || len(items) != 1 {
			return in, ssmFailure{"ValidationException", "Submit exactly one custom inventory type per request."}
		}
		if _, err = inventoryObject(items[0], "TypeName", "SchemaVersion", "CaptureTime", "Content"); err != nil {
			return in, err
		}
		var item inventoryItem
		if strictDocumentJSON(items[0], &item) != nil || item.Content == nil || len(item.Content) > 128 {
			return in, ssmFailure{"InvalidItemContentException", "Supply Content with at most 128 string-map entries."}
		}
		if item.SchemaVersion != "1.0" {
			return in, ssmFailure{"UnsupportedInventorySchemaVersionException", "Only custom schema version 1.0 is available."}
		}
		if !validInventoryCaptureTime(item.CaptureTime) {
			return in, ssmFailure{"InvalidItemContentException", "CaptureTime must identify a UTC second."}
		}
		if _, err = inventoryAttributes(item.Content); err != nil {
			return in, err
		}
		in.Item = &item
		in.TypeName = item.TypeName
	} else {
		if _, exists := fields["Filters"]; exists {
			return in, ssmFailure{"InvalidFilter", "Inventory filters are unavailable for this operation."}
		}
		if json.Unmarshal(fields["TypeName"], &in.TypeName) != nil {
			return in, ssmFailure{"InvalidTypeNameException", "A custom type name is required."}
		}
		in.MaxResults = 50
		if raw, exists := fields["MaxResults"]; exists && (json.Unmarshal(raw, &in.MaxResults) != nil || in.MaxResults < 1 || in.MaxResults > 50) {
			return in, ssmFailure{"ValidationException", "MaxResults must be 1 through 50."}
		}
		if raw, exists := fields["NextToken"]; exists && (json.Unmarshal(raw, &in.NextToken) != nil || len(in.NextToken) == 0 || len(in.NextToken) > 128) {
			return in, invalidInventoryToken
		}
	}
	if !inventoryName.MatchString(in.TypeName) {
		return in, ssmFailure{"InvalidTypeNameException", "Use a supported Custom: type name."}
	}
	return in, nil
}

func validInventoryCaptureTime(value string) bool {
	const layout = "2006-01-02T15:04:05Z"
	at, err := time.Parse(layout, value)
	return err == nil && at.Year() >= 2000 && at.Year() <= 2099 && at.Format(layout) == value
}

func inventoryAttributes(rows []map[string]string) (map[string]string, error) {
	names := map[string]string{}
	for _, row := range rows {
		if len(row) == 0 || len(row) > 50 {
			return nil, ssmFailure{"InvalidItemContentException", "Every entry must include 1 through 50 attributes."}
		}
		for key, value := range row {
			lower := strings.ToLower(key)
			if !inventoryAttribute.MatchString(key) || utf8.RuneCountInString(value) > 4096 || (names[lower] != "" && names[lower] != key) {
				return nil, ssmFailure{"InvalidItemContentException", "Invalid attribute name, spelling or string value."}
			}
			names[lower] = key
		}
	}
	if len(names) > 50 {
		return nil, ssmFailure{"ItemSizeLimitExceededException", "The custom inventory type exceeds 50 attributes."}
	}
	return names, nil
}

func (a *SSMCommandAPI) serveInventory(w http.ResponseWriter, r *http.Request) {
	caller, region, bound, err := inventoryCaller(r)
	if err != nil {
		ssmError(w, ssmFailure{"AccessDeniedException", "A verified temporary role session is required."})
		return
	}
	principal, err := commandPrincipal(caller)
	if err != nil {
		ssmError(w, ssmFailure{"AccessDeniedException", "A local role incarnation is required."})
		return
	}
	if a == nil {
		ssmError(w, ssmFailure{"UnknownOperationException", "A managed-node runtime is required."})
		return
	}
	if r.Method != "POST" || r.URL.Path != "/" || r.URL.RawPath != "" || r.URL.RawQuery != "" || len(r.Header.Values("X-Amz-Target")) != 1 || len(r.Header.Values("Content-Type")) != 1 || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
		ssmError(w, ssmFailure{"ValidationException", "Use the regional SSM JSON 1.1 root endpoint."})
		return
	}
	if hint := r.Header.Get("X-Simulator-Region"); hint != "" && hint != region {
		ssmError(w, ssmFailure{"ValidationException", "Signed region and region header disagree."})
		return
	}
	operation := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AmazonSSM.")
	ctx, cancel := context.WithDeadline(r.Context(), caller.identity.Expires)
	defer cancel()
	// Both inventory actions require Resource "*". Filtering the actual node is
	// a separate service ownership check, never an alternate IAM grant.
	if err = caller.authorize(ctx, "ssm:"+operation, "*", ""); err != nil {
		ssmError(w, err)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, inventoryRequestLimit))
	if err != nil {
		ssmError(w, ssmFailure{"ItemSizeLimitExceededException", "Inventory request exceeds the local 64 KiB limit."})
		return
	}
	in, err := decodeInventory(operation, data)
	if err != nil {
		ssmError(w, err)
		return
	}
	if bound != nil && in.InstanceID != bound.lease.Owner.Instance {
		ssmError(w, inventoryAccessDenied)
		return
	}
	node, err := a.inventoryNode(ctx, region, in.InstanceID)
	if err != nil || bound != nil && *bound != node {
		ssmError(w, invalidInventoryNode)
		return
	}
	if err = caller.authorize(ctx, "ssm:"+operation, "*", ""); err != nil {
		ssmError(w, err)
		return
	}
	result, err := a.inventory(ctx, node, principal, in)
	if err != nil {
		if errors.Is(err, ErrSSMCommandInvalid) || errors.Is(err, sql.ErrNoRows) {
			err = invalidInventoryNode
		}
		ssmError(w, err)
		return
	}
	ssmJSON(w, 200, result)
}

var invalidInventoryNode = ssmFailure{"InvalidInstanceId", "The current managed-node generation is unavailable."}
var invalidInventoryToken = ssmFailure{"InvalidNextToken", "This inventory page is no longer available for the current request."}
