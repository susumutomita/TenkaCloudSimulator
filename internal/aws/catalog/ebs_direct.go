package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"time"
)

// The EBS direct APIs read and write the blocks of the snapshots that the
// Amazon EC2 API lists. State and rules are in ebs_store.go.

const ebsModel = "ebs"

// ebsBlockHeld is how long the documentation says a block token is valid.
const ebsBlockHeld = 7 * 24 * time.Hour

var elasticBlockStore = &Service{
	Model: ebsModel, Title: "Amazon Elastic Block Store", IAMPrefix: "ebs", Issues: []int{275},
	Ops: []Op{
		{Name: "StartSnapshot", Kind: Native, Handle: ebsStartSnapshot},
		{Name: "PutSnapshotBlock", Kind: Native, Handle: ebsPutSnapshotBlock, BodyLimit: EBSBlockBytes},
		{Name: "CompleteSnapshot", Kind: Native, Handle: ebsCompleteSnapshot},
		{Name: "GetSnapshotBlock", Kind: Native, Handle: ebsGetSnapshotBlock},
		{Name: "ListSnapshotBlocks", Kind: Native, Handle: ebsListSnapshotBlocks},
		{Name: "ListChangedBlocks", Kind: Native, Handle: ebsListChangedBlocks},
	},
	Bounds: []string{
		"These operations work on the same snapshots as the Amazon EC2 operations CreateSnapshot, CopySnapshot, DescribeSnapshots, DeleteSnapshot and CreateVolume. A block is 524,288 bytes and is stored in the team's SQLite database; PutSnapshotBlock refuses another length, and a body whose SHA-256 checksum is not x-amz-Checksum. Simulator limits per team, not AWS quotas: 500 snapshots, 128 written blocks per snapshot including those of its parent, and 64 blocks with different content (32 MiB), which snapshots and volumes share.",
		"StartSnapshot creates a pending snapshot of 1 to 65,536 GiB. With ParentSnapshotId it starts with the blocks of that completed snapshot, and VolumeSize must be at least that of the parent. A pending snapshot goes to the error state when no block arrives for Timeout minutes (10 to 4,320, default 60). Encrypted true and KmsKeyArn are refused with ValidationException, because blocks are stored unencrypted, and so is Encrypted with any value beside ParentSnapshotId. The same ClientToken with the same parameters returns the first snapshot, and with others answers ConflictException.",
		"CompleteSnapshot refuses a ChangedBlocksCount other than the number of blocks written since StartSnapshot, and a Checksum other than the LINEAR SHA-256 checksum of those blocks; the snapshot then stays pending. Otherwise it is completed at once and Status is completed, never pending. Blocks of a completed snapshot cannot change, and only completed snapshots can be read.",
		"ListSnapshotBlocks lists the written blocks only. ListChangedBlocks requires FirstSnapshotId and compares two snapshots of one lineage: a volume, its snapshots, volumes made from these, their copies in the same Region and their children by ParentSnapshotId. Block tokens name the snapshot, index and content and expire after 7 days, page tokens after one hour. They are not secrets and grant nothing: every request is authorized by its own IAM action.",
		"IAM checks ebs:<operation> on arn:aws:ec2:<region>::snapshot/<id>, for ListChangedBlocks on both snapshots, and ec2:CreateTags on the new snapshot when StartSnapshot has Tags. ServiceQuotaExceededException carries the only modeled reason, DEPENDENCY_SERVICE_QUOTA_EXCEEDED. Snapshots are neither shared nor archived, and there is no Recycle Bin.",
	},
}

// ebsInvalid is a ValidationException with one of its modeled reasons.
func ebsInvalid(reason, message string) error {
	return &fault{kind: "validation", code: "ValidationException", message: message, fields: map[string]any{"Reason": reason}}
}

// ebsErrorMembers fills the Reason that the model has on its exceptions, also
// for refusals of the shared request decoder and of IAM.
func ebsErrorMembers(code string, f *fault) map[string]any {
	if reason, ok := f.fields["Reason"]; ok {
		return map[string]any{"Reason": reason}
	}
	reason, ok := map[string]string{"ValidationException": "INVALID_PARAMETER_VALUE", "AccessDeniedException": "UNAUTHORIZED_ACCOUNT",
		"ResourceNotFoundException": "SNAPSHOT_NOT_FOUND", "ServiceQuotaExceededException": "DEPENDENCY_SERVICE_QUOTA_EXCEEDED"}[code]
	if !ok {
		return nil
	}
	return map[string]any{"Reason": reason}
}

