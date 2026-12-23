// Package cloudsql serves a bounded native subset of the Cloud SQL Admin API
// v1. The simulator has no database server, so an instance stays
// PENDING_CREATE: no column holds another state. What needs the server, a
// database, a user or a backup, is stored as requested and its operation stays
// PENDING. A password is checked and dropped while the request is decoded.
package cloudsql

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
)

const (
	maxBody      = 64 << 10
	maxInstances = 50  // of the project; Cloud SQL allows 1,000
	maxChildren  = 100 // of one kind in an instance
	maxNetworks  = 100 // authorized networks of an instance
	maxLabels    = 50
	maxText      = 1024

	pendingCreate = "PENDING_CREATE"
	enqueued      = "ENQUEUED"
	untilItRuns   = "Cloud SQL itself accepts databases, users, backups and changes only when the instance runs."
	noServer      = "The simulator has no database server, so this operation stays PENDING. Passwords are not kept. " + untilItRuns
	storedOnly    = "The simulator has no database server, so only the stored configuration has changed. " + untilItRuns
	outOfScope    = "the simulator stores a part of the instance settings and has no database server, replica or address."
)

// password is a password in a request. It keeps nothing but its presence and
// is never written.
type password struct{ given bool }

func (password) IsZero() bool { return true }

func (p *password) UnmarshalJSON(raw []byte) error {
	var value *string
	if json.Unmarshal(raw, &value) != nil || value != nil && (*value == "" || len(*value) > maxText) {
		return jsonwire.Refusal("A password must be a text of 1 to 1024 bytes.")
	}
	p.given = value != nil
	return nil
}

// instance is a DatabaseInstance. The caller sets the first four members.
type instance struct {
	Name            string   `json:"name"`
	Region          string   `json:"region"`
	DatabaseVersion string   `json:"databaseVersion"`
	Settings        settings `json:"settings"`
	RootPassword    password `json:"rootPassword,omitzero"`
	// Output only. A returned instance can be sent again.
	Kind           string `json:"kind,omitempty"`
	State          string `json:"state,omitempty"`
	Project        string `json:"project,omitempty"`
	InstanceType   string `json:"instanceType,omitempty"`
	BackendType    string `json:"backendType,omitempty"`
	ConnectionName string `json:"connectionName,omitempty"`
	CreateTime     string `json:"createTime,omitempty"`
	SelfLink       string `json:"selfLink,omitempty"`
}

type settings struct {
	Kind                      string              `json:"kind"`
	Version                   jsonwire.Int64      `json:"settingsVersion"`
	Tier                      string              `json:"tier"`
	Edition                   string              `json:"edition"`
	ActivationPolicy          string              `json:"activationPolicy"`
	AvailabilityType          string              `json:"availabilityType"`
	PricingPlan               string              `json:"pricingPlan"`
	DataDiskType              string              `json:"dataDiskType"`
	DataDiskSizeGb            jsonwire.Int64      `json:"dataDiskSizeGb"`
	StorageAutoResize         *bool               `json:"storageAutoResize"`
	StorageAutoResizeLimit    jsonwire.Int64      `json:"storageAutoResizeLimit"`
	DeletionProtectionEnabled bool                `json:"deletionProtectionEnabled"`
	BackupConfiguration       backupConfiguration `json:"backupConfiguration"`
	IPConfiguration           ipConfiguration     `json:"ipConfiguration"`
	LocationPreference        *locationPreference `json:"locationPreference,omitempty"`
	MaintenanceWindow         *maintenanceWindow  `json:"maintenanceWindow,omitempty"`
	DatabaseFlags             []flagValue         `json:"databaseFlags,omitempty"`
	UserLabels                map[string]string   `json:"userLabels,omitempty"`
}

type backupConfiguration struct {
	Kind                       string           `json:"kind"`
	Enabled                    bool             `json:"enabled"`
	StartTime                  string           `json:"startTime,omitempty"`
	BinaryLogEnabled           bool             `json:"binaryLogEnabled,omitempty"`
	PointInTimeRecoveryEnabled bool             `json:"pointInTimeRecoveryEnabled,omitempty"`
	TransactionLogDays         int              `json:"transactionLogRetentionDays,omitempty"`
	Retention                  *backupRetention `json:"backupRetentionSettings,omitempty"`
}

