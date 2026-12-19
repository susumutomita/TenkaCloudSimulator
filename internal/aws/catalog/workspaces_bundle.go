package catalog

import (
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Ingestion processes the simulator imports. BYOL_GRAPHICS and
// BYOL_GRAPHICSPRO name retired bundles (Graphics is not supported as of
// November 30, 2023; GraphicsPro reached end of life on October 31, 2025), and
// the _BYOP values are only supported by Amazon WorkSpaces Core after
// allow-listing (ImportWorkspaceImage API reference).
var wspIngestion = []string{"BYOL_REGULAR", "BYOL_REGULAR_WSP", "BYOL_GRAPHICS_G4DN", "BYOL_GRAPHICS_G4DN_WSP"}

// wspCapacity is a volume size in GiB written as a decimal integer. The
// official member is a free string; the simulator requires a number because
// it reports the sizes as the WorkSpace's integer volume sizes.
var wspCapacity = regexp.MustCompile(`^[1-9][0-9]{0,4}$`)

type wspImage struct {
	ID, Name, State string
	Changed         int64
	Doc             map[string]any
}

func wspScanImage(s scanner) (wspImage, error) {
	var i wspImage
	var raw string
	if err := s.Scan(&i.ID, &i.Name, &i.State, &i.Changed, &raw); err != nil {
		return i, err
	}
	doc, err := wspDecode(raw)
	i.Doc = doc
	return i, err
}

func (i wspImage) view(now time.Time) map[string]any {
	state, _ := wspSettled(i.State, i.Changed, now)
	out := map[string]any{}
	for k, v := range i.Doc {
		out[k] = v
	}
	out["ImageId"], out["Name"], out["State"] = i.ID, i.Name, state
	return out
}

const wspImageColumns = "id,name,state,changed,doc"

func (q *request) wspImportImage() (map[string]any, error) {
	if err := wspNoTags(q.input); err != nil {
		return nil, err
	}
	if _, ok := q.input["Applications"]; ok {
		return nil, wspInvalid("Microsoft Office subscriptions are not modelled, so Applications is refused.")
	}
	process := q.input["IngestionProcess"].(string)
	if !slices.Contains(wspIngestion, process) {
		return nil, wspInvalid("IngestionProcess %s is not served: the Graphics and GraphicsPro bundles are retired and the bring-your-own-protocol values belong to Amazon WorkSpaces Core.", process)
	}
	name, description := q.input["ImageName"].(string), q.input["ImageDescription"].(string)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	id, err := newID("alnum:9:wsi-", "")
	if err != nil {
		return nil, err
	}
	created := q.now()
	doc := map[string]any{
		"Description": description, "OperatingSystem": map[string]any{"Type": "WINDOWS"}, "RequiredTenancy": "DEDICATED",
		"Created": created.Format(time.RFC3339Nano), "OwnerAccountId": q.e.cfg.Account,
		"Ec2ImageId": q.input["Ec2ImageId"], "IngestionProcess": process,
	}
	err = q.commit(func(tx *sql.Tx) error {
		var count, named int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*), count(CASE WHEN name=? THEN 1 END) FROM aws_wsp_images WHERE region=?", name, q.region).Scan(&count, &named); err != nil {
			return err
		}
		if named > 0 {
			return wspExists("An image named %s already exists in this Region.", name)
		}
		if count >= wspQuotaImages {
			return wspLimit("This Region already has %d images, the documented quota.", wspQuotaImages)
		}
		raw, err := wspEncode(doc)
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wsp_images(region,id,name,state,changed,doc) VALUES(?,?,?,'PENDING',?,?)", q.region, id, name, created.UnixMilli(), raw))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"ImageId": id}, nil
}

func (q *request) wspDescribeImages() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	size, after, err := q.wspPageInput("MaxResults")
	if err != nil {
		return nil, err
	}
	ids := wspStrings(q.input["ImageIds"])
	items := []map[string]any{}
	// No image is shared with this account: image permissions are not served.
	if q.input["ImageType"] != "SHARED" {
		err = q.wspRead(func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(q.ctx, "SELECT "+wspImageColumns+" FROM aws_wsp_images WHERE region=? ORDER BY id", q.region)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				image, err := wspScanImage(rows)
				if err != nil {
					return err
				}
				if len(ids) == 0 || slices.Contains(ids, image.ID) {
					items = append(items, image.view(q.now()))
				}
			}
			return rows.Err()
		})
		if err != nil {
			return nil, err
		}
	}
	out := map[string]any{}
	wspPage(items, "ImageId", size, after, out, "Images")
	return out, nil
}

