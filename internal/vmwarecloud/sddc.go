package vmwarecloud

import (
	"cmp"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

// The states of an SDDC, a cluster and a host that the simulator uses. The API
// has more, such as READY, and none of them would be true here.
const (
	stateFailed  = "FAILED"
	stateDeleted = "DELETED"
)

const nothingRuns = "TenkaCloud Simulator runs no ESXi host, vCenter Server or NSX."

// entity has the members of every record of the API.
type entity struct {
	ID            string `json:"id"`
	Created       string `json:"created"`
	Updated       string `json:"updated"`
	Version       int    `json:"version"`
	UserID        string `json:"user_id"`
	UserName      string `json:"user_name"`
	UpdatedBy     string `json:"updated_by_user_id"`
	UpdatedByName string `json:"updated_by_user_name"`
}

func (c *call) entity(id, created, owner string) entity {
	return entity{id, created, created, 1, owner, owner, owner, owner}
}

type sddc struct {
	entity
	OrgID     string         `json:"org_id"`
	Name      string         `json:"name"`
	Provider  string         `json:"provider"`
	State     string         `json:"sddc_state"`
	Type      string         `json:"sddc_type,omitempty"`
	LinkState string         `json:"account_link_state"`
	Resources resourceConfig `json:"resource_config"`
}

type resourceConfig struct {
	SDDCID         string    `json:"sddc_id"`
	Provider       string    `json:"provider"`
	Region         string    `json:"region"`
	DeploymentType string    `json:"deployment_type"`
	Zones          []string  `json:"availability_zones,omitempty"`
	VPC            vpcInfo   `json:"vpc_info"`
	VXLAN          string    `json:"vxlan_subnet,omitempty"`
	SkipVXLAN      *bool     `json:"skip_creating_vxlan,omitempty"`
	SSODomain      string    `json:"sso_domain"`
	Size           sddcSize  `json:"sddc_size"`
	Links          []link    `json:"account_link_sddc_config,omitempty"`
	Clusters       []cluster `json:"clusters"`
}

type vpcInfo struct {
	CIDR string `json:"vpc_cidr"`
}

type sddcSize struct {
	Size string `json:"size"`
}

type link struct {
	Account string   `json:"connected_account_id"`
	Subnets []string `json:"customer_subnet_ids"`
}

type cluster struct {
	ID        string         `json:"cluster_id"`
	Name      string         `json:"cluster_name"`
	State     string         `json:"cluster_state"`
	Zones     []string       `json:"availability_zones,omitempty"`
	Hosts     []host         `json:"esx_host_list"`
	Host      hostInfo       `json:"esx_host_info"`
	Cores     int            `json:"host_cpu_cores_count,omitempty"`
	VSAN      string         `json:"vsan_version,omitempty"`
	Licensing map[string]any `json:"msft_license_config,omitempty"`
}

type hostInfo struct {
	Type string `json:"instance_type,omitempty"`
}

type host struct {
	ID       string `json:"esx_id"`
	Provider string `json:"provider"`
	State    string `json:"esx_state"`
	Type     string `json:"instance_type,omitempty"`
	Zone     string `json:"availability_zone,omitempty"`
}

// addHosts gives a cluster hosts that alternate between its zones.
func (c *cluster) addHosts(count int) {
	for range count {
		h := host{ID: newID(), Provider: "AWS", State: stateFailed, Type: c.Host.Type}
		if len(c.Zones) > 0 {
			h.Zone = c.Zones[len(c.Hosts)%len(c.Zones)]
		}
		c.Hosts = append(c.Hosts, h)
	}
}

// hostCount holds the number of hosts of a cluster against the rules of the service.
func (s *sddc) hostCount(count int) error {
	switch {
	case s.Type == singleHost && count != 1:
		return invalid("An SDDC of the type 1NODE has one cluster with one host.")
	case s.Type != singleHost && (count < 2 || count > maxHosts):
		return invalid("A cluster has 2 to %d hosts. One host needs the SDDC type 1NODE.", maxHosts)
	case s.Resources.DeploymentType == multiAZ && count%2 != 0:
		return invalid("A MultiAZ cluster has the same number of hosts in both Availability Zones.")
	}
	return nil
}

// space refuses more hosts than the management network can address.
func (s *sddc) space() error {
	hosts := 0
	for _, c := range s.Resources.Clusters {
		hosts += len(c.Hosts)
	}
	prefix := netip.MustParsePrefix(s.Resources.VPC.CIDR)
	if limit := managementHosts[prefix.Bits()]; hosts > limit {
		return invalid("The management CIDR %s is large enough for %d hosts.", prefix, limit)
	}
	return nil
}

var (
	regionPattern = regexp.MustCompile(`^[A-Z]{2}(_[A-Z]+)+_[0-9]$`)
	// managementHosts are the hosts for each length of the management CIDR.
	managementHosts = map[int]int{16: 4091, 20: 251, 23: 27}
	private         = prefixes("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")
	reserved        = prefixes("10.0.0.0/15", "172.31.0.0/16")
)

func prefixes(texts ...string) []netip.Prefix {
	out := []netip.Prefix{}
	for _, text := range texts {
		out = append(out, netip.MustParsePrefix(text))
	}
	return out
}

func regionName(name string) string { return strings.ReplaceAll(strings.ToUpper(name), "-", "_") }

func network(member, text string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(text)
	if err != nil || !prefix.Addr().Is4() || prefix.Masked() != prefix {
		return prefix, invalid("The member %s must be an IPv4 network such as 10.2.0.0/16.", member)
	}
	return prefix, nil
}

// managementCIDR checks the network of vCenter Server, NSX and the hosts.
func managementCIDR(text string) (netip.Prefix, error) {
	prefix, err := network("vpc_cidr", text)
	if err != nil {
		return prefix, err
	}
	inside := slices.ContainsFunc(private, func(p netip.Prefix) bool { return p.Bits() <= prefix.Bits() && p.Contains(prefix.Addr()) })
	if managementHosts[prefix.Bits()] == 0 || !inside || slices.ContainsFunc(reserved, prefix.Overlaps) {
		return prefix, invalid("The member vpc_cidr must be a private network (RFC 1918) of the size /16, /20 or /23, outside the reserved networks 10.0.0.0/15 and 172.31.0.0/16.")
	}
	return prefix, nil
}

type sddcRequest struct {
	Name       string `json:"name"`
	Provider   string `json:"provider"`
	Hosts      int    `json:"num_hosts"`
	Region     string `json:"region"`
	Type       string `json:"sddc_type"`
	Deployment string `json:"deployment_type"`
	HostType   string `json:"host_instance_type"`
	Links      []link `json:"account_link_sddc_config"`
	LinkConfig struct {
		Delay bool `json:"delay_account_link"`
	} `json:"account_link_config"`
	VPCCIDR   string `json:"vpc_cidr"`
	VXLAN     string `json:"vxlan_subnet"`
	SkipVXLAN *bool  `json:"skip_creating_vxlan"`
	SSODomain string `json:"sso_domain"`
	Size      string `json:"size"`
	VSAN      string `json:"vsan_version"`

	Licensing map[string]any `json:"msft_license_config"`
}

// plan turns a request into the configuration of an SDDC.
func (c *call) plan(in sddcRequest) (record, error) {
	region := regionName(in.Region)
	if !regionPattern.MatchString(region) {
		return record{}, invalid("The member region must be a Region such as US_WEST_2 or us-west-2.")
	}
	r := record{SDDC: sddc{entity: c.entity(newID(), c.now, c.subject), OrgID: c.org.ID, Name: in.Name, Provider: in.Provider, State: stateFailed, Type: in.Type, LinkState: "UNLINKED"}}
	r.SDDC.Resources = resourceConfig{SDDCID: r.SDDC.ID, Provider: in.Provider, Region: region, DeploymentType: cmp.Or(in.Deployment, singleAZ), VXLAN: in.VXLAN, SkipVXLAN: in.SkipVXLAN,
		VPC: vpcInfo{cmp.Or(in.VPCCIDR, "10.2.0.0/16")}, SSODomain: cmp.Or(in.SSODomain, "vmc.local"), Size: sddcSize{strings.ToUpper(cmp.Or(in.Size, "medium"))}}
	if in.Type == singleHost && in.Deployment == multiAZ {
		return r, invalid("An SDDC of the type 1NODE cannot be MultiAZ.")
	}
	if err := r.SDDC.hostCount(in.Hosts); err != nil {
		return r, err
	}
	management, err := managementCIDR(r.SDDC.Resources.VPC.CIDR)
	if err != nil {
		return r, err
	}
	if in.VXLAN != "" {
		segment, err := network("vxlan_subnet", in.VXLAN)
		if err != nil {
			return r, err
		}
		if segment.Overlaps(management) {
			return r, invalid("The networks vxlan_subnet and vpc_cidr overlap.")
		}
	}
	switch {
	case len(in.Links) > 0:
		err = c.connect(&r, in.Links, management)
	case in.Type == singleHost && in.LinkConfig.Delay:
		r.SDDC.LinkState = "DELAYED"
	default:
		err = invalid("The member account_link_sddc_config is required. Only an SDDC of the type 1NODE can wait for its AWS account, with account_link_config.delay_account_link.")
	}
	if err != nil {
		return r, err
	}
	r.addCluster(in.Hosts, cluster{Host: hostInfo{in.HostType}, VSAN: in.VSAN, Licensing: in.Licensing})
	return r, r.SDDC.space()
}

func (r *record) addCluster(hosts int, added cluster) string {
	r.Clusters++
	added.ID, added.Name, added.State, added.Zones = newID(), "Cluster-"+decimal(r.Clusters), stateFailed, r.SDDC.Resources.Zones
	added.addHosts(hosts)
	r.SDDC.Resources.Clusters = append(r.SDDC.Resources.Clusters, added)
	return added.ID
}

func createSDDC(c *call) (any, error) {
	var in sddcRequest
	if err := into(c.body, &in); err != nil {
		return nil, err
	}
	r, err := c.plan(in)
	if err != nil {
		return nil, err
	}
	if c.query["validateOnly"] == true {
		return c.finish("SDDC-VALIDATE", "", "")
	}
	if err = c.add(r); err != nil {
		return nil, err
	}
	return c.fail("SDDC-PROVISION", r.SDDC.ID, "")
}

func listSDDCs(c *call) (any, error) {
	found, err := c.records(c.query["includeDeleted"] == true)
	sddcs := make([]sddc, len(found))
	for i, r := range found {
		sddcs[i] = r.SDDC
	}
	return sddcs, err
}

func getSDDC(c *call) (any, error) {
	r, err := c.record()
	return r.SDDC, err
}

func renameSDDC(c *call) (any, error) {
	r, err := c.editable()
	if err != nil {
		return nil, err
	}
	r.SDDC.Name = c.body["name"].(string)
	if err = c.update(r); err != nil {
		return nil, err
	}
	return getSDDC(c)
}

func deleteSDDC(c *call) (any, error) {
	r, err := c.editable()
	if err != nil {
		return nil, err
	}
	if c.query["retain_configuration"] == true {
		return nil, invalid("The configuration can be kept as a template only for an SDDC that is active. %s", nothingRuns)
	}
	r.SDDC.State, r.SDDC.Resources.Clusters, r.Connections = stateDeleted, []cluster{}, nil
	if err = c.update(r); err != nil {
		return nil, err
	}
	return c.finish("SDDC-DELETE", r.SDDC.ID, "")
}

func getPrimaryCluster(c *call) (any, error) {
	r, err := c.editable()
	if err != nil {
		return nil, err
	}
	return r.SDDC.Resources.Clusters[0], nil
}

func addCluster(c *call) (any, error) {
	r, err := c.editable()
	if err != nil {
		return nil, err
	}
	if r.SDDC.Type == singleHost {
		return nil, invalid("An SDDC of the type 1NODE has one cluster.")
	}
	if len(r.SDDC.Resources.Clusters) >= maxClusters {
		return nil, &fault{http.StatusBadRequest, "LIMIT_EXCEEDED", "An SDDC has at most 20 clusters."}
	}
	hosts := c.body["num_hosts"].(int)
	if err = r.SDDC.hostCount(hosts); err != nil {
		return nil, err
	}
	added := cluster{}
	added.Host.Type, _ = c.body["host_instance_type"].(string)
	added.Cores, _ = c.body["host_cpu_cores_count"].(int)
	added.Licensing, _ = c.body["msft_license_config"].(map[string]any)
	id := r.addCluster(hosts, added)
	if err = r.SDDC.space(); err == nil {
		err = c.update(r)
	}
	if err != nil {
		return nil, err
	}
	return c.fail("CLUSTER-PROVISION", r.SDDC.ID, id)
}

// cluster finds a cluster of an SDDC.
func (r *record) cluster(id string) (int, error) {
	i := slices.IndexFunc(r.SDDC.Resources.Clusters, func(c cluster) bool { return c.ID == id })
	if i < 0 {
		return i, missing("cluster", id)
	}
	return i, nil
}

func removeCluster(c *call) (any, error) {
	r, err := c.editable()
	if err != nil {
		return nil, err
	}
	i, err := r.cluster(c.path["cluster"])
	if err != nil {
		return nil, err
	}
	if i == 0 {
		return nil, invalid("The primary cluster goes only with its SDDC.")
	}
	r.SDDC.Resources.Clusters = slices.Delete(r.SDDC.Resources.Clusters, i, i+1)
	if err = c.update(r); err != nil {
		return nil, err
	}
	return c.finish("CLUSTER-DELETE", r.SDDC.ID, c.path["cluster"])
}

func changeHosts(c *call) (any, error) {
	r, err := c.editable()
	if err != nil {
		return nil, err
	}
	i, count := 0, c.body["num_hosts"].(int)
	if id, named := c.body["cluster_id"].(string); named {
		if i, err = r.cluster(id); err != nil {
			return nil, err
		}
	}
	target := &r.SDDC.Resources.Clusters[i]
	named, _ := c.body["esxs"].([]any)
	finish := c.finish
	switch action := c.query["action"]; {
	case count == 0:
		return nil, invalid("The member num_hosts must be at least 1.")
	case action == nil || action == "add":
		if len(named) > 0 {
			return nil, invalid("The member esxs names hosts to remove.")
		}
		if count > maxHosts {
			return nil, invalid("A cluster has at most %d hosts.", maxHosts)
		}
		target.addHosts(count)
		finish = c.fail
	case action == "remove":
		if err = target.removeHosts(count, named); err != nil {
			return nil, err
		}
	default:
		return nil, invalid("The simulator serves the actions add and remove. The others are privileged or change disks.")
	}
	if err = r.SDDC.hostCount(len(target.Hosts)); err == nil {
		err = r.SDDC.space()
	}
	if err == nil {
		err = c.update(r)
	}
	if err != nil {
		return nil, err
	}
	if c.query["action"] == "remove" {
		return finish("ESX-DELETE", r.SDDC.ID, target.ID)
	}
	return finish("ESX-PROVISION", r.SDDC.ID, target.ID)
}

// removeHosts removes the named hosts, or the newest ones.
func (c *cluster) removeHosts(count int, named []any) error {
	if len(named) > 0 && len(named) != count || count > len(c.Hosts) {
		return invalid("The member num_hosts must be the number of the hosts to remove.")
	}
	left := []host{}
	for i, h := range c.Hosts {
		if len(named) == 0 && i < len(c.Hosts)-count || len(named) > 0 && !slices.Contains(named, any(h.ID)) {
			left = append(left, h)
		}
	}
	if len(left) != len(c.Hosts)-count {
		return invalid("The member esxs names a host that the cluster %s does not have, or one twice.", c.ID)
	}
	zones := map[string]int{}
	for _, h := range left {
		zones[h.Zone]++
	}
	for _, zone := range c.Zones {
		if len(c.Zones) == 2 && zones[zone]*2 != len(left) {
			return invalid("A MultiAZ cluster has the same number of hosts in both Availability Zones.")
		}
	}
	c.Hosts = left
	return nil
}
