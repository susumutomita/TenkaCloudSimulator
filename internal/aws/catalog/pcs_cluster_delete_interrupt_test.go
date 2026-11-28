package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

func TestPCSDeleteClusterRealStagedCancellationAndDeadline(t *testing.T) {
	for _, phase := range []string{"resource", "receipt"} {
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(phase+"/"+cause.Error(), func(t *testing.T) {
				path := t.TempDir() + "/owner.sqlite"
				owner, h := pcsContextTeam(t, path)
				pcsContextGrant(t, owner)
				peerOwner, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
				pcsContextGrant(t, peerOwner)
				made := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-interrupted"))
				expect(t, made, 200, "")
				cluster := made.body["cluster"].(map[string]any)
				sibling := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-retained"))
				expect(t, sibling, 200, "")
				siblingID := str(sibling.body["cluster"].(map[string]any)["id"])
				expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-peer")), 200, "")
				before, peerBefore := pcsContextFrame(t, h.db), pcsContextFrame(t, peer.db)
				var ctx context.Context
				var stop context.CancelFunc
				staged, active, hits := false, false, 0
				conn, err := h.db.Conn(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				err = conn.Raw(func(raw any) error {
					return raw.(sqlitedriver.Conn).Raw().CreateFunction("interrupt_cluster_delete", 4, 0, func(result sqlite3.Context, args ...sqlite3.Value) {
						hits++
						active = ctx.Err() == nil
						expectedReceipt := int64(0)
						if phase == "receipt" {
							expectedReceipt = 1
						}
						staged = args[0].Text() == cluster["arn"] && args[1].Int64() == 0 && args[2].Int64() == expectedReceipt && args[3].Int64() == 1
						if cause == context.Canceled {
							stop()
						}
						<-ctx.Done()
						result.ResultNull()
					})
				})
				if err == nil {
					if phase == "resource" {
						_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`CREATE TEMP TRIGGER interrupt_retirement AFTER DELETE ON aws_catalog_resources WHEN OLD.service='pcs' AND OLD.id='%s' BEGIN
       SELECT interrupt_cluster_delete(OLD.arn,(SELECT count(*) FROM aws_catalog_resources WHERE arn=OLD.arn),(SELECT count(*) FROM aws_catalog_idempotency WHERE operation='DeleteCluster' AND token='delete-interrupted-token'),(SELECT count(*) FROM aws_catalog_resources WHERE id='%s')); END`, cluster["id"], siblingID))
					} else {
						_, err = conn.ExecContext(t.Context(), fmt.Sprintf(`CREATE TEMP TRIGGER interrupt_retirement AFTER INSERT ON aws_catalog_idempotency WHEN NEW.service='pcs' AND NEW.operation='DeleteCluster' AND NEW.token='delete-interrupted-token' BEGIN
       SELECT interrupt_cluster_delete(NEW.arn,(SELECT count(*) FROM aws_catalog_resources WHERE arn=NEW.arn),(SELECT count(*) FROM aws_catalog_idempotency WHERE service=NEW.service AND region=NEW.region AND operation=NEW.operation AND token=NEW.token),(SELECT count(*) FROM aws_catalog_resources WHERE id='%s')); END`, siblingID))
					}
				}
				closeErr := conn.Close()
				if err != nil || closeErr != nil {
					t.Fatal(err, closeErr)
				}
				if cause == context.Canceled {
					ctx, stop = context.WithCancel(t.Context())
				} else {
					ctx, stop = context.WithTimeout(t.Context(), time.Second)
				}
				defer stop()
				input := map[string]any{"clusterIdentifier": cluster["id"], "clientToken": "delete-interrupted-token"}
				data, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequestWithContext(ctx, "POST", "/", bytes.NewReader(data))
				req.Header.Set("X-Amz-Target", h.binding("pcs").model.Metadata.TargetPrefix+".DeleteCluster")
				req.Header.Set("Content-Type", "application/x-amz-json-1.0")
				sign(req, "pcs", "us-east-1")
				started := time.Now()
				result := h.do(req)
				if !staged || !active || hits != 1 || !errors.Is(ctx.Err(), cause) {
					t.Fatalf("no actual active %s cut: staged=%v active=%v hits=%d cause=%v", phase, staged, active, hits, ctx.Err())
				}
				if cause == context.DeadlineExceeded && time.Since(started) < 900*time.Millisecond {
					t.Fatal("deadline did not genuinely elapse")
				}
				if result.status < 400 {
					t.Fatal("interrupted retirement acknowledged success")
				}
				if err := owner.Close(); err != nil {
					t.Fatal(err)
				}
				_, resumed := pcsContextTeam(t, path)
				if !reflect.DeepEqual(before, pcsContextFrame(t, resumed.db)) || !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
					t.Fatal("interrupted retirement changed reopened owner or peer")
				}
				expect(t, resumed.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": cluster["id"]}), 200, "")
				retry := resumed.json1("pcs", "DeleteCluster", input)
				expect(t, retry, 200, "")
				if retry.raw != "" {
					t.Fatal("repaired retirement returned a body")
				}
				expect(t, resumed.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": cluster["id"]}), 400, "ResourceNotFoundException")
				if !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
					t.Fatal("repair changed peer")
				}
			})
		}
	}
}

