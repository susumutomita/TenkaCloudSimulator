package cloudsql

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

// The tables of this file are copied from the Cloud SQL documentation of
// 2026-12-22: instance settings, choose a machine series, and configure
// database flags, each for MySQL and for PostgreSQL.

const (
	mysql          = "MYSQL"
	postgres       = "POSTGRES"
	enterprise     = "ENTERPRISE"
	enterprisePlus = "ENTERPRISE_PLUS"
)

// version is a database version. The order of the versions of one engine is
// the order of their releases.
type version struct {
	Name, Engine string
	Plus         bool // Enterprise Plus edition has it
	PlusDefault  bool // and is the edition of a request that names none
}

var versions = []version{
	{"MYSQL_5_6", mysql, false, false}, {"MYSQL_5_7", mysql, false, false}, {"MYSQL_8_0", mysql, true, false},
	{"MYSQL_8_4", mysql, true, true}, {"MYSQL_9_7", mysql, true, true},
	{"POSTGRES_9_6", postgres, false, false}, {"POSTGRES_10", postgres, false, false}, {"POSTGRES_11", postgres, false, false},
	{"POSTGRES_12", postgres, true, false}, {"POSTGRES_13", postgres, true, false}, {"POSTGRES_14", postgres, true, false}, {"POSTGRES_15", postgres, true, false},
	{"POSTGRES_16", postgres, true, true}, {"POSTGRES_17", postgres, true, true}, {"POSTGRES_18", postgres, true, true},
}

func versionIndex(name string) int {
	return slices.IndexFunc(versions, func(v version) bool { return v.Name == name })
}

// tier is a machine type. Its disk quota is the largest documented storage.
type tier struct {
	Kind      string         `json:"kind"`
	Name      string         `json:"tier"`
	RAM       jsonwire.Int64 `json:"RAM"`
	DiskQuota jsonwire.Int64 `json:"DiskQuota"`
	Region    []string       `json:"region"`
	edition   string
}

const (
	gigabyte      = 1 << 30
	sharedDisk    = 3054
	dedicatedDisk = 64 << 10 // 64 TB
)

// tiers are the predefined machine types with SSD storage. They exist in every
// region of the simulator.
var tiers = func() []tier {
	all := []tier{
		{Name: "db-f1-micro", edition: enterprise, RAM: 614 << 20, DiskQuota: sharedDisk * gigabyte},
		{Name: "db-g1-small", edition: enterprise, RAM: 17 * gigabyte / 10, DiskQuota: sharedDisk * gigabyte},
	}
	for _, size := range [][2]int{{2, 16}, {4, 32}, {8, 64}, {16, 128}, {32, 256}, {48, 384}, {64, 512}, {80, 640}, {96, 768}, {128, 864}} {
		all = append(all, tier{Name: "db-perf-optimized-N-" + strconv.Itoa(size[0]), edition: enterprisePlus,
			RAM: jsonwire.Int64(size[1]) * gigabyte, DiskQuota: dedicatedDisk * gigabyte})
	}
	return all
}()

var customTier = regexp.MustCompile(`^db-custom-([1-9][0-9]?)-([1-9][0-9]{3,5})$`)

// maxDisk is the largest disk in GB of a machine type of the edition, or 0 if
// the edition has no such machine type. A custom machine type has 1 or an even
// number up to 96 of vCPUs with 0.9 to 6.5 GB each, in steps of 256 MB from
// 3.75 GB.
func maxDisk(name, edition string) int64 {
	if i := slices.IndexFunc(tiers, func(t tier) bool { return t.Name == name && t.edition == edition }); i >= 0 {
		return int64(tiers[i].DiskQuota / gigabyte)
	}
	if size := customTier.FindStringSubmatch(name); size != nil && edition == enterprise {
		cpus, _ := strconv.Atoi(size[1])
		memory, _ := strconv.Atoi(size[2])
		if (cpus == 1 || cpus%2 == 0) && cpus <= 96 && memory%256 == 0 && memory >= 3840 && memory*10 >= cpus*9<<10 && memory*10 <= cpus*65<<10 {
			return dedicatedDisk
		}
	}
	return 0
}

