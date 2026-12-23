package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"
)

// The exercise collector is the one Discovery agent that runs in this process:
// a worker that reads the registered instances of the one AWS Cloud Map HTTP
// service that the team operator names at the start. It is not the AWS
// Discovery Agent: it scans no host and opens no connection. What it knows is
// the row of its service. A service that is created again has a new ID, so it
// never meets the instruction given for an earlier one.

// A server that only the collector found belongs to the import
// discoveryCollected, because every stored configuration needs one. No Region
// has that import, so no operation lists or deletes it.
const (
	discoveryCollectorSchema = `
CREATE TABLE IF NOT EXISTS aws_ads_collectors (
 service TEXT PRIMARY KEY, id TEXT NOT NULL UNIQUE, registered TEXT NOT NULL, pinged TEXT NOT NULL,
 health TEXT NOT NULL CHECK(health IN ('HEALTHY','UNHEALTHY','SHUTDOWN')),
 start_requested INTEGER NOT NULL DEFAULT 0, collecting INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS aws_ads_collected (
 server TEXT PRIMARY KEY REFERENCES aws_ads_configurations(id) ON DELETE CASCADE,
 agent TEXT NOT NULL, interfaces TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_ads_sources (service TEXT PRIMARY KEY);`
	discoveryCollected = "collected"
	// discoveryCollectedLimit bounds the servers that the collector found, those
	// of an import included: it never deletes one, also when its instance is gone.
	discoveryCollectedLimit = 1000
	// discoveryHostAttribute is the Cloud Map attribute that declares the name
	// of an exercise server. Its addresses are the official AWS_INSTANCE_IPV4
	// and AWS_INSTANCE_IPV6.
	discoveryHostAttribute = "hostName"
	discoveryHeartbeat     = 15 * time.Second
)

var errDiscoverySourceDeleted = errors.New("its AWS Cloud Map service was deleted")

func discoverySourceExists(db querier, service string) (exists bool, err error) {
	err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM aws_catalog_resources WHERE service='servicediscovery' AND region=? AND kind='service' AND id=?)", migrationHomeRegion, service).Scan(&exists)
	return exists, err
}

// initDiscoveryCollector refuses a service that never existed: its ID is
// generated, so it cannot be created later. A service that an earlier start
// accepted may be gone, because a participant can delete it and its agent; the
// collector then reports that. aws_ads_sources, which no AWS operation changes,
// remembers it. What the last process left is settled then: no collector runs
// yet, and only the one that will run keeps its start instruction.
func (e *Engine) initDiscoveryCollector(db *sql.DB) error {
	if _, err := db.Exec(discoveryCollectorSchema); err != nil {
		return err
	}
	service := e.cfg.DiscoveryCloudMapService
	if service != "" {
		exists, err := discoverySourceExists(db, service)
		if err != nil {
			return err
		}
		if err := db.QueryRow("SELECT ?1 OR EXISTS(SELECT 1 FROM aws_ads_sources WHERE service=?2)", exists, service).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("--discovery-cloud-map-service: this state database has no AWS Cloud Map HTTP service with the ID %q in %s; create the service first and name its ID, or start without the option", service, migrationHomeRegion)
		}
		if _, err := db.Exec("INSERT INTO aws_ads_sources(service) VALUES(?) ON CONFLICT DO NOTHING", service); err != nil {
			return err
		}
	}
	_, err := db.Exec("UPDATE aws_ads_collectors SET health='SHUTDOWN',collecting=0,start_requested=start_requested AND service=?", service)
	return err
}

// RunDiscoveryCollector lets the collector contact Discovery every second until
// ctx ends. Without a named service there is no collector.
func (e *Engine) RunDiscoveryCollector(ctx context.Context) {
	if e == nil || e.cfg.DiscoveryCloudMapService == "" {
		return
	}
	reported := ""
	everyTick(ctx, time.Second, func() {
		problem := ""
		if err := e.contactDiscovery(ctx); err != nil && ctx.Err() == nil {
			problem = err.Error()
		}
		if problem != "" && problem != reported {
			log.Printf("The Application Discovery exercise collector cannot collect: %s", problem)
		}
		reported = problem
	})
}

// contactDiscovery is one contact of the collector: it registers when it has
// no agent, which is also the case after BatchDeleteAgents, receives its
// instruction and collects. A contact that fails stores nothing it collected;
// the agent is then UNHEALTHY, which AWS defines as an error state in which no
// data is collected.
func (e *Engine) contactDiscovery(ctx context.Context) error {
	service, now := e.cfg.DiscoveryCloudMapService, e.cfg.Now().UTC()
	id, err := newID(discoveryAgentID, "")
	if err != nil {
		return err
	}
	if _, err := e.store.db.ExecContext(ctx, `INSERT INTO aws_ads_collectors(service,id,registered,pinged,health)
	VALUES(?1,?2,?3,?3,'HEALTHY') ON CONFLICT(service) DO NOTHING`, service, id, now.Format(discoveryTime)); err != nil {
		return err
	}
	if err = e.collectDiscovery(ctx, service, now); err == nil || ctx.Err() != nil {
		return err
	}
	return errors.Join(err, reportCollector(ctx, e.store.db, service, now, "UNHEALTHY", false, !errors.Is(err, errDiscoverySourceDeleted)))
}

