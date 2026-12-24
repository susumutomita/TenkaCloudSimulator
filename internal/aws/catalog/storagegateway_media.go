package catalog

import (
	"database/sql"
	"encoding/json"
	"net"
	"strings"
)

// ---- Tapes ----

func sgwTapeSize(q *request) (int64, error) {
	size, _ := q.input["TapeSizeInBytes"].(int64)
	if size%gib != 0 {
		return 0, sgwFault("DiskSizeNotGigAligned", "TapeSizeInBytes must be aligned by gigabyte (1024*1024*1024 bytes).")
	}
	if size < sgwTapeMin || size > sgwTapeMax {
		return 0, sgwFault("InvalidParameters", "A virtual tape holds 100 GiB to 15 TiB.")
	}
	return size, nil
}

// sgwPool resolves PoolId: GLACIER, DEEP_ARCHIVE or the ID of a custom tape
// pool of the Region, whose ARN is then authorized as well.
func (q *request) sgwPool() (string, error) {
	pool, ok := q.input["PoolId"].(string)
	if !ok || pool == "GLACIER" || pool == "DEEP_ARCHIVE" {
		return "", nil
	}
	arn := q.sgwARN("tapepool", pool)
	if err := q.authorize(arn); err != nil {
		return "", err
	}
	if _, found, err := q.sgwFind(q.readStore(), "tapePool", arn); err != nil || !found {
		if err != nil {
			return "", err
		}
		return "", sgwFault("InvalidParameters", "PoolId must be GLACIER, DEEP_ARCHIVE or the ID of a custom tape pool of this Region.")
	}
	return arn, nil
}

func sgwCreateTapes(q *request) (map[string]any, error) {
	size, err := sgwTapeSize(q)
	if err != nil {
		return nil, err
	}
	if err := q.sgwEncryption(); err != nil {
		return nil, err
	}
	gw, err := q.sgwGateway(dataText(q.input["GatewayARN"]))
	if err != nil {
		return nil, err
	}
	poolARN, err := q.sgwPool()
	if err != nil {
		return nil, err
	}
	if err := sgwRequireType(gw, "VTL"); err != nil {
		return nil, err
	}
	if err := sgwRequireCache(gw); err != nil {
		return nil, err
	}
	count := int64(1)
	var barcodes []string
	if q.op.Name == "CreateTapes" {
		count, _ = q.input["NumTapesToCreate"].(int64)
		prefix := dataText(q.input["TapeBarcodePrefix"])
		for len(barcodes) < int(count) {
			suffix, err := sgwRandom("0123456789ABCDEF", 8)
			if err != nil {
				return nil, err
			}
			barcodes = append(barcodes, prefix+suffix)
		}
	} else {
		barcodes = []string{dataText(q.input["TapeBarcode"])}
	}
	tags := q.sgwTags()
	if len(tags) > 0 {
		for _, barcode := range barcodes {
			if err := q.authorizeAction("storagegateway:AddTagsToResource", q.sgwARN("tape", barcode)); err != nil {
				return nil, err
			}
		}
	}
	fp := ""
	if q.op.Name == "CreateTapes" {
		fp = fingerprint(q.input, "ClientToken")
		if result, done, err := q.sgwReplay(q.readStore(), fp); err != nil || done {
			if err != nil {
				return nil, err
			}
			var arns []any
			if err := json.Unmarshal([]byte(result), &arns); err != nil {
				return nil, err
			}
			return map[string]any{"TapeARNs": arns}, nil
		}
	}
	now := q.now()
	arns := make([]any, 0, len(barcodes))
	err = q.commit(func(tx *sql.Tx) error {
		fresh, err := q.sgwFresh(tx, gw)
		if err != nil {
			return err
		}
		if err := sgwRequireCache(fresh); err != nil {
			return err
		}
		if fp != "" {
			if result, done, err := q.sgwReplay(tx, fp); err != nil || done {
				if err == nil {
					err = json.Unmarshal([]byte(result), &arns)
				}
				return err
			}
		}
		tapes, err := list(tx, sgwModel, q.region, "tape", gw.ARN)
		if err != nil {
			return err
		}
		total := size * count
		for _, tape := range tapes {
			total += sgwInt(tape.Document["TapeSizeInBytes"])
		}
		if len(tapes)+int(count) > sgwTapesPerGateway || total > sgwTapeBytesPerGW {
			return sgwFault("MaximumTapeCartridgeCountExceeded", "A gateway holds at most 1,500 virtual tapes and 1 PiB of tapes.")
		}
		var used int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_storagegateway_barcodes WHERE region=?", q.region).Scan(&used); err != nil {
			return err
		}
		if used+len(barcodes) > sgwBarcodesPerReg {
			return sgwFault("", "The simulator records at most %d barcodes per Region.", sgwBarcodesPerReg)
		}
		for _, barcode := range barcodes {
			result, err := tx.ExecContext(q.ctx, "INSERT INTO aws_storagegateway_barcodes(region,barcode) VALUES(?,?) ON CONFLICT DO NOTHING", q.region, barcode)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				if err != nil {
					return err
				}
				return sgwFault("InvalidParameters", "The barcode %s was already used; barcodes cannot be reused.", barcode)
			}
			arn := q.sgwARN("tape", barcode)
			document := map[string]any{"TapeARN": arn, "TapeBarcode": barcode, "TapeCreatedDate": sgwTime(now), "TapeSizeInBytes": size,
				"TapeStatus": "AVAILABLE", "TapeUsedInBytes": int64(0), "GatewayARN": gw.ARN, "Worm": q.input["Worm"] == true}
			for _, member := range []string{"KMSKey", "PoolId"} {
				if value, ok := q.input[member]; ok {
					document[member] = value
				}
			}
			if poolARN != "" {
				if _, found, err := q.sgwFind(tx, "tapePool", poolARN); err != nil || !found {
					if err != nil {
						return err
					}
					return sgwFault("InvalidParameters", "The custom tape pool %s no longer exists.", dataText(q.input["PoolId"]))
				}
				document["PoolEntryDate"] = sgwTime(now)
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			if err := insertRow(tx, row{Service: sgwModel, Region: q.region, Kind: "tape", Parent: gw.ARN, ID: barcode, Name: barcode, ARN: arn, Document: document, Tags: tags, Seq: seq}); err != nil {
				return err
			}
			arns = append(arns, arn)
		}
		if fp == "" {
			return nil
		}
		data, err := json.Marshal(arns)
		if err != nil {
			return err
		}
		return q.sgwRemember(tx, fp, string(data))
	})
	if err != nil {
		return nil, err
	}
	if q.op.Name == "CreateTapes" {
		return map[string]any{"TapeARNs": arns}, nil
	}
	return map[string]any{"TapeARN": arns[0]}, nil
}