// flag is a database flag. Since is the first version that has it, if that is
// not the first one of its engine.
type flag struct {
	Name, Engine, Since, Type string
	Min, Max                  int64
	Values                    string
	Restart                   bool
}

const (
	boolean = "BOOLEAN"
	integer = "INTEGER"
	float   = "FLOAT"
	text    = "STRING"
	list    = "REPEATED_STRING"
	maxInt  = 1<<31 - 1
	levels  = "debug5 debug4 debug3 debug2 debug1 info notice warning error log fatal panic"
)

// flags are the ones that the simulator accepts, a part of the documented ones.
var flags = []flag{
	{Name: "autovacuum", Engine: postgres, Type: boolean},
	{Name: "cloudsql.enable_pg_cron", Engine: postgres, Since: "POSTGRES_10", Type: boolean, Restart: true},
	{Name: "cloudsql.enable_pgaudit", Engine: postgres, Type: boolean, Restart: true},
	{Name: "cloudsql.iam_authentication", Engine: postgres, Type: boolean},
	{Name: "cloudsql.logical_decoding", Engine: postgres, Type: boolean, Restart: true},
	{Name: "deadlock_timeout", Engine: postgres, Type: integer, Min: 1, Max: maxInt},
	{Name: "idle_in_transaction_session_timeout", Engine: postgres, Type: integer, Max: maxInt},
	{Name: "lock_timeout", Engine: postgres, Type: integer, Max: maxInt},
	{Name: "log_checkpoints", Engine: postgres, Type: boolean},
	{Name: "log_connections", Engine: postgres, Type: boolean},
	{Name: "log_disconnections", Engine: postgres, Type: boolean},
	{Name: "log_duration", Engine: postgres, Type: boolean},
	{Name: "log_error_verbosity", Engine: postgres, Type: text, Values: "terse default verbose"},
	{Name: "log_hostname", Engine: postgres, Type: boolean},
	{Name: "log_lock_waits", Engine: postgres, Type: boolean},
	{Name: "log_min_duration_statement", Engine: postgres, Type: integer, Min: -1, Max: maxInt},
	{Name: "log_min_error_statement", Engine: postgres, Type: text, Values: levels},
	{Name: "log_min_messages", Engine: postgres, Type: text, Values: levels},
	{Name: "log_statement", Engine: postgres, Type: text, Values: "none ddl mod all"},
	{Name: "log_temp_files", Engine: postgres, Type: integer, Min: -1, Max: maxInt},
	{Name: "maintenance_work_mem", Engine: postgres, Type: integer, Min: 1024, Max: maxInt},
	{Name: "password_encryption", Engine: postgres, Type: text, Values: "md5 scram-sha-256"},
	{Name: "pgaudit.log", Engine: postgres, Type: list, Values: "read write function role ddl misc misc_set all none"},
	{Name: "track_io_timing", Engine: postgres, Type: boolean},
	{Name: "work_mem", Engine: postgres, Type: integer, Min: 64, Max: maxInt},

	{Name: "character_set_server", Engine: mysql, Type: text, Values: "utf8 utf8mb4", Restart: true},
	{Name: "cloudsql_iam_authentication", Engine: mysql, Since: "MYSQL_5_7", Type: boolean},
	{Name: "connect_timeout", Engine: mysql, Type: integer, Min: 2, Max: 31536000},
	{Name: "default_password_lifetime", Engine: mysql, Since: "MYSQL_8_0", Type: integer, Max: 65535},
	{Name: "event_scheduler", Engine: mysql, Type: boolean},
	{Name: "general_log", Engine: mysql, Type: boolean},
	{Name: "innodb_lock_wait_timeout", Engine: mysql, Type: integer, Min: 1, Max: 1 << 30},
	{Name: "innodb_print_all_deadlocks", Engine: mysql, Type: boolean},
	{Name: "interactive_timeout", Engine: mysql, Type: integer, Min: 1, Max: 31536000},
	{Name: "local_infile", Engine: mysql, Type: boolean},
	{Name: "log_bin_trust_function_creators", Engine: mysql, Type: boolean},
	{Name: "log_output", Engine: mysql, Type: list, Values: "FILE TABLE NONE"},
	{Name: "log_queries_not_using_indexes", Engine: mysql, Type: boolean},
	{Name: "long_query_time", Engine: mysql, Type: float, Max: 30000000},
	{Name: "max_allowed_packet", Engine: mysql, Type: integer, Min: 16384, Max: 1 << 30},
	{Name: "max_connections", Engine: mysql, Type: integer, Min: 1, Max: 100000},
	{Name: "password_history", Engine: mysql, Since: "MYSQL_8_0", Type: integer, Max: 1<<32 - 1},
	{Name: "password_require_current", Engine: mysql, Since: "MYSQL_8_0", Type: boolean},
	{Name: "read_only", Engine: mysql, Type: boolean},
	{Name: "skip_show_database", Engine: mysql, Type: boolean, Restart: true},
	{Name: "slow_query_log", Engine: mysql, Type: boolean},
	{Name: "transaction_isolation", Engine: mysql, Type: text, Values: "READ-UNCOMMITTED READ-COMMITTED REPEATABLE-READ SERIALIZABLE", Restart: true},
	{Name: "wait_timeout", Engine: mysql, Type: integer, Min: 1, Max: 31536000},
}