type backupRetention struct {
	Unit    string `json:"retentionUnit"`
	Backups int    `json:"retainedBackups"`
}

type ipConfiguration struct {
	IPv4Enabled        *bool               `json:"ipv4Enabled"`
	SslMode            string              `json:"sslMode"`
	PrivateNetwork     string              `json:"privateNetwork,omitempty"`
	AuthorizedNetworks []authorizedNetwork `json:"authorizedNetworks,omitempty"`
}

type authorizedNetwork struct {
	Kind  string `json:"kind"`
	Name  string `json:"name,omitempty"`
	Value string `json:"value"`
}

type locationPreference struct {
	Kind          string `json:"kind"`
	Zone          string `json:"zone"`
	SecondaryZone string `json:"secondaryZone,omitempty"`
}

type maintenanceWindow struct {
	Kind        string `json:"kind"`
	Day         int    `json:"day"`
	Hour        int    `json:"hour"`
	UpdateTrack string `json:"updateTrack,omitempty"`
}

type flagValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

var instanceShape = jsonwire.ShapeOf(reflect.TypeFor[instance]())

// readInstance applies the members of raw to a stored instance, or to nothing.
// As in every patch of a Google API, null removes a member, objects and maps
// are merged and a list is replaced.
func (e *Engine) readInstance(stored *instance, raw []byte) (*instance, error) {
	change, document, next := map[string]any{}, map[string]any{}, instance{}
	if err := instanceShape.Decode(raw, "instance", outOfScope, &change); err != nil {
		return nil, invalid(err.Error())
	}
	if stored != nil {
		was, err := json.Marshal(stored)
		if err == nil {
			err = json.Unmarshal(was, &document)
		}
		if err != nil {
			return nil, err
		}
	}
	merge(document, change)
	merged, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	if err := instanceShape.Decode(merged, "instance", outOfScope, &next); err != nil {
		return nil, invalid(err.Error())
	}
	return &next, next.accept(e, stored)
}

func merge(document, change map[string]any) {
	for name, value := range change {
		inner, object := value.(map[string]any)
		switch {
		case value == nil:
			delete(document, name)
		case object:
			// Also a new object goes through merge, which leaves out its nulls.
			held, _ := document[name].(map[string]any)
			if held == nil {
				held = map[string]any{}
			}
			merge(held, inner)
			document[name] = held
		default:
			document[name] = value
		}
	}
}

// choose fills in the default of an enumeration, which comes first, and checks
// the value.
func choose(name string, value *string, known ...string) error {
	if *value == "" {
		*value = known[0]
	}
	if !slices.Contains(known, *value) {
		return invalid(name + " must be " + strings.Join(known, " or ") + " in the simulator.")
	}
	return nil
}

func orTrue(value **bool) bool {
	if *value == nil {
		*value = new(bool)
		**value = true
	}
	return **value
}