func sgwDescribeTapes(q *request) (map[string]any, error) {
	gw, err := q.sgwGateway(dataText(q.input["GatewayARN"]))
	if err != nil {
		return nil, err
	}
	if err := sgwRequireType(gw, "VTL"); err != nil {
		return nil, err
	}
	tapes, err := list(q.readStore(), sgwModel, q.region, "tape", gw.ARN)
	if err != nil {
		return nil, err
	}
	scope := ""
	if wanted, ok := q.input["TapeARNs"].([]any); ok {
		keep := map[string]bool{}
		for _, arn := range wanted {
			keep[dataText(arn)] = true
		}
		filtered := tapes[:0]
		for _, tape := range tapes {
			if keep[tape.ARN] {
				filtered = append(filtered, tape)
			}
		}
		tapes = filtered
		scope = fingerprint(map[string]any{"GatewayARN": gw.ARN, "TapeARNs": wanted})
	} else {
		scope = gw.ARN
	}
	page, next, err := q.sgwPage(tapes, sgwByARN, scope)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, tape := range page {
		items = append(items, tape.Document)
	}
	out := map[string]any{"Tapes": items}
	if next != "" {
		out["Marker"] = next
	}
	return q.sgwProject(out), nil
}

func sgwListTapes(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	tapes, err := q.sgwRegionRows("tape")
	if err != nil {
		return nil, err
	}
	scope := ""
	if wanted, ok := q.input["TapeARNs"].([]any); ok {
		keep := map[string]bool{}
		for _, arn := range wanted {
			keep[dataText(arn)] = true
		}
		filtered := tapes[:0]
		for _, tape := range tapes {
			if keep[tape.ARN] {
				filtered = append(filtered, tape)
			}
		}
		tapes = filtered
		scope = fingerprint(map[string]any{"TapeARNs": wanted})
	}
	page, next, err := q.sgwPage(tapes, sgwByARN, scope)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, tape := range page {
		items = append(items, tape.Document)
	}
	out := map[string]any{"TapeInfos": items}
	if next != "" {
		out["Marker"] = next
	}
	return q.sgwProject(out), nil
}