// ebsFault turns an Amazon EC2 refusal of the store into the exception the
// direct APIs model for it.
func ebsFault(err error) error {
	var refused *EBSFailure
	if !errors.As(err, &refused) {
		return err
	}
	switch refused.Code {
	case "InvalidSnapshot.NotFound":
		return &fault{kind: "notfound", code: "ResourceNotFoundException", message: refused.Message}
	case "SnapshotLimitExceeded":
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: refused.Message}
	case "IdempotentParameterMismatch":
		return &fault{kind: "mismatch", code: "ConflictException", message: refused.Message}
	}
	return ebsInvalid("INVALID_PARAMETER_VALUE", refused.Message)
}

// ebsAuthorize checks the caller against the snapshot ARN before anything
// about the snapshot is read.
func (q *request) ebsAuthorize(member string) (string, error) {
	id := dataText(q.input[member])
	return id, q.authorize(EBSARN("snapshot", q.region, id))
}

// ebsReadable resolves a snapshot whose blocks can be read.
func (q *request) ebsReadable(id string) (EBSSnapshot, error) {
	s, err := ebsSnapshot(q.e.store.db, q.region, id, q.now())
	if err != nil {
		return s, ebsFault(err)
	}
	if s.State != EBSCompleted {
		return s, ebsInvalid("INVALID_SNAPSHOT_ID", "The snapshot "+id+" is "+s.State+"; only completed snapshots can be read.")
	}
	return s, nil
}

// ebsPending resolves a snapshot that still accepts blocks.
func ebsPending(tx *sql.Tx, region, id string, now time.Time) (EBSSnapshot, error) {
	s, err := ebsSnapshot(tx, region, id, now)
	if err != nil {
		return s, ebsFault(err)
	}
	if s.State != EBSPending {
		return s, ebsInvalid("INVALID_SNAPSHOT_ID", "The snapshot "+id+" is "+s.State+", not pending.")
	}
	return s, nil
}

