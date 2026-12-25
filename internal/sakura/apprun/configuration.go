package apprun

import (
	"net/http"
	"net/netip"
	"slices"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/sakura/control"
)

// configuration is what a version saves and what the API answers. It has no
// place for a secret value or a registry password: nothing here would use them,
// so they are checked and forgotten.
type configuration struct {
	Timeout     int         `json:"timeout_seconds"`
	Port        int         `json:"port"`
	MinScale    int         `json:"min_scale"`
	MaxScale    int         `json:"max_scale"`
	Concurrency int         `json:"scale_target_concurrency"`
	Components  []component `json:"components"`
}

type component struct {
	Name   string     `json:"name"`
	CPU    string     `json:"max_cpu"`
	Memory string     `json:"max_memory"`
	Source source     `json:"deploy_source"`
	Env    []variable `json:"env"`
	Secret []secret   `json:"secret"`
	Probe  *probe     `json:"probe"`
}

type source struct {
	Registry registry `json:"container_registry"`
}

type registry struct {
	Image    string `json:"image"`
	Server   string `json:"server,omitempty"`
	Username string `json:"username,omitempty"`
}

type variable struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type secret struct {
	Key string `json:"key"`
}

type probe struct {
	HTTP *httpGet `json:"http_get"`
}

type httpGet struct {
	Path    string   `json:"path"`
	Port    int      `json:"port"`
	Headers []header `json:"headers"`
}

type header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// settings is the input that creating and changing an application share. A
// field that is absent keeps the value of the latest version.
type settings struct {
	Timeout     *int              `json:"timeout_seconds"`
	Port        *int              `json:"port"`
	MinScale    *int              `json:"min_scale"`
	MaxScale    *int              `json:"max_scale"`
	Concurrency *int              `json:"scale_target_concurrency"`
	Components  *[]componentInput `json:"components"`
}

type componentInput struct {
	Name   string `json:"name"`
	CPU    string `json:"max_cpu"`
	Memory string `json:"max_memory"`
	Source struct {
		Registry *struct {
			Image    string  `json:"image"`
			Server   *string `json:"server"`
			Username *string `json:"username"`
			Password *string `json:"password"`
			Action   *string `json:"action"`
		} `json:"container_registry"`
	} `json:"deploy_source"`
	Env    []variable `json:"env"`
	Secret []struct {
		Key   string  `json:"key"`
		Value *string `json:"value"`
	} `json:"secret"`
	Probe *probe `json:"probe"`
}

func invalid(field, message string) error {
	return control.Refuse(http.StatusBadRequest, message, "invalid", "body", field)
}

var reservedPorts = []int{8008, 8012, 8013, 8022, 8443, 9090, 9091}
var reservedNames = []string{"K_SERVICE", "K_CONFIGURATION", "K_REVISION", "PORT"}
var resources = []string{"0.5/1Gi", "1/1Gi", "1/2Gi", "2/2Gi", "2/4Gi"}

const (
	maxVariables = 100
	maxHeaders   = 5
)

func validPort(port int) bool {
	return port >= 1 && port <= 65535 && !slices.Contains(reservedPorts, port)
}

func length(value string, least, most int) bool {
	n := utf8.RuneCountInString(value)
	return n >= least && n <= most
}

// apply returns the configuration that the input makes of latest, the zero value
// for a new application. replaced reports that the input carries a secret or a
// password, which cannot be compared with the forgotten one of latest.
func (in settings) apply(latest configuration) (next configuration, replaced bool, err error) {
	next = latest
	for _, f := range []struct {
		in          *int
		out         *int
		least, most int
		name        string
	}{
		{in.Timeout, &next.Timeout, 1, 300, "timeout_seconds"},
		{in.Port, &next.Port, 1, 65535, "port"},
		{in.MinScale, &next.MinScale, 0, 10, "min_scale"},
		{in.MaxScale, &next.MaxScale, 1, 10, "max_scale"},
		{in.Concurrency, &next.Concurrency, 50, 200, "scale_target_concurrency"},
	} {
		if f.in != nil {
			*f.out = *f.in
		}
		if *f.out < f.least || *f.out > f.most {
			return next, false, invalid(f.name, f.name+" is out of its range")
		}
	}
	if !validPort(next.Port) {
		return next, false, invalid("port", "The port is reserved")
	}
	if next.MinScale > next.MaxScale {
		return next, false, invalid("min_scale", "min_scale must not be larger than max_scale")
	}
	if in.Components == nil {
		return next, false, nil
	}
	if len(*in.Components) != 1 {
		return next, false, invalid("components", "An application has exactly one component")
	}
	previous := component{}
	if len(latest.Components) == 1 {
		previous = latest.Components[0]
	}
	c, replaced, err := (*in.Components)[0].apply(previous)
	next.Components = []component{c}
	return next, replaced, err
}