func (q *request) wspDeleteImage() (map[string]any, error) {
	id := q.input["ImageId"].(string)
	if err := q.authorize(q.wspARN("workspaceimage", id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		image, err := wspScanImage(tx.QueryRowContext(q.ctx, "SELECT "+wspImageColumns+" FROM aws_wsp_images WHERE region=? AND id=?", q.region, id))
		if errors.Is(err, sql.ErrNoRows) {
			return wspMissing(id, "The image %s does not exist.", id)
		}
		if err != nil {
			return err
		}
		if state, _ := wspSettled(image.State, image.Changed, q.now()); state != "AVAILABLE" {
			return wspBadState("The image %s is %s; it can be deleted once its import has finished.", id, state)
		}
		var bundles int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_wsp_bundles WHERE region=? AND image=?", q.region, id).Scan(&bundles); err != nil {
			return err
		}
		if bundles > 0 {
			return wspAssociated("The image %s is used by %d bundles; delete them first.", id, bundles)
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_wsp_images WHERE region=? AND id=?", q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

type wspBundle struct {
	ID, Name, Image string
	Doc             map[string]any
}

func wspScanBundle(s scanner) (wspBundle, error) {
	var b wspBundle
	var raw string
	if err := s.Scan(&b.ID, &b.Name, &b.Image, &raw); err != nil {
		return b, err
	}
	doc, err := wspDecode(raw)
	b.Doc = doc
	return b, err
}

func (b wspBundle) view() map[string]any {
	out := map[string]any{}
	for k, v := range b.Doc {
		out[k] = v
	}
	out["BundleId"], out["Name"], out["ImageId"], out["State"], out["BundleType"] = b.ID, b.Name, b.Image, "AVAILABLE", "REGULAR"
	return out
}

const wspBundleColumns = "id,name,image,doc"

// wspCompute is the compute type of a bundle document.
func wspCompute(doc map[string]any) string {
	compute, _ := doc["ComputeType"].(map[string]any)
	name, _ := compute["Name"].(string)
	return name
}

func (q *request) wspCreateBundle() (map[string]any, error) {
	if err := wspNoTags(q.input); err != nil {
		return nil, err
	}
	compute := wspCompute(q.input)
	if compute == "" {
		return nil, wspInvalid("ComputeType must name a compute type.")
	}
	if slices.Contains(wspRetiredCompute, compute) {
		return nil, wspInvalid("The %s compute type is retired and no longer offered.", compute)
	}
	doc := map[string]any{"ComputeType": map[string]any{"Name": compute}}
	for _, member := range []string{"UserStorage", "RootStorage"} {
		storage, ok := q.input[member].(map[string]any)
		if !ok {
			continue
		}
		capacity, _ := storage["Capacity"].(string)
		if !wspCapacity.MatchString(capacity) {
			return nil, wspInvalid("%s Capacity must be a whole number of GiB.", member)
		}
		doc[member] = map[string]any{"Capacity": capacity}
	}
	name, image := q.input["BundleName"].(string), q.input["ImageId"].(string)
	id, err := newID("alnum:9:wsb-", "")
	if err != nil {
		return nil, err
	}
	for _, arn := range []string{q.wspARN("workspacebundle", id), q.wspARN("workspaceimage", image)} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	now := q.now().Format(time.RFC3339Nano)
	doc["Description"], doc["Owner"], doc["CreationTime"], doc["LastUpdatedTime"] = q.input["BundleDescription"], q.e.cfg.Account, now, now
	bundle := wspBundle{ID: id, Name: name, Image: image, Doc: doc}
	err = q.commit(func(tx *sql.Tx) error {
		var count, named int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*), count(CASE WHEN name=? THEN 1 END) FROM aws_wsp_bundles WHERE region=?", name, q.region).Scan(&count, &named); err != nil {
			return err
		}
		if named > 0 {
			return wspExists("A bundle named %s already exists in this Region.", name)
		}
		if count >= wspQuotaBundles {
			return wspLimit("This Region already has %d custom bundles, the documented quota.", wspQuotaBundles)
		}
		found, err := wspScanImage(tx.QueryRowContext(q.ctx, "SELECT "+wspImageColumns+" FROM aws_wsp_images WHERE region=? AND id=?", q.region, image))
		if errors.Is(err, sql.ErrNoRows) {
			return wspMissing(image, "The image %s does not exist.", image)
		}
		if err != nil {
			return err
		}
		if state, _ := wspSettled(found.State, found.Changed, q.now()); state != "AVAILABLE" {
			return wspUnavailable(image, "The image %s is %s; create the bundle once its import has finished.", image, state)
		}
		process, _ := found.Doc["IngestionProcess"].(string)
		// G4DN imports serve the Graphics.g4dn compute types, the others every
		// other offered type (ImportWorkspaceImage IngestionProcess).
		if strings.Contains(process, "G4DN") != strings.HasSuffix(compute, "_G4DN") {
			return wspInvalid("The image %s was imported with %s, which does not serve the %s compute type.", image, process, compute)
		}
		raw, err := wspEncode(doc)
		if err != nil {
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_wsp_bundles(region,id,name,image,doc) VALUES(?,?,?,?,?)", q.region, id, name, image, raw))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"WorkspaceBundle": bundle.view()}, nil
}

func (q *request) wspDescribeBundles() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if owner, ok := q.input["Owner"].(string); ok {
		if owner == "AMAZON" {
			return nil, wspInvalid("The simulator does not serve the bundles provided by Amazon Web Services; omit Owner to describe the bundles of this account.")
		}
		return nil, wspInvalid("Owner must be AMAZON or omitted.")
	}
	_, after, err := q.wspPageInput("")
	if err != nil {
		return nil, err
	}
	ids := wspStrings(q.input["BundleIds"])
	items := []map[string]any{}
	err = q.wspRead(func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(q.ctx, "SELECT "+wspBundleColumns+" FROM aws_wsp_bundles WHERE region=? ORDER BY id", q.region)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			bundle, err := wspScanBundle(rows)
			if err != nil {
				return err
			}
			if len(ids) == 0 || slices.Contains(ids, bundle.ID) {
				items = append(items, bundle.view())
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	wspPage(items, "BundleId", wspPageSize, after, out, "Bundles")
	return out, nil
}

func (q *request) wspDeleteBundle() (map[string]any, error) {
	id, ok := q.input["BundleId"].(string)
	if !ok {
		return nil, wspInvalid("BundleId is required.")
	}
	if err := q.authorize(q.wspARN("workspacebundle", id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if err := q.wspPurge(tx); err != nil {
			return err
		}
		var exists int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_wsp_bundles WHERE region=? AND id=?", q.region, id).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return wspMissing(id, "The bundle %s does not exist.", id)
		}
		if n, err := q.wspLiveWorkspaces(tx, "bundle", id); err != nil || n > 0 {
			if err == nil {
				err = wspAssociated("The bundle %s is used by %d WorkSpaces that are not terminated.", id, n)
			}
			return err
		}
		return exactlyOne(tx.ExecContext(q.ctx, "DELETE FROM aws_wsp_bundles WHERE region=? AND id=?", q.region, id))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