var (
	instanceName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	clock        = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	labelKey     = regexp.MustCompile(`^\p{Ll}[\p{Ll}\p{Lo}\p{N}_-]{0,62}$`)
	labelValue   = regexp.MustCompile(`^[\p{Ll}\p{Lo}\p{N}_-]{0,63}$`)
	networkName  = regexp.MustCompile(`^projects/([a-z0-9-]+)/global/networks/[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
)

// accept checks an instance and fills in what Cloud SQL defaults. It leaves the
// output-only members empty: show sets them.
func (in *instance) accept(e *Engine, stored *instance) error {
	if in.InstanceType != "" && in.InstanceType != "CLOUD_SQL_INSTANCE" {
		return invalid("instanceType must be CLOUD_SQL_INSTANCE: the simulator has no replicas, read pools or external servers.")
	}
	if in.Project != "" && in.Project != e.config.Project {
		return invalid("instance.project must be the project of the request.")
	}
	if in.RootPassword.given && stored != nil {
		return invalid("instance.rootPassword is for the creation of an instance only.")
	}
	s := in.Settings
	*in = instance{Name: in.Name, Region: in.Region, DatabaseVersion: in.DatabaseVersion}
	if err := choose("instance.region", &in.Region, e.config.Regions...); err != nil {
		return err
	}
	at := versionIndex(in.DatabaseVersion)
	switch {
	case !instanceName.MatchString(in.Name) || len(e.config.Project)+1+len(in.Name) > 98:
		return invalid("instance.name must have lowercase letters, digits and hyphens, begin with a letter and have at most 98 characters together with the project ID and a colon.")
	case at < 0:
		return invalid("instance.databaseVersion must be a MySQL version from MYSQL_5_6 to MYSQL_9_7 or a PostgreSQL version from POSTGRES_9_6 to POSTGRES_18, without a minor version, in the simulator.")
	case stored != nil && (in.Name != stored.Name || in.Region != stored.Region):
		return invalid("The name and the region of an instance cannot be changed.")
	case stored != nil && in.DatabaseVersion != stored.DatabaseVersion:
		return invalid("instance.databaseVersion cannot be changed: a version upgrade needs the database server.")
	}
	var before *settings
	if stored != nil {
		before = &stored.Settings
	}
	if err := s.accept(versions[at], in.Region, before); err != nil {
		return err
	}
	in.Settings = s
	return nil
}

func (s *settings) accept(v version, region string, before *settings) error {
	s.Kind = "sql#settings"
	if before == nil {
		s.Version = 1
	} else if s.Version != before.Version {
		return &apiError{412, "conditionNotMet", "settings.settingsVersion is not the current version of the settings. Read the instance and try again."}
	} else {
		s.Version++
	}
	if s.Edition == "" && v.PlusDefault {
		s.Edition = enterprisePlus
	}
	disks := []string{"PD_SSD", "PD_HDD"}
	if s.Edition == enterprisePlus {
		disks = disks[:1]
	}
	for _, err := range []error{
		choose("settings.edition", &s.Edition, enterprise, enterprisePlus),
		choose("settings.activationPolicy", &s.ActivationPolicy, "ALWAYS", "NEVER"),
		choose("settings.availabilityType", &s.AvailabilityType, "ZONAL", "REGIONAL"),
		choose("settings.pricingPlan", &s.PricingPlan, "PER_USE"),
		choose("settings.dataDiskType", &s.DataDiskType, disks...),
	} {
		if err != nil {
			return err
		}
	}
	if s.Edition == enterprisePlus && !v.Plus {
		return invalid(v.Name + " has no Enterprise Plus edition.")
	}
	largest := maxDisk(s.Tier, s.Edition)
	if largest == 0 {
		return invalid(fmt.Sprintf("Invalid settings.tier %.64q for the %s edition. The simulator has the db-perf-optimized-N machine types for ENTERPRISE_PLUS, and db-f1-micro, db-g1-small and db-custom-CPUS-MEMORY for ENTERPRISE.", s.Tier, s.Edition))
	}
	if s.DataDiskSizeGb == 0 {
		s.DataDiskSizeGb = 10
	}
	orTrue(&s.StorageAutoResize)
	switch size, limit := int64(s.DataDiskSizeGb), int64(s.StorageAutoResizeLimit); {
	case size < 10 || size > largest:
		return invalid(fmt.Sprintf("settings.dataDiskSizeGb must be from 10 to %d for this machine type.", largest))
	case limit != 0 && (limit < size || limit > largest):
		return invalid(fmt.Sprintf("settings.storageAutoResizeLimit must be 0 or from the disk size to %d.", largest))
	case before != nil && (s.DataDiskSizeGb < before.DataDiskSizeGb || s.DataDiskType != before.DataDiskType):
		return invalid("The disk of an instance can grow, but it cannot shrink or change its type.")
	}
	if err := s.BackupConfiguration.accept(v, s); err != nil {
		return err
	}
	if err := s.IPConfiguration.accept(before); err != nil {
		return err
	}
	if place := s.LocationPreference; place != nil {
		place.Kind = "sql#locationPreference"
		inRegion := func(zone string) bool {
			letter, cut := strings.CutPrefix(zone, region+"-")
			return cut && len(letter) == 1 && letter >= "a" && letter <= "f"
		}
		if !inRegion(place.Zone) || place.SecondaryZone != "" && (!inRegion(place.SecondaryZone) || place.SecondaryZone == place.Zone || s.AvailabilityType != "REGIONAL") {
			return invalid("settings.locationPreference needs a zone of the region of the instance, and another one as secondaryZone only if availabilityType is REGIONAL.")
		}
	}
	if window := s.MaintenanceWindow; window != nil {
		window.Kind = "sql#maintenanceWindow"
		if window.Day < 1 || window.Day > 7 || window.Hour < 0 || window.Hour > 23 || !slices.Contains([]string{"", "canary", "stable", "week5"}, window.UpdateTrack) {
			return invalid("settings.maintenanceWindow needs a day from 1 to 7, an hour from 0 to 23, and canary, stable or week5 as its updateTrack.")
		}
	}
	return s.acceptLists(v)
}

func (s *settings) acceptLists(v version) error {
	seen := map[string]bool{}
	for _, given := range s.DatabaseFlags {
		at := slices.IndexFunc(flags, func(f flag) bool { return f.Name == given.Name && f.appliesTo(v) })
		switch {
		case at < 0:
			return invalid(fmt.Sprintf("The simulator does not support the database flag %.64q for %s. flags.list names the ones that it does.", given.Name, v.Name))
		case seen[given.Name]:
			return invalid("The database flag " + given.Name + " appears twice.")
		case !flags[at].accepts(given.Value):
			return invalid("The value of the database flag " + given.Name + " is not one that flags.list allows.")
		}
		seen[given.Name] = true
	}
	for key, value := range s.UserLabels {
		if !labelKey.MatchString(key) || !labelValue.MatchString(value) {
			return invalid("A key and a value of settings.userLabels have at most 63 lowercase letters, digits, underscores and hyphens. A key begins with a letter.")
		}
	}
	if len(s.UserLabels) > maxLabels {
		return invalid("An instance has at most 50 user labels.")
	}
	return nil
}

func (b *backupConfiguration) accept(v version, s *settings) error {
	b.Kind = "sql#backupConfiguration"
	logs, days := b.BinaryLogEnabled || b.PointInTimeRecoveryEnabled, 7
	if s.Edition == enterprisePlus {
		days = 35
	}
	switch {
	case b.StartTime != "" && !clock.MatchString(b.StartTime):
		return invalid("backupConfiguration.startTime must be a time in the 24 hour format HH:MM.")
	case b.BinaryLogEnabled && v.Engine != mysql:
		return invalid("backupConfiguration.binaryLogEnabled is for MySQL only.")
	case logs && !b.Enabled:
		return invalid("Binary logging and point-in-time recovery need backupConfiguration.enabled.")
	case s.AvailabilityType == "REGIONAL" && !logs:
		return invalid("A REGIONAL instance needs automated backups with point-in-time recovery or, for MySQL, binary logging.")
	case b.TransactionLogDays < 0 || b.TransactionLogDays > days:
		return invalid(fmt.Sprintf("backupConfiguration.transactionLogRetentionDays must be from 1 to %d for this edition.", days))
	}
	if b.Retention == nil {
		return nil
	}
	if b.Retention.Backups < 1 || b.Retention.Backups > 365 {
		return invalid("backupRetentionSettings.retainedBackups must be from 1 to 365.")
	}
	return choose("backupRetentionSettings.retentionUnit", &b.Retention.Unit, "COUNT")
}

func (ip *ipConfiguration) accept(before *settings) error {
	public := orTrue(&ip.IPv4Enabled)
	ip.PrivateNetwork = strings.TrimPrefix(strings.TrimPrefix(ip.PrivateNetwork, "https://www.googleapis.com/compute/v1"), "/")
	switch {
	case ip.PrivateNetwork != "" && !networkName.MatchString(ip.PrivateNetwork):
		return invalid("ipConfiguration.privateNetwork must have the form projects/PROJECT/global/networks/NETWORK.")
	case ip.PrivateNetwork == "" && before != nil && before.IPConfiguration.PrivateNetwork != "":
		return invalid("ipConfiguration.privateNetwork can be changed, but it cannot be removed.")
	case ip.PrivateNetwork == "" && !public:
		return invalid("An instance needs ipConfiguration.ipv4Enabled or a privateNetwork.")
	case len(ip.AuthorizedNetworks) > maxNetworks:
		return invalid("An instance has at most 100 authorized networks in the simulator.")
	}
	for i := range ip.AuthorizedNetworks {
		network := &ip.AuthorizedNetworks[i]
		network.Kind = "sql#aclEntry"
		address, _, ranged := strings.Cut(network.Value, "/")
		at, err := netip.ParseAddr(address)
		if err == nil && ranged {
			_, err = netip.ParsePrefix(network.Value)
		}
		if err != nil || !at.Is4() || at.IsPrivate() || len(network.Name) > maxText {
			return invalid("An authorized network needs as its value an IPv4 address or a range in CIDR notation that is not in the RFC 1918 ranges.")
		}
	}
	return choose("ipConfiguration.sslMode", &ip.SslMode, "ALLOW_UNENCRYPTED_AND_ENCRYPTED", "ENCRYPTED_ONLY", "TRUSTED_CLIENT_CERTIFICATE_REQUIRED")
}

// child is what an instance holds: a database, a user or a backup run.
type child interface {
	// accept checks what the caller sent and leaves the output-only members
	// empty. It returns the key among the children of this kind. A request can
	// name the project and the instance again, but no others.
	accept(in *row) (string, error)
	// show sets the output-only members.
	show(project, instance, link string)
}

// kind is a kind of children.
type kind struct {
	collection, list, create, remove string
	empty                            func() child
	shape                            jsonwire.Shape
}

var (
	databases = &kind{"databases", "sql#databasesList", "CREATE_DATABASE", "DELETE_DATABASE", func() child { return new(database) }, jsonwire.ShapeOf(reflect.TypeFor[database]())}
	users     = &kind{"users", "sql#usersList", "CREATE_USER", "DELETE_USER", func() child { return new(user) }, jsonwire.ShapeOf(reflect.TypeFor[user]())}
	backups   = &kind{"backupRuns", "sql#backupRunsList", "BACKUP_VOLUME", "DELETE_BACKUP", func() child { return new(backupRun) }, jsonwire.ShapeOf(reflect.TypeFor[backupRun]())}
)

type database struct {
	Kind      string `json:"kind,omitempty"`
	Name      string `json:"name"`
	Charset   string `json:"charset,omitempty"`
	Collation string `json:"collation,omitempty"`
	Instance  string `json:"instance,omitempty"`
	Project   string `json:"project,omitempty"`
	SelfLink  string `json:"selfLink,omitempty"`
}

var charsetName = regexp.MustCompile(`^[a-z0-9]{1,32}$`)
var collationName = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

func (d *database) accept(in *row) (string, error) {
	if err := in.names(d.Project, d.Instance); err != nil {
		return "", err
	}
	v := versions[versionIndex(in.DatabaseVersion)]
	*d = database{Name: d.Name, Charset: d.Charset, Collation: d.Collation}
	own, charset, collation := []string{"postgres", "template0", "template1", "cloudsqladmin"}, "UTF8", "en_US.UTF8"
	if v.Engine == mysql {
		own, charset, collation = []string{"mysql", "information_schema", "performance_schema", "sys"}, "utf8mb4", "utf8mb4_0900_ai_ci"
		if versionIndex(v.Name) < versionIndex("MYSQL_8_0") {
			charset, collation = "utf8", "utf8_general_ci"
		}
	}
	switch {
	case strings.Trim(d.Name, ".") == "" || utf8.RuneCountInString(d.Name) > 64 || strings.ContainsFunc(d.Name, unprintable):
		return "", invalid("database.name must have 1 to 64 printable characters and not only dots.")
	case slices.Contains(own, strings.ToLower(d.Name)):
		return "", invalid("The database server creates the database " + d.Name + " itself.")
	case d.Charset == "" && d.Collation == "":
		d.Charset, d.Collation = charset, collation
	case v.Engine == postgres && (d.Charset != "" && d.Charset != charset || d.Collation != "" && d.Collation != collation):
		return "", invalid("The API cannot set another character set or collation than UTF8 and en_US.UTF8 for PostgreSQL.")
	case v.Engine == mysql && (d.Charset != "" && !charsetName.MatchString(d.Charset) || d.Collation != "" && !collationName.MatchString(d.Collation) ||
		d.Charset != "" && d.Collation != "" && !strings.HasPrefix(d.Collation+"_", d.Charset+"_")):
		return "", invalid("database.collation must be a collation of database.charset.")
	}
	return d.Name, nil
}

func (d *database) show(project, instance, link string) {
	d.Kind, d.Project, d.Instance, d.SelfLink = "sql#database", project, instance, link
}

func unprintable(r rune) bool { return !strconv.IsPrint(r) }

type user struct {
	Kind     string   `json:"kind,omitempty"`
	Name     string   `json:"name"`
	Host     string   `json:"host"`
	Type     string   `json:"type"`
	Password password `json:"password,omitzero"`
	Instance string   `json:"instance,omitempty"`
	Project  string   `json:"project,omitempty"`
}

func (u *user) accept(in *row) (string, error) {
	if err := in.names(u.Project, u.Instance); err != nil {
		return "", err
	}
	*u = user{Name: u.Name, Host: u.Host, Type: u.Type}
	engine, own, longest := versions[versionIndex(in.DatabaseVersion)].Engine, "postgres", 63
	if engine == mysql {
		own, longest = "root", 32
	}
	switch {
	case u.Name == "" || len(u.Name) > longest || strings.ContainsFunc(u.Name, unprintable):
		return "", invalid(fmt.Sprintf("user.name must have 1 to %d printable characters.", longest))
	case strings.EqualFold(u.Name, own) || strings.HasPrefix(u.Name, "cloudsql"):
		return "", invalid("The database server creates the user " + u.Name + " itself.")
	case engine == mysql && (u.Host == "" || len(u.Host) > 255 || strings.ContainsFunc(u.Host, func(r rune) bool { return r <= ' ' || r == '@' || r > '~' })):
		return "", invalid("A MySQL user needs a host: an IP address, an address range, a host name or %.")
	case engine == postgres && u.Host != "":
		return "", invalid("A PostgreSQL user has no host.")
	}
	return userKey(u.Name, u.Host), choose("user.type", &u.Type, "BUILT_IN")
}

// userKey is unambiguous, because a host has no @.
func userKey(name, host string) string { return name + "@" + host }

func (u *user) show(project, instance, _ string) {
	u.Kind, u.Project, u.Instance = "sql#user", project, instance
}

type backupRun struct {
	Kind            string         `json:"kind,omitempty"`
	ID              jsonwire.Int64 `json:"id"`
	Description     string         `json:"description,omitempty"`
	Type            string         `json:"type,omitempty"`
	Status          string         `json:"status,omitempty"`
	EnqueuedTime    string         `json:"enqueuedTime,omitempty"`
	DatabaseVersion string         `json:"databaseVersion,omitempty"`
	Instance        string         `json:"instance,omitempty"`
	SelfLink        string         `json:"selfLink,omitempty"`
}

func (b *backupRun) accept(in *row) (string, error) {
	if err := in.names("", b.Instance); err != nil {
		return "", err
	}
	*b = backupRun{ID: jsonwire.Int64(max(in.now.UnixMilli(), in.lastRun+1)), Description: b.Description, EnqueuedTime: stamp(in.now), DatabaseVersion: in.DatabaseVersion}
	if len(b.Description) > maxText {
		return "", invalid("backupRun.description has at most 1024 bytes in the simulator.")
	}
	return strconv.FormatInt(int64(b.ID), 10), nil
}

func (b *backupRun) show(_, instance, link string) {
	b.Kind, b.Type, b.Status, b.Instance, b.SelfLink = "sql#backupRun", "ON_DEMAND", enqueued, instance, link
}
