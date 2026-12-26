package vmwarecloud

import (
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

func decimal(n int) string { return strconv.Itoa(n) }

type orgAnswer struct {
	entity
	Name         string `json:"name"`
	DisplayName  string `json:"display_name"`
	ProjectState string `json:"project_state"`
}

func (c *call) orgAnswer() orgAnswer {
	return orgAnswer{c.entity(c.org.ID, c.org.Created, c.cfg.Owner), "tenkacloud-simulator", "TenkaCloud Simulator", "CREATED"}
}

func listOrgs(c *call) (any, error) { return []orgAnswer{c.orgAnswer()}, nil }
func getOrg(c *call) (any, error)   { return c.orgAnswer(), nil }

const awsAccount = "000000000000"

func listAccounts(c *call) (any, error) {
	if provider := c.query["provider"]; provider != nil && provider != "AWS" {
		return []any{}, nil
	}
	return []any{struct {
		entity
		OrgID   string `json:"org_id"`
		Account string `json:"account_number"`
		State   string `json:"state"`
	}{c.entity(c.org.Account, c.org.Created, c.cfg.Owner), c.org.ID, awsAccount, "ACTIVE"}}, nil
}

func (c *call) knownAccount(id any) error {
	if id != c.org.Account {
		return invalid("There is no connected AWS account %v.", id)
	}
	return nil
}

func (c *call) subnets(region string) ([]Subnet, error) {
	return c.cfg.Subnets(c, c.tx, strings.ReplaceAll(strings.ToLower(region), "_", "-"))
}

// fits reports whether a subnet has room for the addresses of an SDDC.
func (s Subnet) fits() bool {
	prefix, err := netip.ParsePrefix(s.CIDR)
	return err == nil && prefix.Bits() <= 26
}

const tooSmall = "The CIDR block of the subnet must be /26 or larger."

func listSubnets(c *call) (any, error) {
	if err := c.knownAccount(c.query["linkedAccountId"]); err != nil {
		return nil, err
	}
	region, _ := c.query["region"].(string)
	if id, named := c.query["sddc"].(string); named {
		c.path["sddc"] = id
		r, err := c.editable()
		if err != nil {
			return nil, err
		}
		region = r.SDDC.Resources.Region
	}
	if region = regionName(region); !regionPattern.MatchString(region) {
		return nil, invalid("The query parameter region must be a Region such as US_WEST_2 or us-west-2.")
	}
	found, err := c.subnets(region)
	if err != nil {
		return nil, err
	}
	type info struct {
		ID         string `json:"subnet_id"`
		Name       string `json:"name,omitempty"`
		CIDR       string `json:"subnet_cidr_block"`
		Zone       string `json:"availability_zone"`
		ZoneID     string `json:"availability_zone_id,omitempty"`
		VPC        string `json:"vpc_id"`
		VPCCIDR    string `json:"vpc_cidr_block"`
		Region     string `json:"region_name"`
		Account    string `json:"connected_account_id"`
		Compatible bool   `json:"compatible"`
		Note       string `json:"note,omitempty"`
	}
	type vpc struct {
		ID      string `json:"vpc_id"`
		CIDR    string `json:"cidr_block"`
		Subnets []info `json:"subnets"`
	}
	zones, vpcs := []string{}, map[string]*vpc{}
	for _, s := range found {
		if vpcs[s.VPC] == nil {
			vpcs[s.VPC] = &vpc{ID: s.VPC, CIDR: s.VPCCIDR}
		}
		item := info{s.ID, s.Name, s.CIDR, s.Zone, s.ZoneID, s.VPC, s.VPCCIDR, region, c.org.Account, s.fits(), ""}
		if !item.Compatible {
			item.Note = tooSmall
		}
		vpcs[s.VPC].Subnets, zones = append(vpcs[s.VPC].Subnets, item), append(zones, s.Zone)
	}
	slices.Sort(zones)
	return map[string]any{"customer_available_zones": slices.Compact(zones), "vpc_map": vpcs}, nil
}

// connection is the link of an SDDC to one subnet of the AWS account.
type connection struct {
	entity
	OrgID   string `json:"org_id"`
	SDDCID  string `json:"sddc_id"`
	Account string `json:"connected_account_id"`
	State   string `json:"state"`
	Order   int    `json:"connection_order"`
	Subnet  string `json:"subnet_id"`
	CIDR    string `json:"cidr_block_subnet"`
	Zone    string `json:"subnet_availability_zone"`
	VPC     string `json:"vpc_id"`
	VPCCIDR string `json:"cidr_block_vpc"`
}

// connect checks the subnets of a request and records the connections. Without
// a running SDDC they are BROKEN.
func (c *call) connect(r *record, links []link, management netip.Prefix) error {
	config := &r.SDDC.Resources
	want := map[string]int{singleAZ: 1, multiAZ: 2}[config.DeploymentType]
	if len(links) != 1 || len(links[0].Subnets) != want {
		return invalid("A %s SDDC needs one account link with %d subnets, each in its own Availability Zone.", config.DeploymentType, want)
	}
	if err := c.knownAccount(links[0].Account); err != nil {
		return err
	}
	found, err := c.subnets(config.Region)
	if err != nil {
		return err
	}
	for i, id := range links[0].Subnets {
		at := slices.IndexFunc(found, func(s Subnet) bool { return s.ID == id })
		if at < 0 {
			return invalid("The connected AWS account has no subnet %s in %s.", id, config.Region)
		}
		s := found[at]
		vpc, err := netip.ParsePrefix(s.VPCCIDR)
		switch {
		case err != nil:
			return err
		case !s.fits():
			return invalid("The subnet %s is not compatible. %s", id, tooSmall)
		case slices.Contains(config.Zones, s.Zone):
			return invalid("The subnets of a MultiAZ SDDC must be in different Availability Zones.")
		case i > 0 && s.VPC != r.Connections[0].VPC:
			return invalid("The subnets of an SDDC must be in one VPC.")
		case vpc.Overlaps(management):
			return invalid("The network %s of the VPC and vpc_cidr overlap.", s.VPCCIDR)
		}
		config.Zones = append(config.Zones, s.Zone)
		r.Connections = append(r.Connections, connection{c.entity(newID(), c.now, c.subject), c.org.ID, r.SDDC.ID, links[0].Account, "BROKEN", i + 1, s.ID, s.CIDR, s.Zone, s.VPC, s.VPCCIDR})
	}
	config.Links = links
	return nil
}

func listConnections(c *call) (any, error) {
	found, err := c.records(false)
	connections := []connection{}
	for _, r := range found {
		if id := c.query["sddc"]; id == nil || id == r.SDDC.ID {
			connections = append(connections, r.Connections...)
		}
	}
	return connections, err
}

type task struct {
	entity
	OrgID        string            `json:"org_id"`
	Type         string            `json:"task_type"`
	Status       string            `json:"status"`
	Progress     int               `json:"progress_percent"`
	Started      string            `json:"start_time"`
	Ended        string            `json:"end_time"`
	ResourceType string            `json:"resource_type"`
	ResourceID   string            `json:"resource_id,omitempty"`
	Error        string            `json:"error_message,omitempty"`
	Params       map[string]string `json:"params,omitempty"`
}

// finish records a task whose whole work was a change of configuration.
func (c *call) finish(kind, sddc, cluster string) (any, error) {
	return c.task(task{Type: kind, Status: "FINISHED", Progress: 100, ResourceID: sddc}, cluster)
}

// fail records a task that would have to provision hosts.
func (c *call) fail(kind, sddc, cluster string) (any, error) {
	return c.task(task{Type: kind, Status: "FAILED", ResourceID: sddc, Error: "The configuration is saved, but nothing was provisioned. " + nothingRuns}, cluster)
}

func (c *call) task(t task, cluster string) (any, error) {
	t.entity, t.OrgID, t.ResourceType, t.Started, t.Ended = c.entity(newID(), c.now, c.subject), c.org.ID, "SDDC", c.now, c.now
	if cluster != "" {
		t.Params = map[string]string{"clusterId": cluster}
	}
	err := c.save("INSERT INTO vmware_cloud_tasks(document, id) VALUES(?,?)", t, t.ID)
	if err == nil {
		_, err = c.tx.ExecContext(c, "DELETE FROM vmware_cloud_tasks WHERE seq<=(SELECT MAX(seq) FROM vmware_cloud_tasks)-?", maxTasks)
	}
	return t, err
}

func listTasks(c *call) (any, error) {
	return documents[task](c, "SELECT document FROM vmware_cloud_tasks ORDER BY seq DESC")
}

func getTask(c *call) (any, error) {
	found, err := documents[task](c, "SELECT document FROM vmware_cloud_tasks WHERE id=?", c.path["task"])
	if err == nil && len(found) == 0 {
		err = missing("task", c.path["task"])
	}
	if err != nil {
		return nil, err
	}
	return found[0], nil
}

func cancelTask(c *call) (any, error) {
	if _, err := getTask(c); err != nil {
		return nil, err
	}
	return nil, &fault{http.StatusBadRequest, "INVALID_REQUEST", "The task has already ended, so it cannot be cancelled."}
}