func sgwDeleteTape(q *request) (map[string]any, error) {
	arn := dataText(q.input["TapeARN"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	gw, err := q.sgwGateway(dataText(q.input["GatewayARN"]))
	if err != nil {
		return nil, err
	}
	tape, found, err := q.sgwFind(q.readStore(), "tape", arn)
	if err != nil {
		return nil, err
	}
	if !found || tape.Parent != gw.ARN {
		return nil, sgwFault("TapeCartridgeNotFound", "The tape %s is not a tape of the gateway.", arn)
	}
	if err := q.commit(func(tx *sql.Tx) error { return deleteRow(tx, tape) }); err != nil {
		return nil, err
	}
	return map[string]any{"TapeARN": arn}, nil
}

// ---- Cached volumes ----

func (q *request) sgwInterface(gw row) error {
	given := dataText(q.input["NetworkInterfaceId"])
	interfaces, _ := gw.Document["GatewayNetworkInterfaces"].([]any)
	for _, item := range interfaces {
		if iface, ok := item.(map[string]any); ok && iface["Ipv4Address"] == given {
			return nil
		}
	}
	return sgwFault("InvalidParameters", "NetworkInterfaceId must be an address of the gateway (%s).", sgwApplianceIPv4)
}

func sgwCreateVolume(q *request) (map[string]any, error) {
	size, _ := q.input["VolumeSizeInBytes"].(int64)
	if size < 1 || size > sgwVolumeMax {
		return nil, sgwFault("InvalidParameters", "A cached volume holds at most 32 TiB.")
	}
	if err := q.sgwEncryption(); err != nil {
		return nil, err
	}
	if err := q.sgwNoSource("SnapshotId", "SourceVolumeARN"); err != nil {
		return nil, err
	}
	gwARN := dataText(q.input["GatewayARN"])
	gw, err := q.sgwGateway(gwARN)
	if err != nil {
		return nil, err
	}
	if err := sgwRequireType(gw, "CACHED"); err != nil {
		return nil, err
	}
	if err := sgwRequireCache(gw); err != nil {
		return nil, err
	}
	if err := q.sgwInterface(gw); err != nil {
		return nil, err
	}
	id, err := sgwHexID("vol-")
	if err != nil {
		return nil, err
	}
	arn := gw.ARN + "/volume/" + id
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tags := q.sgwTags()
	if len(tags) > 0 {
		if err := q.authorizeAction("storagegateway:AddTagsToResource", arn); err != nil {
			return nil, err
		}
	}
	fp := fingerprint(q.input, "ClientToken")
	var out map[string]any
	if result, done, err := q.sgwReplay(q.readStore(), fp); err != nil || done {
		if err == nil {
			err = json.Unmarshal([]byte(result), &out)
		}
		return out, err
	}
	target := dataText(q.input["TargetName"])
	targetARN := gw.ARN + "/target/" + sgwTargetIQNPrefix + target
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.sgwFresh(tx, gw); err != nil {
			return err
		}
		if result, done, err := q.sgwReplay(tx, fp); err != nil || done {
			if err == nil {
				err = json.Unmarshal([]byte(result), &out)
			}
			return err
		}
		volumes, err := list(tx, sgwModel, q.region, "volume", gw.ARN)
		if err != nil {
			return err
		}
		// 32 volumes of at most 32 TiB never exceed the documented 1,024 TiB.
		for _, volume := range volumes {
			if volume.Document["TargetName"] == target {
				return sgwFault("TargetAlreadyExists", "The target name %s is used by another volume of the gateway.", target)
			}
		}
		if len(volumes) >= sgwVolumesPerGW {
			return sgwFault("MaximumVolumeCountExceeded", "A cached volume gateway holds at most 32 volumes.")
		}
		document := map[string]any{"VolumeARN": arn, "VolumeId": id, "VolumeType": "CACHED iSCSI", "VolumeStatus": "AVAILABLE",
			"VolumeAttachmentStatus": "ATTACHED", "VolumeSizeInBytes": size, "VolumeUsedInBytes": int64(0), "CreatedDate": sgwTime(q.now()),
			"TargetName": target, "GatewayARN": gw.ARN, "GatewayId": gw.ID,
			"VolumeiSCSIAttributes": map[string]any{"TargetARN": targetARN, "NetworkInterfaceId": q.input["NetworkInterfaceId"],
				"NetworkInterfacePort": int64(sgwISCSIPort), "LunNumber": int64(0), "ChapEnabled": false}}
		if value, ok := q.input["KMSKey"]; ok {
			document["KMSKey"] = value
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := insertRow(tx, row{Service: sgwModel, Region: q.region, Kind: "volume", Parent: gw.ARN, ID: id, Name: id, ARN: arn, Document: document, Tags: tags, Seq: seq}); err != nil {
			return err
		}
		out = map[string]any{"VolumeARN": arn, "TargetARN": targetARN}
		data, err := json.Marshal(out)
		if err != nil {
			return err
		}
		return q.sgwRemember(tx, fp, string(data))
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// sgwVolumeGateway is the gateway ARN a volume ARN names.
func sgwVolumeGateway(arn string) string {
	gateway, _, _ := strings.Cut(arn, "/volume/")
	return gateway
}

func sgwDescribeVolumes(q *request) (map[string]any, error) {
	given, _ := q.input["VolumeARNs"].([]any)
	gateway := ""
	for _, item := range given {
		arn := dataText(item)
		if gateway != "" && sgwVolumeGateway(arn) != gateway {
			return nil, sgwFault("InvalidParameters", "All volumes must be from the same gateway.")
		}
		gateway = sgwVolumeGateway(arn)
	}
	for _, item := range given {
		if err := q.authorize(dataText(item)); err != nil {
			return nil, err
		}
	}
	items := []row{}
	if gateway != "" {
		if _, err := q.sgwGatewayRead(q.readStore(), gateway); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, item := range given {
			arn := dataText(item)
			volume, found, err := q.sgwFind(q.readStore(), "volume", arn)
			if err != nil {
				return nil, err
			}
			if found && !seen[arn] {
				seen[arn] = true
				items = append(items, volume)
			}
		}
	}
	page, _, err := q.sgwPage(items, sgwByARN, "")
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(page))
	for _, volume := range page {
		out = append(out, volume.Document)
	}
	return q.sgwProject(map[string]any{"CachediSCSIVolumes": out}), nil
}

func sgwListVolumes(q *request) (map[string]any, error) {
	var volumes []row
	var err error
	scope := ""
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	gwARN, scoped := q.input["GatewayARN"].(string)
	if scoped {
		gw, err := q.sgwGatewayRead(q.readStore(), gwARN)
		if err != nil {
			return nil, err
		}
		if err := sgwRequireType(gw, "CACHED", "STORED"); err != nil {
			return nil, err
		}
		volumes, err = list(q.readStore(), sgwModel, q.region, "volume", gw.ARN)
		if err != nil {
			return nil, err
		}
		scope = gw.ARN
	} else {
		if volumes, err = q.sgwRegionRows("volume"); err != nil {
			return nil, err
		}
	}
	page, next, err := q.sgwPage(volumes, sgwByARN, scope)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, volume := range page {
		items = append(items, volume.Document)
	}
	out := map[string]any{"VolumeInfos": items}
	if scoped {
		out["GatewayARN"] = gwARN
	}
	if next != "" {
		out["Marker"] = next
	}
	return q.sgwProject(out), nil
}

func sgwDeleteVolume(q *request) (map[string]any, error) {
	arn := dataText(q.input["VolumeARN"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if _, err := q.sgwGatewayRead(q.readStore(), sgwVolumeGateway(arn)); err != nil {
		return nil, err
	}
	volume, found, err := q.sgwFind(q.readStore(), "volume", arn)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, sgwFault("VolumeNotFound", "The volume %s was not found.", arn)
	}
	if err := q.commit(func(tx *sql.Tx) error { return deleteRow(tx, volume) }); err != nil {
		return nil, err
	}
	return map[string]any{"VolumeARN": arn}, nil
}

// ---- NFS file shares ----

// sgwShareSettings validates and completes the stored NFS file share
// settings with the documented defaults. The random part of Path is what
// admits NFS clients.
func (q *request) sgwShareSettings() (map[string]any, string, error) {
	location := dataText(q.input["LocationARN"])
	match := sgwBucketARN.FindStringSubmatch(location)
	if match == nil || strings.Contains(match[1], "..") {
		return nil, "", sgwFault("NotSupported", "LocationARN must be an S3 bucket ARN, optionally followed by a prefix that ends with /; access points are not supported.")
	}
	bucket, prefix := match[1], match[2]
	name, named := q.input["FileShareName"].(string)
	if prefix != "" && !named {
		return nil, "", sgwFault("InvalidParameters", "FileShareName must be set when LocationARN has a prefix.")
	}
	if !named {
		name = bucket
	}
	if !sgwShareName.MatchString(name) {
		return nil, "", sgwFault("InvalidParameters", "FileShareName can only contain a-z, A-Z, 0-9, -, . and _.")
	}
	for _, client := range anyList(q.input["ClientList"]) {
		text := dataText(client)
		if net.ParseIP(text) == nil {
			if _, _, err := net.ParseCIDR(text); err != nil {
				return nil, "", sgwFault("InvalidParameters", "ClientList entries must be IP addresses or CIDR blocks.")
			}
		}
	}
	if squash, ok := q.input["Squash"]; ok && squash != "RootSquash" && squash != "NoSquash" && squash != "AllSquash" {
		return nil, "", sgwFault("InvalidParameters", "Squash must be RootSquash, NoSquash or AllSquash.")
	}
	if class, ok := q.input["DefaultStorageClass"]; ok && class != "S3_STANDARD" && class != "S3_INTELLIGENT_TIERING" && class != "S3_STANDARD_IA" && class != "S3_ONEZONE_IA" {
		return nil, "", sgwFault("InvalidParameters", "DefaultStorageClass must be S3_STANDARD, S3_INTELLIGENT_TIERING, S3_STANDARD_IA or S3_ONEZONE_IA.")
	}
	if cache, ok := q.input["CacheAttributes"].(map[string]any); ok {
		if ttl, set := cache["CacheStaleTimeoutInSeconds"].(int64); set && ttl != 0 && (ttl < 300 || ttl > 2592000) {
			return nil, "", sgwFault("InvalidParameters", "CacheStaleTimeoutInSeconds must be 0 or 300 to 2,592,000.")
		}
	}
	secret, err := sgwRandom("0123456789abcdef", 32)
	if err != nil {
		return nil, "", err
	}
	encryption, hasType := q.input["EncryptionType"].(string)
	kms, hasKMS := q.input["KMSEncrypted"].(bool)
	if !hasType {
		encryption = "SseS3"
		if kms {
			encryption = "SseKms"
		}
	}
	if hasKMS && kms != (encryption == "SseKms") || hasKMS && !kms && encryption == "DsseKms" {
		return nil, "", sgwFault("InvalidParameters", "KMSEncrypted and EncryptionType name different encryption methods.")
	}
	if _, hasKey := q.input["KMSKey"]; !hasKey && encryption != "SseS3" {
		return nil, "", sgwFault("InvalidParameters", "KMSKey must be set when KMSEncrypted is true or EncryptionType is SseKms or DsseKms.")
	}
	settings := map[string]any{
		"NFSFileShareDefaults": map[string]any{"FileMode": "0666", "DirectoryMode": "0777", "GroupId": int64(65534), "OwnerId": int64(65534)},
		"DefaultStorageClass":  "S3_STANDARD", "ObjectACL": "private", "ReadOnly": false, "GuessMIMETypeEnabled": true, "RequesterPays": false,
		"EncryptionType": encryption, "KMSEncrypted": encryption == "SseKms", "FileShareName": name, "Path": "/" + name + "-" + secret, "LocationARN": location,
	}
	if given, ok := q.input["NFSFileShareDefaults"].(map[string]any); ok {
		defaults := settings["NFSFileShareDefaults"].(map[string]any)
		for k, v := range given {
			defaults[k] = v
		}
	}
	for _, member := range []string{"KMSKey", "Role", "DefaultStorageClass", "ObjectACL", "ClientList", "Squash", "ReadOnly", "GuessMIMETypeEnabled",
		"RequesterPays", "CacheAttributes", "NotificationPolicy", "VPCEndpointDNSName", "BucketRegion", "AuditDestinationARN"} {
		if value, ok := q.input[member]; ok {
			settings[member] = value
		}
	}
	return settings, bucket, nil
}

func sgwShareBucket(r row) string {
	match := sgwBucketARN.FindStringSubmatch(dataText(r.Document["LocationARN"]))
	if match == nil {
		return ""
	}
	return match[1]
}

func sgwCreateShare(q *request) (map[string]any, error) {
	settings, bucket, err := q.sgwShareSettings()
	if err != nil {
		return nil, err
	}
	gw, err := q.sgwGateway(dataText(q.input["GatewayARN"]))
	if err != nil {
		return nil, err
	}
	if err := sgwRequireType(gw, "FILE_S3"); err != nil {
		return nil, err
	}
	id, err := sgwHexID("share-")
	if err != nil {
		return nil, err
	}
	arn := q.sgwARN("share", id)
	tags := q.sgwTags()
	if len(tags) > 0 {
		if err := q.authorizeAction("storagegateway:AddTagsToResource", arn); err != nil {
			return nil, err
		}
	}
	if err := q.authorizeAction("iam:PassRole", dataText(q.input["Role"])); err != nil {
		return nil, err
	}
	fp := fingerprint(q.input, "ClientToken")
	if result, done, err := q.sgwReplay(q.readStore(), fp); err != nil || done {
		if err != nil {
			return nil, err
		}
		return map[string]any{"FileShareARN": result}, nil
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.sgwFresh(tx, gw); err != nil {
			return err
		}
		if result, done, err := q.sgwReplay(tx, fp); err != nil || done {
			if err == nil {
				arn = result
			}
			return err
		}
		shares, err := listKind(tx, sgwModel, "fileShare")
		if err != nil {
			return err
		}
		count := 0
		for _, share := range shares {
			// The quota is "File shares per S3 bucket: 1" in each Region.
			if share.Region != q.region {
				continue
			}
			if share.Parent == gw.ARN {
				count++
			}
			if sgwShareBucket(share) == bucket {
				return sgwFault("InvalidParameters", "The bucket %s already backs a file share; the quota is one file share per S3 bucket.", bucket)
			}
		}
		if count >= sgwSharesPerGateway {
			return sgwFault("", "A gateway holds at most 50 file shares.")
		}
		document := map[string]any{"FileShareARN": arn, "FileShareId": id, "FileShareStatus": "AVAILABLE", "FileShareType": "NFS", "GatewayARN": gw.ARN}
		for k, v := range settings {
			document[k] = v
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := insertRow(tx, row{Service: sgwModel, Region: q.region, Kind: "fileShare", Parent: gw.ARN, ID: id, Name: dataText(settings["FileShareName"]), ARN: arn, Document: document, Tags: tags, Seq: seq}); err != nil {
			return err
		}
		return q.sgwRemember(tx, fp, arn)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FileShareARN": arn}, nil
}

func sgwDescribeShares(q *request) (map[string]any, error) {
	given, _ := q.input["FileShareARNList"].([]any)
	for _, item := range given {
		if err := q.authorize(dataText(item)); err != nil {
			return nil, err
		}
	}
	items := []any{}
	seen := map[string]bool{}
	for _, item := range given {
		arn := dataText(item)
		share, found, err := q.sgwFind(q.readStore(), "fileShare", arn)
		if err != nil {
			return nil, err
		}
		if found && !seen[arn] {
			seen[arn] = true
			document := map[string]any{}
			for k, v := range share.Document {
				document[k] = v
			}
			document["Tags"] = q.sgwRenderTags(share)
			items = append(items, document)
		}
	}
	return q.sgwProject(map[string]any{"NFSFileShareInfoList": items}), nil
}

func sgwListShares(q *request) (map[string]any, error) {
	var shares []row
	scope := ""
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if gwARN, ok := q.input["GatewayARN"].(string); ok {
		gw, err := q.sgwGatewayRead(q.readStore(), gwARN)
		if err != nil {
			return nil, err
		}
		if err := sgwRequireType(gw, "FILE_S3"); err != nil {
			return nil, err
		}
		if shares, err = list(q.readStore(), sgwModel, q.region, "fileShare", gw.ARN); err != nil {
			return nil, err
		}
		scope = gw.ARN
	} else {
		var err error
		if shares, err = q.sgwRegionRows("fileShare"); err != nil {
			return nil, err
		}
	}
	page, next, err := q.sgwPage(shares, sgwByARN, scope)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(page))
	for _, share := range page {
		items = append(items, share.Document)
	}
	out := map[string]any{"FileShareInfoList": items}
	if marker, ok := q.input["Marker"]; ok {
		out["Marker"] = marker
	}
	if next != "" {
		out["NextMarker"] = next
	}
	return q.sgwProject(out), nil
}

func sgwDeleteShare(q *request) (map[string]any, error) {
	arn := dataText(q.input["FileShareARN"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	share, found, err := q.sgwFind(q.readStore(), "fileShare", arn)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, sgwFault("", "The file share %s was not found.", arn)
	}
	if err := q.commit(func(tx *sql.Tx) error { return deleteRow(tx, share) }); err != nil {
		return nil, err
	}
	return map[string]any{"FileShareARN": arn}, nil
}