func (in componentInput) apply(previous component) (c component, replaced bool, err error) {
	c = component{Name: in.Name, CPU: in.CPU, Memory: in.Memory, Env: append([]variable{}, in.Env...), Secret: []secret{}, Probe: in.Probe}
	if !length(c.Name, 1, 255) {
		return c, false, invalid("components.name", "The component name must have 1 to 255 characters")
	}
	if !slices.Contains(resources, c.CPU+"/"+c.Memory) {
		return c, false, invalid("components.max_cpu", "The combination of max_cpu and max_memory is not offered")
	}

	from := in.Source.Registry
	if from == nil || !length(from.Image, 1, 128) {
		return c, false, invalid("components.deploy_source", "container_registry needs an image of 1 to 128 characters")
	}
	c.Source.Registry.Image = from.Image
	given := []*string{from.Server, from.Username, from.Password}
	count := len(slices.DeleteFunc(slices.Clone(given), func(s *string) bool { return s == nil }))
	switch {
	case from.Action != nil && *from.Action == "keep":
		if count != 0 || previous.Source.Registry.Username == "" {
			return c, false, invalid("components.deploy_source.container_registry.action", "keep needs saved credentials and takes no new ones")
		}
		c.Source.Registry.Server, c.Source.Registry.Username = previous.Source.Registry.Server, previous.Source.Registry.Username
	case from.Action != nil && *from.Action != "new":
		return c, false, invalid("components.deploy_source.container_registry.action", "action must be new or keep")
	case count == len(given):
		if !length(*from.Server, 1, 128) || !length(*from.Username, 1, 63) || !length(*from.Password, 1, 63) {
			return c, false, invalid("components.deploy_source.container_registry", "The registry credentials are out of their length")
		}
		c.Source.Registry.Server, c.Source.Registry.Username, replaced = *from.Server, *from.Username, true
	case count != 0:
		return c, false, invalid("components.deploy_source.container_registry", "Registry credentials need server, username and password together")
	}

	if len(in.Env)+len(in.Secret) > maxVariables {
		return c, false, invalid("components.env", "A component has at most 100 variables")
	}
	names := map[string]bool{}
	check := func(field, key, value string) error {
		if len(key) < 1 || len(key) > 128 || slices.Contains(reservedNames, key) || names[key] {
			return invalid(field, "A variable name must be unique, not reserved and have 1 to 128 bytes")
		}
		names[key] = true
		if len(value) < 1 || len(value) > 512 {
			return invalid(field, "A variable value must have 1 to 512 bytes")
		}
		return nil
	}
	for _, v := range in.Env {
		if err = check("components.env", v.Key, v.Value); err != nil {
			return c, false, err
		}
	}
	for _, v := range in.Secret {
		value := "kept"
		if v.Value != nil {
			value, replaced = *v.Value, true
		} else if !slices.Contains(previous.Secret, secret{v.Key}) {
			return c, false, invalid("components.secret", "A secret without a value needs one saved in the latest version")
		}
		if err = check("components.secret", v.Key, value); err != nil {
			return c, false, err
		}
		c.Secret = append(c.Secret, secret{v.Key})
	}

	if c.Probe != nil && c.Probe.HTTP != nil {
		get := *c.Probe.HTTP
		get.Headers = append([]header{}, get.Headers...)
		c.Probe = &probe{&get}
		if get.Path == "" || get.Path[0] != '/' || !length(get.Path, 1, 1024) || !validPort(get.Port) || len(get.Headers) > maxHeaders {
			return c, false, invalid("components.probe", "A probe needs a path that starts with /, a port that is not reserved and at most 5 headers")
		}
		for _, h := range get.Headers {
			if !length(h.Name, 1, 255) || !length(h.Value, 0, 1024) {
				return c, false, invalid("components.probe", "A probe header needs a name")
			}
		}
	}
	return c, replaced, nil
}

const maxTargets = 4

// target is one saved share of the traffic. Without a version it follows the
// latest one.
type target struct {
	Version string `json:"version,omitempty"`
	Percent int    `json:"percent"`
}

type targetInput struct {
	Latest  *bool   `json:"is_latest_version"`
	Version *string `json:"version_name"`
	Percent *int    `json:"percent"`
}

func readTargets(in []targetInput, versions []version) ([]target, error) {
	if len(in) < 1 || len(in) > maxTargets {
		return nil, invalid("", "The traffic has 1 to 4 targets")
	}
	total := 0
	out := []target{}
	for _, t := range in {
		if (t.Latest == nil) == (t.Version == nil) || t.Percent == nil || *t.Percent < 0 || *t.Percent > 100 || t.Latest != nil && !*t.Latest {
			return nil, invalid("percent", "A target needs a percent and either is_latest_version true or version_name")
		}
		next := target{Percent: *t.Percent}
		if t.Version != nil {
			next.Version = *t.Version
			if !slices.ContainsFunc(versions, func(v version) bool { return v.Name == next.Version }) {
				return nil, invalid("version_name", "The application has no version of the name")
			}
		}
		if slices.ContainsFunc(out, func(other target) bool { return other.Version == next.Version }) {
			return nil, invalid("version_name", "A version is named twice")
		}
		total += next.Percent
		out = append(out, next)
	}
	if total != 100 {
		return nil, invalid("percent", "The percents must add up to 100")
	}
	return out, nil
}

const maxSources = 10

type packetFilter struct {
	Enabled  bool           `json:"is_enabled"`
	Settings []filterSource `json:"settings"`
}

type filterSource struct {
	IP     string `json:"from_ip"`
	Length *int   `json:"from_ip_prefix_length"`
}

type filterInput struct {
	Enabled  *bool           `json:"is_enabled"`
	Settings *[]filterSource `json:"settings"`
}

func (in filterInput) apply(f packetFilter) (packetFilter, error) {
	if in.Enabled != nil {
		f.Enabled = *in.Enabled
	}
	if in.Settings != nil {
		f.Settings = append([]filterSource{}, *in.Settings...)
	}
	if len(f.Settings) > maxSources || f.Enabled && len(f.Settings) == 0 {
		return f, invalid("settings", "An enabled packet filter has 1 to 10 sources")
	}
	for _, s := range f.Settings {
		if ip, err := netip.ParseAddr(s.IP); err != nil || !ip.Is4() || s.Length == nil || *s.Length < 0 || *s.Length > 32 {
			return f, invalid("settings", "A source is an IPv4 address with a prefix length of 0 to 32")
		}
	}
	return f, nil
}