func ebsStartSnapshot(q *request) (map[string]any, error) {
	s := EBSSnapshot{ID: NewEBSID("snapshot"), Region: q.region, VolumeID: ebsArbitraryVolume, ParentID: dataText(q.input["ParentSnapshotId"]),
		Description: dataText(q.input["Description"]), Timeout: time.Hour, Tags: map[string]string{}}
	arn := EBSARN("snapshot", q.region, s.ID)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tags, _ := q.input["Tags"].([]any)
	if len(tags) > EBSTagLimit {
		return nil, ebsInvalid("INVALID_TAG", "A snapshot has at most 50 tags.")
	}
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		key := dataText(tag["Key"])
		if _, twice := s.Tags[key]; twice || key == "" || strings.HasPrefix(strings.ToLower(key), "aws:") {
			return nil, ebsInvalid("INVALID_TAG", "Tag keys are required and unique, and do not start with aws:.")
		}
		s.Tags[key] = dataText(tag["Value"])
	}
	if err := CheckEBSTags(s.Tags); err != nil {
		return nil, ebsInvalid("INVALID_TAG", err.(*EBSFailure).Message)
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("ec2:CreateTags", arn); err != nil {
			return nil, err
		}
	}
	if _, sent := q.input["Encrypted"]; sent && s.ParentID != "" {
		return nil, ebsInvalid("INVALID_PARAMETER_VALUE", "Encrypted and ParentSnapshotId cannot be specified in the same request.")
	}
	if q.input["Encrypted"] == true || q.input["KmsKeyArn"] != nil {
		return nil, ebsInvalid("INVALID_PARAMETER_VALUE", "The simulator stores blocks unencrypted: Encrypted must not be true and KmsKeyArn is not supported.")
	}
	if s.SizeGiB, _ = q.input["VolumeSize"].(int64); s.SizeGiB > 65536 {
		return nil, ebsInvalid("INVALID_VOLUME_SIZE", "VolumeSize is 1 to 65,536 GiB.")
	}
	if minutes, ok := q.input["Timeout"].(int64); ok {
		s.Timeout = time.Duration(minutes) * time.Minute
	}
	err := q.commit(func(tx *sql.Tx) (err error) {
		s, err = startEBSSnapshot(tx, q.now(), s, dataText(q.input["ClientToken"]))
		return ebsFault(err)
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{"SnapshotId": s.ID, "OwnerId": ebsAccount, "Status": s.State, "StartTime": s.Started, "VolumeSize": s.SizeGiB, "BlockSize": EBSBlockBytes, "SseType": "none"}
	if s.Description != "" {
		out["Description"] = s.Description
	}
	if s.ParentID != "" {
		out["ParentSnapshotId"] = s.ParentID
	}
	if len(s.Tags) > 0 {
		out["Tags"] = q.input["Tags"]
	}
	return out, nil
}

func ebsPutSnapshotBlock(q *request) (map[string]any, error) {
	id, err := q.ebsAuthorize("SnapshotId")
	if err != nil {
		return nil, err
	}
	data, _ := q.input["BlockData"].([]byte)
	if q.input["DataLength"] != int64(EBSBlockBytes) || len(data) != EBSBlockBytes {
		return nil, ebsInvalid("INVALID_BLOCK", "A block and x-amz-Data-Length must be 524288 bytes.")
	}
	sum := sha256.Sum256(data)
	checksum := base64.StdEncoding.EncodeToString(sum[:])
	if q.input["Checksum"] != checksum {
		return nil, ebsInvalid("INVALID_BLOCK", "x-amz-Checksum is not the Base64 SHA-256 checksum of the block data.")
	}
	block, _ := q.input["BlockIndex"].(int64)
	err = q.commit(func(tx *sql.Tx) error {
		s, err := ebsPending(tx, q.region, id, q.now())
		if err != nil {
			return err
		}
		if block >= s.SizeGiB*ebsBlocksPerGiB {
			return ebsInvalid("INVALID_BLOCK", "The block index is outside the volume size of the snapshot.")
		}
		return ebsFault(putEBSBlock(tx, q.now(), s, block, sum, data))
	})
	return map[string]any{"Checksum": checksum, "ChecksumAlgorithm": "SHA256"}, err
}

func ebsCompleteSnapshot(q *request) (map[string]any, error) {
	id, err := q.ebsAuthorize("SnapshotId")
	if err != nil {
		return nil, err
	}
	sent := 0
	for _, member := range []string{"Checksum", "ChecksumAlgorithm", "ChecksumAggregationMethod"} {
		if q.input[member] != nil {
			sent++
		}
	}
	if sent != 0 && sent != 3 {
		return nil, ebsInvalid("INVALID_PARAMETER_VALUE", "Send Checksum, ChecksumAlgorithm and ChecksumAggregationMethod together.")
	}
	err = q.commit(func(tx *sql.Tx) error {
		s, err := ebsPending(tx, q.region, id, q.now())
		if err != nil {
			return err
		}
		blocks, err := ebsBlocks(tx, id)
		if err != nil {
			return err
		}
		// LINEAR: the checksum of the block checksums in ascending index order.
		written, linear := int64(0), sha256.New()
		for _, block := range blocks {
			if block.changed {
				written++
				linear.Write(block.checksum)
			}
		}
		if q.input["ChangedBlocksCount"] != written {
			return ebsInvalid("INVALID_PARAMETER_VALUE", "ChangedBlocksCount is not the number of blocks written to the snapshot.")
		}
		if sent != 0 && q.input["Checksum"] != base64.StdEncoding.EncodeToString(linear.Sum(nil)) {
			return ebsInvalid("INVALID_PARAMETER_VALUE", "Checksum is not the LINEAR SHA-256 checksum of the blocks written to the snapshot.")
		}
		s.State, s.Completed = EBSCompleted, q.now()
		return ebsUpdate(tx, id, s)
	})
	return map[string]any{"Status": EBSCompleted}, err
}

func ebsBlockScope(id string, checksum []byte) []string {
	return []string{"block", id, base64.StdEncoding.EncodeToString(checksum)}
}

// ebsBlockToken names one block of a snapshot with its content.
func (q *request) ebsBlockToken(id string, block ebsBlock) string {
	return EBSToken(ebsBlockScope(id, block.checksum), block.index, q.now().Add(ebsBlockHeld))
}

func ebsGetSnapshotBlock(q *request) (map[string]any, error) {
	id, err := q.ebsAuthorize("SnapshotId")
	if err != nil {
		return nil, err
	}
	if _, err := q.ebsReadable(id); err != nil {
		return nil, err
	}
	var checksum, data []byte
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT b.checksum, b.data FROM aws_ebs_block_map m JOIN aws_ebs_blocks b USING(checksum) WHERE m.owner=? AND m.block=?",
		id, q.input["BlockIndex"]).Scan(&checksum, &data)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	position, valid := EBSTokenPosition(ebsBlockScope(id, checksum), dataText(q.input["BlockToken"]), q.now())
	if err != nil || !valid || position != q.input["BlockIndex"] {
		return nil, ebsInvalid("INVALID_BLOCK_TOKEN", "The block token is expired or not one of this block of the snapshot.")
	}
	return map[string]any{"DataLength": EBSBlockBytes, "BlockData": data, "Checksum": base64.StdEncoding.EncodeToString(checksum), "ChecksumAlgorithm": "SHA256"}, nil
}

