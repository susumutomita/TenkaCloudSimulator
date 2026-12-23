package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

// The caller may go away at the last moment, when the change is made and only
// the commit is left. No service keeps such a change, and the transaction ends
// by itself instead of holding the database until the write is finished.
func TestCanceledRequestRollsBackForEveryService(t *testing.T) {
	h := newHarness(t)
	if _, err := h.db.Exec(`CREATE TABLE canceled_probe(service TEXT)`); err != nil {
		t.Fatal(err)
	}
	for _, b := range h.engine.bindings {
		ctx, cancel := context.WithCancel(t.Context())
		q := &request{e: h.engine, b: b, op: &Op{Name: "Probe"}, ctx: ctx}
		ended := false
		err := q.commit(func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO canceled_probe VALUES(?)`, b.spec.Model)
			cancel()
			for end := time.Now().Add(10 * time.Second); !ended && time.Now().Before(end); time.Sleep(time.Millisecond) {
				_, late := tx.Exec(`INSERT INTO canceled_probe VALUES(?)`, b.spec.Model)
				ended = late != nil
			}
			return err
		})
		var kept int
		if err := h.db.QueryRow(`SELECT COUNT(*) FROM canceled_probe WHERE service=?`, b.spec.Model).Scan(&kept); err != nil {
			t.Fatal(err)
		}
		if !ended {
			t.Fatalf("%s: the transaction outlives its request", b.spec.Model)
		}
		if kept != 0 || !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %d rows kept after the cancellation, error %v", b.spec.Model, kept, err)
		}
	}
}

// Real writes of several services, canceled after each of their authorization
// decisions in turn, leave the whole database as it was. The same request is
// then sent without a cancellation and does change it.
func TestCanceledWritesChangeNothing(t *testing.T) {
	type write func() reply
	// on sends the request of a write with the context of the harness.
	on := func(h *harness, send write) (*Engine, func(context.Context) reply) {
		return h.engine, func(ctx context.Context) reply {
			h.ctx = ctx
			defer func() { h.ctx = nil }()
			return send()
		}
	}
	for name, prepare := range map[string]func(t *testing.T) (*Engine, func(context.Context) reply){
		"backup StartBackupJob": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := newBackupHarness(t)
			source := h.bkTable("metrics", "cpu", 2)
			h.bkVault("vault")
			return on(h, func() reply { return h.bkBackup("vault", source, nil) })
		},
		"backup StartRestoreJob": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := newBackupHarness(t)
			source := h.bkTable("metrics", "cpu", 2)
			h.bkVault("vault")
			point := h.bkBackup("vault", source, nil).body["RecoveryPointArn"]
			return on(h, func() reply {
				return h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "IamRoleArn": bkRole,
					"Metadata": map[string]any{"DatabaseName": "metrics", "TableName": "copy"}})
			})
		},
		"codedeploy CreateDeployment": func(t *testing.T) (*Engine, func(context.Context) reply) {
			c := newCDTest(t)
			c.seed(nil)
			return c.engine, func(ctx context.Context) reply {
				return cdSend(ctx, c.engine, "us-east-1", "CreateDeployment", cdDeployInput(nil))
			}
		},
		"datasync StartTaskExecution": func(t *testing.T) (*Engine, func(context.Context) reply) {
			e := newDS(t)
			e.object("src", "data/a.txt", "text/plain", "hello")
			task := e.task(nil)
			return on(e.h, func() reply { return e.call("StartTaskExecution", map[string]any{"TaskArn": task}) })
		},
		"datazone CreateSubscriptionRequest": func(t *testing.T) (*Engine, func(context.Context) reply) {
			w := newDZWorld(t)
			w.publish(t)
			return on(w.h, func() reply { return w.request(t, dzBob, w.consumer, "access") })
		},
		"datazone AcceptSubscriptionRequest": func(t *testing.T) (*Engine, func(context.Context) reply) {
			w := newDZWorld(t)
			w.publish(t)
			id := str(w.request(t, dzBob, w.consumer, "access").body["id"])
			return on(w.h, func() reply {
				return w.h.dz(dzAlice, "PUT", w.base+"/subscription-requests/"+id+"/accept", map[string]any{})
			})
		},
		"fis StartExperiment": func(t *testing.T) (*Engine, func(context.Context) reply) {
			l := newFISLab(t)
			template := l.templateIn("us-east-1", fisTemplateBody(nil, map[string]any{"wait": fisWaitAction("PT1M")}))
			return on(l.harness, func() reply {
				return l.rest("fis", "POST", "/experiments", map[string]any{"clientToken": "one", "experimentTemplateId": template})
			})
		},
		"iot CreateJob": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := iotHarness(t)
			h.iotThing("a")
			return on(h, func() reply { return h.iotJob("job", "thing/a") })
		},
		"iot-jobs-data UpdateJobExecution": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := iotHarness(t)
			h.iotThing("a")
			expect(t, h.iotJob("job", "thing/a"), 200, "")
			return on(h, func() reply { return h.iotUpdate("job", "a", "IN_PROGRESS") })
		},
		"license-manager UpdateLicenseSpecificationsForResource": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := lmHarness(t)
			config := lmCreate(t, h, map[string]any{"Name": "cores", "LicenseCountingType": "Instance"})
			return on(h, func() reply { return h.lmAssociate(lmInstanceARN("us-east-1", 1), config) })
		},
		"location BatchPutGeofence": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := newLocationHarness(t)
			h.locCollection("fences")
			return on(h, func() reply {
				return h.loc("POST", "/geofencing/v0/collections/fences/put-geofences", map[string]any{"Entries": []any{
					map[string]any{"GeofenceId": "a", "Geometry": polygonGeometry(square(0, 0, 1))}}})
			})
		},
		"notifications CreateNotificationConfiguration": func(t *testing.T) (*Engine, func(context.Context) reply) {
			n := newNotifEnv(t)
			return on(n.harness, func() reply {
				return n.in("us-east-1", "notifications", "POST", "/notification-configurations", map[string]any{"name": "one", "description": "d", "aggregationDuration": "NONE"})
			})
		},
		"odb CreateCloudVmCluster": func(t *testing.T) (*Engine, func(context.Context) reply) {
			f := newODB(t)
			return on(f.h, func() reply { return odbCall(f.h, "CreateCloudVmCluster", odbVMInput(f.infra, f.network, "db1")) })
		},
		"payment-cryptography CreateKey": func(t *testing.T) (*Engine, func(context.Context) reply) {
			l := newPCLab(t)
			return on(l.harness, func() reply {
				return l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY", "AES_128", "Encrypt", "Decrypt", "Wrap", "Unwrap")})
			})
		},
		"amp CreateRuleGroupsNamespace": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := newHarness(t, managedPrometheus)
			id := ampWorkspaceID(t, h, "us-east-1")
			return on(h, func() reply {
				return h.rest("amp", "POST", "/workspaces/"+id+"/rulegroupsnamespaces", map[string]any{"name": "n", "data": ampB64(ampRulesFixture)})
			})
		},
		"rds CreateDBCluster": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := newHarness(t, rds)
			return on(h, func() reply {
				r := h.query("CreateDBCluster", "DBClusterIdentifier", "docs", "Engine", "docdb", "DBSubnetGroupName", "default")
				return reply{status: r.status, raw: r.raw}
			})
		},
		"securityhub BatchImportFindings": func(t *testing.T) (*Engine, func(context.Context) reply) {
			e := newSecurityHub(t)
			e.enable(nil)
			return e.engine, func(ctx context.Context) reply {
				body, _ := json.Marshal(map[string]any{"Findings": []any{shFinding("f-1")}})
				req := httptest.NewRequest("POST", "/findings/import", bytes.NewReader(body)).WithContext(ctx)
				sign(req, "securityhub", "us-east-1")
				recorder := httptest.NewRecorder()
				e.engine.ServeHTTP(recorder, req)
				return reply{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
			}
		},
		"sms-voice SendTextMessage": func(t *testing.T) (*Engine, func(context.Context) reply) {
			h := newHarness(t, smsVoice)
			sender := smsSender(h, "TENKA", "AT")
			return on(h, func() reply {
				return smsCall(h, "SendTextMessage", map[string]any{"DestinationPhoneNumber": smsATSuccess, "OriginationIdentity": sender, "MessageBody": "hello"})
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine, send := prepare(t)
			db := &faultDB{DB: engine.store.db, faults: &faultCounter{}}
			authorize, snapshot := engine.cfg.Authorize, engine.cfg.AuthorizeSnapshot
			before := db.dump(t)
			for at := 1; ; at++ {
				ctx, cancel := context.WithCancel(t.Context())
				decisions := 0
				decided := func() {
					if decisions++; decisions == at {
						cancel()
					}
				}
				engine.cfg.Authorize = func(c context.Context, principal, action, resource string) (string, error) {
					defer decided()
					return authorize(c, principal, action, resource)
				}
				if snapshot != nil {
					engine.cfg.AuthorizeSnapshot = func(c context.Context, principal string) (func(string, string) string, error) {
						decide, err := snapshot(c, principal)
						return func(action, resource string) string {
							defer decided()
							return decide(action, resource)
						}, err
					}
				}
				r := send(ctx)
				canceled := ctx.Err() != nil
				cancel()
				after := db.dump(t)
				if !canceled {
					if at == 1 || r.status/100 != 2 || after == before {
						t.Fatalf("without a cancellation: %d decisions, status %d, changed %v: %s", at-1, r.status, after != before, r.raw)
					}
					return
				}
				if r.status/100 == 2 || after != before {
					t.Fatalf("canceled after decision %d: status %d, changed %v: %s", at, r.status, after != before, r.raw)
				}
			}
		})
	}
}
