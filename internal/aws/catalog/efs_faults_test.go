package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"testing"
	"time"
)

// Every EFS operation reports an injected storage failure as HTTP 500 and
// leaves every table as it was.
func TestEFSStorageFaultsAreReportedWithoutPartialState(t *testing.T) {
	legacy := "arn:aws:elasticfilesystem:us-east-1:000000000000:file-system/fs-00000000000000abc"
	type fixture struct{ fs, ap, mt string }
	cases := map[string]func(h *harness, f fixture) reply{
		"CreateFileSystem": func(h *harness, f fixture) reply {
			return efsDo(h, "POST", "/2015-02-01/file-systems", map[string]any{"CreationToken": "new", "Tags": []any{map[string]any{"Key": "Name", "Value": "n"}}})
		},
		"DescribeFileSystems": func(h *harness, f fixture) reply { return efsDo(h, "GET", "/2015-02-01/file-systems", nil) },
		"DescribeFileSystemsByID": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/file-systems?FileSystemId="+f.fs, nil)
		},
		"DescribeFileSystemsByToken": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/file-systems?CreationToken=legacy", nil)
		},
		"DescribeLegacyFileSystemByToken": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/file-systems?CreationToken=legacy&FileSystemId=fs-00000000000000abc", nil)
		},
		"UpdateFileSystem": func(h *harness, f fixture) reply {
			return efsDo(h, "PUT", "/2015-02-01/file-systems/"+f.fs, map[string]any{"ThroughputMode": "elastic"})
		},
		"UpdateFileSystemProtection": func(h *harness, f fixture) reply {
			return efsDo(h, "PUT", "/2015-02-01/file-systems/"+f.fs+"/protection", map[string]any{"ReplicationOverwriteProtection": "DISABLED"})
		},
		"DeleteFileSystem": func(h *harness, f fixture) reply {
			return efsDo(h, "DELETE", "/2015-02-01/file-systems/fs-00000000000000abc", nil)
		},
		"CreateAccessPoint": func(h *harness, f fixture) reply {
			return efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "new", "FileSystemId": f.fs})
		},
		"DescribeAccessPoints": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/access-points?FileSystemId="+f.fs, nil)
		},
		"DescribeAllAccessPoints": func(h *harness, f fixture) reply { return efsDo(h, "GET", "/2015-02-01/access-points", nil) },
		"DescribeAccessPointsByID": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/access-points?AccessPointId="+f.ap, nil)
		},
		"DeleteAccessPoint": func(h *harness, f fixture) reply { return efsDo(h, "DELETE", "/2015-02-01/access-points/"+f.ap, nil) },
		"CreateMountTarget": func(h *harness, f fixture) reply {
			return efsCreateMT(h, f.fs, subnetB, nil)
		},
		"DescribeMountTargets": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/mount-targets?FileSystemId="+f.fs, nil)
		},
		"DescribeMountTargetsByPoint": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/mount-targets?AccessPointId="+f.ap, nil)
		},
		"DescribeMountTargetsByTarget": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/mount-targets?MountTargetId="+f.mt, nil)
		},
		"DescribeMountTargetSecurityGroups": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/mount-targets/"+f.mt+"/security-groups", nil)
		},
		"ModifyMountTargetSecurityGroups": func(h *harness, f fixture) reply {
			return efsDo(h, "PUT", "/2015-02-01/mount-targets/"+f.mt+"/security-groups", map[string]any{"SecurityGroups": []any{"sg-00000002"}})
		},
		"DeleteMountTarget": func(h *harness, f fixture) reply { return efsDo(h, "DELETE", "/2015-02-01/mount-targets/"+f.mt, nil) },
		"TagResource": func(h *harness, f fixture) reply {
			return efsDo(h, "POST", "/2015-02-01/resource-tags/"+f.ap, map[string]any{"Tags": []any{map[string]any{"Key": "k", "Value": "v"}}})
		},
		"UntagResource": func(h *harness, f fixture) reply {
			return efsDo(h, "DELETE", "/2015-02-01/resource-tags/"+f.fs+"?tagKeys=Name", nil)
		},
		"ListTagsForResource": func(h *harness, f fixture) reply {
			return efsDo(h, "GET", "/2015-02-01/resource-tags/"+url.PathEscape(legacy), nil)
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
				n := &efsNet{subnets: map[string]EFSSubnet{
					"us-east-1/" + subnetA: {VPCID: "vpc-1", AvailabilityZone: "us-east-1a", CIDR: "10.0.1.0/24"},
					"us-east-1/" + subnetB: {VPCID: "vpc-1", AvailabilityZone: "us-east-1b", CIDR: "10.0.2.0/24"}},
					groups: map[string]string{"us-east-1/sg-00000001": "vpc-1", "us-east-1/sg-00000002": "vpc-1"}}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: efsAccount, DefaultPrincipal: "simulator-admin",
					Authorize: h.policy.authorize, Now: func() time.Time { return h.now }, EFSNetwork: n.resolve}, []*Service{efs})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				var f fixture
				f.fs = str(efsCreateFS(t, h, "fault", map[string]any{"Tags": []any{map[string]any{"Key": "Name", "Value": "n"}}})["FileSystemId"])
				f.ap = str(efsDo(h, "POST", "/2015-02-01/access-points", map[string]any{"ClientToken": "c", "FileSystemId": f.fs}).body["AccessPointId"])
				f.mt = str(efsCreateMT(h, f.fs, subnetA, nil).body["MountTargetId"])
				inject(t, db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('efs','us-east-1','fileSystem','','fs-00000000000000abc','fs-00000000000000abc','`+legacy+`',
					'{"CreationTime":"2026-11-06T12:00:00Z","Encrypted":false,"FileSystemArn":"`+legacy+`","FileSystemId":"fs-00000000000000abc","LifeCycleState":"available","NumberOfMountTargets":0,"OwnerId":"000000000000","PerformanceMode":"generalPurpose","ThroughputMode":"bursting"}','{"k":"v"}',900,1)`,
					`INSERT INTO aws_catalog_idempotency VALUES('efs','us-east-1','CreateFileSystem','legacy','x','`+legacy+`',1793966400)`)
				return func(context.Context) error {
					r := call(h, f)
					if r.status < 300 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s: %s", name, r.raw)
				}
			})
		})
	}
}