// ebsPage answers a listing with the entries from the requested position on.
// Each entry has its BlockIndex, in ascending order.
func (q *request) ebsPage(member string, scope []string, volume int64, entries []map[string]any) (map[string]any, error) {
	start, _ := q.input["StartingBlockIndex"].(int64)
	if token := dataText(q.input["NextToken"]); token != "" {
		var valid bool
		if start, valid = EBSTokenPosition(scope, token, q.now()); !valid {
			return nil, ebsInvalid("INVALID_PAGE_TOKEN", "The page token is expired or belongs to another request.")
		}
	}
	first := slices.IndexFunc(entries, func(entry map[string]any) bool { return entry["BlockIndex"].(int64) >= start })
	if first < 0 {
		first = len(entries)
	}
	out := map[string]any{"VolumeSize": volume, "BlockSize": EBSBlockBytes, "ExpiryTime": q.now().Add(ebsBlockHeld)}
	entries = entries[first:]
	if size, ok := q.input["MaxResults"].(int64); ok && int64(len(entries)) > size {
		out["NextToken"] = EBSToken(scope, entries[size]["BlockIndex"].(int64), q.now().Add(ebsTokenHeld))
		entries = entries[:size]
	}
	list := make([]any, len(entries))
	for i, entry := range entries {
		list[i] = entry
	}
	out[member] = list
	return out, nil
}

func ebsListSnapshotBlocks(q *request) (map[string]any, error) {
	id, err := q.ebsAuthorize("SnapshotId")
	if err != nil {
		return nil, err
	}
	s, err := q.ebsReadable(id)
	if err != nil {
		return nil, err
	}
	blocks, err := ebsBlocks(q.e.store.db, id)
	if err != nil {
		return nil, err
	}
	entries := make([]map[string]any, len(blocks))
	for i, block := range blocks {
		entries[i] = map[string]any{"BlockIndex": block.index, "BlockToken": q.ebsBlockToken(id, block)}
	}
	return q.ebsPage("Blocks", []string{"blocks", id}, s.SizeGiB, entries)
}

func ebsListChangedBlocks(q *request) (map[string]any, error) {
	if q.input["FirstSnapshotId"] == nil {
		return nil, ebsInvalid("INVALID_PARAMETER_VALUE", "FirstSnapshotId must be specified with SecondSnapshotId.")
	}
	var snapshots [2]EBSSnapshot
	var ids [2]string
	var err error
	for i, member := range []string{"FirstSnapshotId", "SecondSnapshotId"} {
		if ids[i], err = q.ebsAuthorize(member); err != nil {
			return nil, err
		}
	}
	changed := map[int64]map[string]any{}
	contents := map[int64]string{}
	for i, id := range ids {
		if snapshots[i], err = q.ebsReadable(id); err != nil {
			return nil, err
		}
		blocks, err := ebsBlocks(q.e.store.db, id)
		if err != nil {
			return nil, err
		}
		for _, block := range blocks {
			if i == 1 && contents[block.index] == string(block.checksum) {
				delete(changed, block.index)
				continue
			}
			if changed[block.index] == nil {
				changed[block.index] = map[string]any{"BlockIndex": block.index}
			}
			contents[block.index] = string(block.checksum)
			changed[block.index][[]string{"FirstBlockToken", "SecondBlockToken"}[i]] = q.ebsBlockToken(id, block)
		}
	}
	if snapshots[0].Lineage != snapshots[1].Lineage {
		return nil, ebsInvalid("UNRELATED_SNAPSHOTS", "The snapshots do not share a volume or snapshot lineage.")
	}
	entries := make([]map[string]any, 0, len(changed))
	for _, entry := range changed {
		entries = append(entries, entry)
	}
	slices.SortFunc(entries, func(a, b map[string]any) int { return int(a["BlockIndex"].(int64) - b["BlockIndex"].(int64)) })
	return q.ebsPage("ChangedBlocks", []string{"changed", ids[0], ids[1]}, snapshots[1].SizeGiB, entries)
}