func (f flag) appliesTo(v version) bool {
	return f.Engine == v.Engine && versionIndex(v.Name) >= versionIndex(f.Since)
}

func (f flag) accepts(value string) bool {
	within := func(number float64, err error) bool {
		return err == nil && number >= float64(f.Min) && number <= float64(f.Max)
	}
	switch known := strings.Fields(f.Values); f.Type {
	case boolean:
		return value == "on" || value == "off"
	case integer:
		number, err := strconv.ParseInt(value, 10, 64)
		return within(float64(number), err)
	case float:
		return within(strconv.ParseFloat(value, 64))
	case list:
		return !slices.ContainsFunc(strings.Split(value, ","), func(one string) bool {
			if one = strings.TrimSpace(one); f.Engine == postgres {
				one = strings.TrimPrefix(one, "-") // pgAudit takes a class away.
			}
			return !slices.Contains(known, one)
		})
	default:
		return slices.Contains(known, value)
	}
}

func (f flag) resource() map[string]any {
	applies := []string{}
	for _, v := range versions {
		if f.appliesTo(v) {
			applies = append(applies, v.Name)
		}
	}
	out := map[string]any{"kind": "sql#flag", "name": f.Name, "type": f.Type, "appliesTo": applies, "requiresRestart": f.Restart, "flagScope": "SQL_FLAG_SCOPE_DATABASE"}
	if f.Type == integer {
		out["minValue"], out["maxValue"] = jsonwire.Int64(f.Min), jsonwire.Int64(f.Max)
	}
	if f.Values != "" {
		out["allowedStringValues"] = strings.Fields(f.Values)
	}
	return out
}

func (e *Engine) listFlags(q *request) (any, error) {
	name := q.query.Get("databaseVersion")
	at := versionIndex(name)
	if name != "" && at < 0 {
		return nil, invalid("databaseVersion is not a version that the simulator knows.")
	}
	items := []any{}
	for _, f := range flags {
		if name == "" || f.appliesTo(versions[at]) {
			items = append(items, f.resource())
		}
	}
	return map[string]any{"kind": "sql#flagsList", "items": items}, nil
}

func (e *Engine) listTiers(*request) (any, error) {
	items := slices.Clone(tiers)
	for i := range items {
		items[i].Kind, items[i].Region = "sql#tier", e.config.Regions
	}
	return map[string]any{"kind": "sql#tiersList", "items": items}, nil
}