func TestPCSDeleteClusterPhysicalFailureAndRepair(t *testing.T) {
	for _, mode := range []string{"abort", "ignore", "restore", "receipt-removed", "receipt-rewritten", "sibling-mutated", "readback", "commit"} {
		t.Run(mode, func(t *testing.T) {
			owner, h := pcsContextTeam(t, t.TempDir()+"/owner.sqlite")
			pcsContextGrant(t, owner)
			peerOwner, peer := pcsContextTeam(t, t.TempDir()+"/peer.sqlite")
			pcsContextGrant(t, peerOwner)
			made := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-fault"))
			expect(t, made, 200, "")
			cluster := made.body["cluster"].(map[string]any)
			sibling := h.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-fault-sibling"))
			expect(t, sibling, 200, "")
			siblingID := str(sibling.body["cluster"].(map[string]any)["id"])
			expect(t, peer.json1("pcs", "CreateCluster", pcsClusterTagInput("delete-fault-peer")), 200, "")
			// Failure must also restore physically pruned expired local history.
			if _, err := h.db.Exec("INSERT INTO aws_catalog_idempotency(service,region,operation,token,fingerprint,arn,created) VALUES('codeconnections','us-west-2','CreateConnection','expired-owned-history',?,'arn:aws:codeconnections:us-west-2:000000000000:connection/00000000-0000-4000-8000-000000000001',?)", strings.Repeat("0", 64), h.engine.cfg.Now().Unix()-idempotencyLifetime-60); err != nil {
				t.Fatal(err)
			}
			before, peerBefore := pcsContextFrame(t, h.db), pcsContextFrame(t, peer.db)
			input := map[string]any{"clusterIdentifier": cluster["id"], "clientToken": "delete-fault-token"}
			deleted, receipt, faultObserved := false, false, false
			conn, err := h.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error {
				c := raw.(sqlitedriver.Conn).Raw()
				if err := c.CreateFunction("observe_retirement", 3, 0, func(result sqlite3.Context, args ...sqlite3.Value) {
					if args[0].Int64() == 0 {
						deleted = true
					}
					if args[0].Int64() == 0 && args[1].Int64() == 1 {
						receipt = true
					}
					if args[2].Int64() != 1 {
						t.Error("sibling absent during real retirement")
					}
					result.ResultNull()
				}); err != nil {
					return err
				}
				if mode == "readback" || mode == "commit" {
					return c.SetAuthorizer(func(action sqlite3.AuthorizerActionCode, a, b, _, _ string) sqlite3.AuthorizerReturnCode {
						if deleted && receipt && ((mode == "readback" && action == sqlite3.AUTH_READ && a == "aws_catalog_resources" && b == "arn") || (mode == "commit" && action == sqlite3.AUTH_TRANSACTION && a == "COMMIT")) {
							faultObserved = true
							return sqlite3.AUTH_DENY
						}
						return sqlite3.AUTH_OK
					})
				}
				return nil
			})
			witness := fmt.Sprintf(`SELECT observe_retirement((SELECT count(*) FROM aws_catalog_resources WHERE arn='%s'),(SELECT count(*) FROM aws_catalog_idempotency WHERE operation='DeleteCluster' AND token='delete-fault-token'),(SELECT count(*) FROM aws_catalog_resources WHERE id='%s'));`, cluster["arn"], siblingID)
			if err == nil {
				var statements []string
				switch mode {
				case "abort":
					statements = []string{`CREATE TEMP TRIGGER fault_delete BEFORE DELETE ON aws_catalog_resources WHEN OLD.name='delete-fault' BEGIN SELECT RAISE(ABORT,'owned delete abort'); END`}
				case "ignore":
					statements = []string{`CREATE TEMP TRIGGER fault_delete BEFORE DELETE ON aws_catalog_resources WHEN OLD.name='delete-fault' BEGIN SELECT RAISE(IGNORE); END`}
				case "restore":
					statements = []string{`CREATE TEMP TRIGGER fault_delete AFTER DELETE ON aws_catalog_resources WHEN OLD.name='delete-fault' BEGIN ` + witness + ` INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES(OLD.service,OLD.region,OLD.kind,OLD.parent,OLD.id,OLD.name,OLD.arn,OLD.document,OLD.tags,OLD.seq,OLD.generation); END`}
				case "sibling-mutated":
					statements = []string{`CREATE TEMP TRIGGER fault_delete AFTER DELETE ON aws_catalog_resources WHEN OLD.name='delete-fault' BEGIN ` + witness + fmt.Sprintf(` UPDATE aws_catalog_resources SET tags='{"unexpected":"changed"}' WHERE id='%s'; END`, siblingID)}
				default:
					statements = []string{`CREATE TEMP TRIGGER fault_delete AFTER DELETE ON aws_catalog_resources WHEN OLD.name='delete-fault' BEGIN ` + witness + ` END`}
					body := witness
					if mode == "receipt-removed" {
						body += ` DELETE FROM aws_catalog_idempotency WHERE service=NEW.service AND region=NEW.region AND operation=NEW.operation AND token=NEW.token;`
					}
					if mode == "receipt-rewritten" {
						body += ` UPDATE aws_catalog_idempotency SET fingerprint='damaged' WHERE service=NEW.service AND region=NEW.region AND operation=NEW.operation AND token=NEW.token;`
					}
					statements = append(statements, `CREATE TEMP TRIGGER fault_receipt AFTER INSERT ON aws_catalog_idempotency WHEN NEW.service='pcs' AND NEW.operation='DeleteCluster' AND NEW.token='delete-fault-token' BEGIN `+body+` END`)
				}
				for _, statement := range statements {
					if _, err = conn.ExecContext(t.Context(), statement); err != nil {
						break
					}
				}
			}
			closeErr := conn.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			result := h.json1("pcs", "DeleteCluster", input)
			expect(t, result, 500, "InternalServerException")
			if mode != "abort" && mode != "ignore" && !deleted {
				t.Fatal("fault did not reach physically staged deletion")
			}
			if (mode == "readback" || mode == "commit") && (!receipt || !faultObserved) {
				t.Fatal("fault did not reach exact postpublication readback/commit")
			}
			conn, err = h.db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			err = conn.Raw(func(raw any) error { return raw.(sqlitedriver.Conn).Raw().SetAuthorizer(nil) })
			if err == nil {
				_, err = conn.ExecContext(t.Context(), "DROP TRIGGER IF EXISTS temp.fault_delete")
			}
			if err == nil {
				_, err = conn.ExecContext(t.Context(), "DROP TRIGGER IF EXISTS temp.fault_receipt")
			}
			closeErr = conn.Close()
			if err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			if !reflect.DeepEqual(before, pcsContextFrame(t, h.db)) || !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
				t.Fatal("physical failure changed owner/peer frame")
			}
			expect(t, h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": cluster["id"]}), 200, "")
			repaired := h.json1("pcs", "DeleteCluster", input)
			expect(t, repaired, 200, "")
			if repaired.raw != "" {
				t.Fatal("repaired delete returned a body")
			}
			savedSibling := h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": siblingID})
			expect(t, savedSibling, 200, "")
			var expired int
			if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_idempotency WHERE token='expired-owned-history'").Scan(&expired); err != nil {
				t.Fatal(err)
			}
			if expired != 0 || !reflect.DeepEqual(savedSibling.body["cluster"], sibling.body["cluster"]) {
				t.Fatal("successful expiry maintenance changed a live sibling or retained the expired fixture")
			}
			expect(t, h.json1("pcs", "GetCluster", map[string]any{"clusterIdentifier": cluster["id"]}), 400, "ResourceNotFoundException")
			if !reflect.DeepEqual(peerBefore, pcsContextFrame(t, peer.db)) {
				t.Fatal("repair changed peer")
			}
		})
	}
}