// collectDiscovery receives the instruction and, when it is to collect, stores
// what the source declares. Both and the new state are one transaction, so
// STARTED is never shown before the data, and nothing is read after a stop.
func (e *Engine) collectDiscovery(ctx context.Context, service string, now time.Time) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var agent string
	var collect bool
	err = tx.QueryRowContext(ctx, "SELECT id,start_requested FROM aws_ads_collectors WHERE service=?", service).Scan(&agent, &collect)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // Deleted a moment ago: the next contact registers again.
	}
	if err != nil {
		return err
	}
	exists, err := discoverySourceExists(tx, service)
	if err != nil {
		return err
	}
	if !exists {
		return errDiscoverySourceDeleted
	}
	if collect {
		source := cloudMapRequest{request: &request{e: e, ctx: ctx, region: migrationHomeRegion}, tx: tx}
		instances, err := source.members(row{ID: service})
		if err != nil {
			return err
		}
		if err := storeCollected(ctx, tx, agent, now, instances); err != nil {
			return err
		}
	}
	if err := reportCollector(ctx, tx, service, now, "HEALTHY", collect, true); err != nil {
		return err
	}
	return tx.Commit()
}

// reportCollector stores the state of the collector when it changed or its last
// heartbeat is due. keep is false when its instruction can never be followed.
func reportCollector(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, service string, now time.Time, health string, collecting, keep bool) error {
	_, err := db.ExecContext(ctx, `UPDATE aws_ads_collectors SET pinged=?2,health=?4,collecting=?5,start_requested=start_requested AND ?6
	WHERE service=?1 AND (pinged NOT BETWEEN ?3 AND ?2 OR health<>?4 OR collecting<>?5 OR start_requested>?6)`,
		service, now.Format(discoveryTime), now.Add(-discoveryHeartbeat).Format(discoveryTime), health, collecting, keep)
	return err
}

// storeCollected stores the servers that the instances declare. The name
// identifies a server, as in an import: instances with one name are one server
// with several addresses, and an imported server of that name gains them. An
// instance without a name or an address declares no server.
func storeCollected(ctx context.Context, tx *sql.Tx, agent string, now time.Time, instances []cloudMapInstance) error {
	servers := map[string][]string{}
	for _, instance := range instances {
		host, _ := instance.attrs[discoveryHostAttribute].(string)
		if !importCell(host, 255) {
			continue
		}
		for _, member := range []string{"AWS_INSTANCE_IPV4", "AWS_INSTANCE_IPV6"} {
			if address, ok := instance.attrs[member].(string); ok {
				servers[host] = append(servers[host], address)
			}
		}
	}
	if len(servers) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO aws_ads_imports(id,region,name,uri,fingerprint,created,servers,apps)
	VALUES(?,'','','','','',0,0) ON CONFLICT(id) DO NOTHING`, discoveryCollected); err != nil {
		return err
	}
	for host, addresses := range servers {
		slices.Sort(addresses)
		interfaces := []map[string]string{}
		for _, address := range slices.Compact(addresses) {
			interfaces = append(interfaces, map[string]string{"ipAddress": address})
		}
		list, err := json.Marshal(interfaces)
		if err != nil {
			return err
		}
		id, err := migrationID("d-server-", 8)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO aws_ads_configurations(id,region,kind,name,import_id) VALUES(?,?,'SERVER',?,?)
		ON CONFLICT(region,kind,name) DO NOTHING`, id, migrationHomeRegion, host, discoveryCollected); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO aws_ads_collected(server,agent,interfaces,created)
		SELECT id,?,?,? FROM aws_ads_configurations WHERE region=? AND kind='SERVER' AND name=?
		ON CONFLICT(server) DO UPDATE SET agent=excluded.agent,interfaces=excluded.interfaces
		WHERE agent<>excluded.agent OR interfaces<>excluded.interfaces`,
			agent, string(list), now.Format(time.RFC3339), migrationHomeRegion, host); err != nil {
			return err
		}
	}
	var stored int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM aws_ads_collected").Scan(&stored); err != nil {
		return err
	}
	if stored > discoveryCollectedLimit {
		return fmt.Errorf("the inventory keeps at most %d collected servers; delete some with StartBatchDeleteConfigurationTask", discoveryCollectedLimit)
	}
	return nil
}

// keepCollectedServers takes the servers that the collector also found out of
// an import whose data is about to be deleted.
func keepCollectedServers(q *request, tx *sql.Tx, receipt string) error {
	_, err := tx.ExecContext(q.ctx, `UPDATE aws_ads_configurations SET import_id=?,external=NULL
	WHERE region=? AND import_id=? AND id IN (SELECT server FROM aws_ads_collected)`, discoveryCollected, q.region, receipt)
	return err
}
