package catalog

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	tnbTestVNFD = "6a792e0c-be2a-45fa-989e-5f89d94ca898"
	tnbTestNSD  = "a1b2c3d4-5678-90ab-cdef-0123456789ab"
)

func tnbHarness(t *testing.T) *harness {
	h := newHarness(t, telcoNetworkBuilder)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 345_000_000, time.UTC)
	return h
}

func tnbZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := zip.NewWriter(&buffer)
	for name, content := range files {
		entry, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func tnbVNFDText(id string) string {
	return `tosca_definitions_version: tnb_simple_yaml_1_0
topology_template:
  inputs:
    replicas:
      type: String
      default: 2
  node_templates:
    SampleVNF:
      type: tosca.nodes.AWS.VNF
      properties:
        descriptor_id: "` + id + `"
        descriptor_version: "1.0.0"
        descriptor_name: "Test VNF"
        provider: "Operator"
      requirements:
        helm: SampleHelm
    SampleHelm:
      type: tosca.nodes.AWS.Artifacts.Helm
      properties:
        implementation: "./vnf-helm"
`
}

func tnbNSDText(vnfd string) string {
	return `tosca_definitions_version: tnb_simple_yaml_1_0
vnfds:
  - descriptor_id: "` + vnfd + `"
    namespace: "core"
topology_template:
  inputs:
    cidr_block:
      type: String
      default: "10.0.0.0/24"
  node_templates:
    SampleNS:
      type: tosca.nodes.AWS.NS
      properties:
        descriptor_id: "` + tnbTestNSD + `"
        descriptor_version: "1.0.0"
        descriptor_name: "Test NS"
    SampleVPC:
      type: tosca.nodes.AWS.Networking.VPC
      properties:
        cidr_block: { get_input: cidr_block }
`
}

func tnbFunctionZip(t *testing.T, id string) []byte {
	return tnbZip(t, map[string]string{"TOSCA-Metadata/TOSCA.meta": "TOSCA-Meta-File-Version: 1.0\nEntry-Definitions: Definitions/vnfd.yaml\n",
		"Definitions/vnfd.yaml": tnbVNFDText(id), "vnf-helm/Chart.yaml": "name: sample\n"})
}

func tnbNetworkZip(t *testing.T, vnfd string) []byte {
	return tnbZip(t, map[string]string{"nsd.yaml": tnbNSDText(vnfd)})
}

func (h *harness) tnbRaw(region, method, path string, body []byte, contentType string) reply {
	h.t.Helper()
	b := h.binding(tnbModel)
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	switch {
	case strings.HasSuffix(path, "/vnfd") || strings.HasSuffix(path, "/nsd"):
		req.Header.Set("Accept", "text/plain")
	case strings.HasSuffix(path, "_content") && method == "GET":
		req.Header.Set("Accept", "application/zip")
	}
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) tnbJSON(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	return h.tnbRaw(region, method, path, body, "application/json")
}

func (h *harness) tnbFunction(t *testing.T, vnfd string) string {
	t.Helper()
	r := h.tnbJSON("us-east-1", "POST", "/sol/vnfpkgm/v1/vnf_packages", map[string]any{})
	expect(t, r, 201, "")
	id := str(r.body["id"])
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+id+"/package_content", tnbFunctionZip(t, vnfd), "application/zip"), 202, "")
	return id
}

func (h *harness) tnbNetwork(t *testing.T, vnfd string, enable bool) string {
	t.Helper()
	r := h.tnbJSON("us-east-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{})
	expect(t, r, 201, "")
	id := str(r.body["id"])
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+id+"/nsd_content", tnbNetworkZip(t, vnfd), "application/zip"), 200, "")
	if enable {
		expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/nsd/v1/ns_descriptors/"+id, map[string]any{"nsdOperationalState": "ENABLED"}), 200, "")
	}
	return id
}

func tnbRows(t *testing.T, h *harness) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT kind||' '||arn||' '||document||' '||tags||' '||generation FROM aws_catalog_resources WHERE service='tnb' ORDER BY seq",
		"SELECT arn||' '||length(archive)||' '||descriptor FROM aws_tnb_package_content ORDER BY arn",
	} {
		rows, err := h.db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&out, line)
		}
		rows.Close()
	}
	return out.String()
}

func TestTNBOnboardsFunctionAndNetworkPackages(t *testing.T) {
	h := tnbHarness(t)
	fp := h.tnbFunction(t, tnbTestVNFD)
	got := h.tnbJSON("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp, nil)
	expect(t, got, 200, "")
	b := got.body
	if b["onboardingState"] != "ONBOARDED" || b["operationalState"] != "DISABLED" || b["usageState"] != "NOT_IN_USE" || b["vnfdId"] != tnbTestVNFD ||
		b["vnfdVersion"] != "1.0.0" || b["vnfProvider"] != "Operator" || b["vnfProductName"] != "Test VNF" {
		t.Fatalf("function package %s", got.raw)
	}
	meta := b["metadata"].(map[string]any)
	if fmt.Sprint(meta["vnfd"]) != "map[overrides:[map[defaultValue:2 name:replicas]]]" || fmt.Sprint(meta["lastModified"]) != "2026-11-06T12:00:00.345Z" {
		t.Fatalf("metadata %s", got.raw)
	}
	// The VNFD and the archive read back as uploaded.
	vnfd := h.tnbRaw("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/vnfd", nil, "")
	if vnfd.status != 200 || vnfd.header.Get("Content-Type") != "text/plain" || !strings.Contains(vnfd.raw, "tosca.nodes.AWS.VNF") {
		t.Fatalf("vnfd %d %v %s", vnfd.status, vnfd.header, vnfd.raw)
	}
	archive := h.tnbRaw("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/package_content", nil, "")
	if archive.status != 200 || archive.header.Get("Content-Type") != "application/zip" || !bytes.HasPrefix([]byte(archive.raw), []byte("PK")) {
		t.Fatalf("content %d %v", archive.status, archive.header)
	}
	// A second upload to an onboarded package is refused.
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/package_content", tnbFunctionZip(t, tnbTestVNFD), "application/zip"), 400, "ValidationException")

	np := h.tnbNetwork(t, tnbTestVNFD, false)
	net := h.tnbJSON("us-east-1", "GET", "/sol/nsd/v1/ns_descriptors/"+np, nil)
	n := net.body
	if n["nsdOnboardingState"] != "ONBOARDED" || n["nsdId"] != tnbTestNSD || n["nsdName"] != "Test NS" || n["nsdVersion"] != "1.0.0" || fmt.Sprint(n["vnfPkgIds"]) != "["+fp+"]" {
		t.Fatalf("network package %s", net.raw)
	}
	nsd := h.tnbRaw("us-east-1", "GET", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd", nil, "")
	if nsd.status != 200 || !strings.Contains(nsd.raw, "tosca.nodes.AWS.NS") {
		t.Fatalf("nsd %s", nsd.raw)
	}
	// The referenced function package is now in use and cannot be deleted.
	if r := h.tnbJSON("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp, nil); r.body["usageState"] != "IN_USE" {
		t.Fatalf("usage %s", r.raw)
	}
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/vnfpkgm/v1/vnf_packages/"+fp, nil), 400, "ValidationException")
	// Enable, refuse delete while enabled, disable, delete; the function package is free again.
	expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/nsd/v1/ns_descriptors/"+np, map[string]any{"nsdOperationalState": "ENABLED"}), 200, "")
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nsd/v1/ns_descriptors/"+np, nil), 400, "ValidationException")
	expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/nsd/v1/ns_descriptors/"+np, map[string]any{"nsdOperationalState": "DISABLED"}), 200, "")
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nsd/v1/ns_descriptors/"+np, nil), 204, "")
	if r := h.tnbJSON("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp, nil); r.body["usageState"] != "NOT_IN_USE" {
		t.Fatalf("usage after delete %s", r.raw)
	}
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/vnfpkgm/v1/vnf_packages/"+fp, nil), 204, "")
	if rows := tnbRows(t, h); rows != "" {
		t.Fatalf("rows left: %s", rows)
	}
}

func TestTNBValidateChecksWithoutStoring(t *testing.T) {
	h := tnbHarness(t)
	r := h.tnbJSON("us-east-1", "POST", "/sol/vnfpkgm/v1/vnf_packages", map[string]any{})
	fp := str(r.body["id"])
	before := tnbRows(t, h)
	v := h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/package_content/validate", tnbFunctionZip(t, tnbTestVNFD), "application/zip")
	expect(t, v, 202, "")
	if v.body["vnfdId"] != tnbTestVNFD || v.body["vnfProvider"] != "Operator" {
		t.Fatalf("validate %s", v.raw)
	}
	if after := tnbRows(t, h); after != before {
		t.Fatal("validation stored something")
	}
	r = h.tnbJSON("us-east-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{})
	np := str(r.body["id"])
	// The NSD names a VNFD that no onboarded function package carries.
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content/validate", tnbNetworkZip(t, tnbTestVNFD), "application/zip"), 400, "ValidationException")
}

func TestTNBRefusesPackagesTheTemplatesDoNotAllow(t *testing.T) {
	h := tnbHarness(t)
	r := h.tnbJSON("us-east-1", "POST", "/sol/vnfpkgm/v1/vnf_packages", map[string]any{})
	fp := str(r.body["id"])
	vnfd := tnbVNFDText(tnbTestVNFD)
	cases := map[string][]byte{
		"not zip":          []byte("not a zip"),
		"empty":            {},
		"no descriptor":    tnbZip(t, map[string]string{"README": "x"}),
		"two yaml":         tnbZip(t, map[string]string{"a.yaml": vnfd, "b.yaml": vnfd, "vnf-helm/x": "y"}),
		"bad meta":         tnbZip(t, map[string]string{"TOSCA-Metadata/TOSCA.meta": "Other: x\n", "a.yaml": vnfd}),
		"meta missing":     tnbZip(t, map[string]string{"TOSCA-Metadata/TOSCA.meta": "Entry-Definitions: missing.yaml\n", "a.yaml": vnfd}),
		"escaping path":    tnbZip(t, map[string]string{"../x.yaml": vnfd}),
		"bad yaml":         tnbZip(t, map[string]string{"a.yaml": "a: [", "vnf-helm/x": "y"}),
		"two documents":    tnbZip(t, map[string]string{"a.yaml": vnfd + "---\na: 1\n", "vnf-helm/x": "y"}),
		"not mapping":      tnbZip(t, map[string]string{"a.yaml": "- 1\n", "vnf-helm/x": "y"}),
		"wrong version":    tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, "tnb_simple_yaml_1_0", "tosca_simple_yaml_1_3", 1), "vnf-helm/x": "y"}),
		"upper uuid":       tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, tnbTestVNFD, strings.ToUpper(tnbTestVNFD), 1), "vnf-helm/x": "y"}),
		"bad semver":       tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, `"1.0.0"`, `"1.0"`, 1), "vnf-helm/x": "y"}),
		"no provider":      tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, `provider: "Operator"`, ``, 1), "vnf-helm/x": "y"}),
		"control name":     tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, `"Test VNF"`, `"Test\u0000VNF"`, 1), "vnf-helm/x": "y"}),
		"missing helm dir": tnbZip(t, map[string]string{"a.yaml": vnfd}),
		"helm ref":         tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, "helm: SampleHelm", "helm: Nothing", 1), "vnf-helm/x": "y"}),
		"foreign node":     tnbZip(t, map[string]string{"a.yaml": vnfd + "    Extra:\n      type: tosca.nodes.AWS.NS\n", "vnf-helm/x": "y"}),
		"two vnfs":         tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, "    SampleHelm:", "    Other:\n      type: tosca.nodes.AWS.VNF\n    SampleHelm:", 1), "vnf-helm/x": "y"}),
		"untyped node":     tnbZip(t, map[string]string{"a.yaml": vnfd + "    Extra: {}\n", "vnf-helm/x": "y"}),
	}
	before := tnbRows(t, h)
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/package_content", data, "application/zip"), 400, "ValidationException")
		})
	}
	if after := tnbRows(t, h); after != before {
		t.Fatal("a refused upload changed state")
	}
	// The VNFD in a TOSCA.meta Entry-Definitions file is accepted with ./ paths.
	ok := tnbZip(t, map[string]string{"TOSCA-Metadata/TOSCA.meta": "Entry-Definitions: ./Definitions/v.yaml\n", "Definitions/v.yaml": vnfd, "vnf-helm/templates/a.yaml": "x: 1\n", "other.yml": "a: 1\n"})
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/package_content", ok, "application/zip"), 202, "")

	// NSD rules.
	r = h.tnbJSON("us-east-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{})
	np := str(r.body["id"])
	nsd := tnbNSDText(tnbTestVNFD)
	for name, text := range map[string]string{
		"unknown node":   nsd + "    Bad:\n      type: tosca.nodes.AWS.Compute.Lambda\n",
		"no ns":          strings.Replace(nsd, "tosca.nodes.AWS.NS", "tosca.nodes.AWS.Networking.Subnet", 1),
		"vnfd uuid":      strings.Replace(nsd, `descriptor_id: "`+tnbTestVNFD+`"`, `descriptor_id: "x"`, 1),
		"no namespace":   strings.Replace(nsd, `namespace: "core"`, ``, 1),
		"repeated vnfd":  strings.Replace(nsd, "topology_template:", "  - descriptor_id: \""+tnbTestVNFD+"\"\n    namespace: \"b\"\ntopology_template:", 1),
		"vnfds not list": strings.Replace(nsd, "vnfds:\n  - descriptor_id", "vnfds:\n  key: 1\n  other_id", 1),
		"inputs list":    strings.Replace(nsd, "  inputs:\n    cidr_block:", "  inputs:\n  - cidr_block:", 1),
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content", tnbZip(t, map[string]string{"nsd.yaml": text}), "application/zip"), 400, "ValidationException")
		})
	}
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content", tnbNetworkZip(t, tnbTestVNFD), "application/zip"), 200, "")
	// A second function package cannot carry the same VNFD.
	r = h.tnbJSON("us-east-1", "POST", "/sol/vnfpkgm/v1/vnf_packages", map[string]any{})
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+str(r.body["id"])+"/package_content", tnbFunctionZip(t, tnbTestVNFD), "application/zip"), 400, "ValidationException")
}

func TestTNBEnablesOnlyOnboardedPackagesAndKeepsOldRowsUsable(t *testing.T) {
	h := tnbHarness(t)
	// A function package exactly as the previous release stored it.
	arn := "arn:aws:tnb:us-east-1:000000000000:function-package/fp-0123456789abcdef0"
	inject(t, h.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('tnb','us-east-1','functionPackage','','fp-0123456789abcdef0','','`+arn+`','{"arn":"`+arn+`","id":"fp-0123456789abcdef0","metadata":{"createdAt":"2026-11-01T00:00:00Z","lastModified":"2026-11-01T00:00:00Z"},"onboardingState":"CREATED","operationalState":"DISABLED","usageState":"NOT_IN_USE"}','{"team":"a"}',3,1)`)
	expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/vnfpkgm/v1/vnf_packages/fp-0123456789abcdef0", map[string]any{"operationalState": "ENABLED"}), 400, "ValidationException")
	expect(t, h.tnbRaw("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/fp-0123456789abcdef0/vnfd", nil, ""), 400, "ValidationException")
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/fp-0123456789abcdef0/package_content", tnbFunctionZip(t, tnbTestVNFD), "application/zip"), 202, "")
	expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/vnfpkgm/v1/vnf_packages/fp-0123456789abcdef0", map[string]any{"operationalState": "ENABLED"}), 200, "")
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/vnfpkgm/v1/vnf_packages/fp-0123456789abcdef0", nil), 400, "ValidationException")
	expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/vnfpkgm/v1/vnf_packages/fp-0123456789abcdef0", map[string]any{"operationalState": "DISABLED"}), 200, "")
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/vnfpkgm/v1/vnf_packages/fp-0123456789abcdef0", nil), 204, "")
	np := h.tnbJSON("us-east-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{})
	expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/nsd/v1/ns_descriptors/"+str(np.body["id"]), map[string]any{"nsdOperationalState": "ENABLED"}), 400, "ValidationException")
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nsd/v1/ns_descriptors/"+str(np.body["id"]), nil), 204, "")
}

func TestTNBNetworkInstancesLifecycle(t *testing.T) {
	h := tnbHarness(t)
	h.tnbFunction(t, tnbTestVNFD)
	disabled := h.tnbNetwork(t, tnbTestVNFD, false)
	expect(t, h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": disabled, "nsName": "core"}), 400, "ValidationException")
	expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/nsd/v1/ns_descriptors/"+disabled, map[string]any{"nsdOperationalState": "ENABLED"}), 200, "")
	created := h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": disabled, "nsName": "core", "nsDescription": "5G core",
		"tags": map[string]any{"env": "lab"}})
	expect(t, created, 201, "")
	id := str(created.body["id"])
	if !strings.HasPrefix(id, "ni-") || len(id) != 20 || created.body["arn"] != "arn:aws:tnb:us-east-1:000000000000:network-instance/"+id ||
		created.body["nsInstanceName"] != "core" || created.body["nsdInfoId"] != disabled || fmt.Sprint(created.body["tags"]) != "map[env:lab]" {
		t.Fatalf("create %s", created.raw)
	}
	got := h.tnbJSON("us-east-1", "GET", "/sol/nslcm/v1/ns_instances/"+id, nil)
	g := got.body
	if g["nsState"] != "NOT_INSTANTIATED" || g["nsInstanceDescription"] != "5G core" || g["nsdId"] != tnbTestNSD || g["lcmOpInfo"] != nil ||
		fmt.Sprint(g["metadata"].(map[string]any)["createdAt"]) != "2026-11-06T12:00:00.345Z" {
		t.Fatalf("get %s", got.raw)
	}
	if r := h.tnbJSON("us-east-1", "GET", "/sol/nsd/v1/ns_descriptors/"+disabled, nil); r.body["nsdUsageState"] != "IN_USE" {
		t.Fatalf("package usage %s", r.raw)
	}
	expect(t, h.tnbJSON("us-east-1", "PATCH", "/sol/nsd/v1/ns_descriptors/"+disabled, map[string]any{"nsdOperationalState": "DISABLED"}), 200, "")
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nsd/v1/ns_descriptors/"+disabled, nil), 400, "ValidationException")
	list := h.tnbJSON("us-east-1", "GET", "/sol/nslcm/v1/ns_instances", nil)
	if items := list.body["networkInstances"].([]any); len(items) != 1 || items[0].(map[string]any)["nsState"] != "NOT_INSTANTIATED" {
		t.Fatalf("list %s", list.raw)
	}
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nslcm/v1/ns_instances/"+id, nil), 204, "")
	expect(t, h.tnbJSON("us-east-1", "GET", "/sol/nslcm/v1/ns_instances/"+id, nil), 404, "ResourceNotFoundException")
	if r := h.tnbJSON("us-east-1", "GET", "/sol/nsd/v1/ns_descriptors/"+disabled, nil); r.body["nsdUsageState"] != "NOT_IN_USE" {
		t.Fatalf("package usage after delete %s", r.raw)
	}
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nsd/v1/ns_descriptors/"+disabled, nil), 204, "")
	// A stored instance that is not NOT_INSTANTIATED cannot be deleted.
	other := h.tnbNetwork(t, tnbTestVNFD, true)
	r := h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": other, "nsName": "edge"})
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET document=json_set(document,'$.nsState','INSTANTIATED') WHERE id=?`, str(r.body["id"])); err != nil {
		t.Fatal(err)
	}
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nslcm/v1/ns_instances/"+str(r.body["id"]), nil), 400, "ValidationException")
}

func TestTNBInputsAndTagsAreChecked(t *testing.T) {
	h := tnbHarness(t)
	h.tnbFunction(t, tnbTestVNFD)
	np := h.tnbNetwork(t, tnbTestVNFD, true)
	before := tnbRows(t, h)
	for name, input := range map[string]map[string]any{
		"aws tag":       {"nsdInfoId": np, "nsName": "a", "tags": map[string]any{"aws:x": "v"}},
		"long tag":      {"nsdInfoId": np, "nsName": "a", "tags": map[string]any{strings.Repeat("k", 129): "v"}},
		"control tag":   {"nsdInfoId": np, "nsName": "a", "tags": map[string]any{"k": "a\x00b"}},
		"control name":  {"nsdInfoId": np, "nsName": "a\x01"},
		"control descr": {"nsdInfoId": np, "nsName": "a", "nsDescription": "x\ny"},
	} {
		t.Run(name, func(t *testing.T) {
			expect(t, h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", input), 400, "ValidationException")
		})
	}
	expect(t, h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": "np-00000000000000000", "nsName": "a"}), 404, "ResourceNotFoundException")
	expect(t, h.tnbJSON("us-east-1", "POST", "/sol/vnfpkgm/v1/vnf_packages", map[string]any{"tags": map[string]any{"aws:k": "v"}}), 400, "ValidationException")
	if after := tnbRows(t, h); after != before {
		t.Fatal("refused requests changed state")
	}
	// A key written before the check existed can still be removed.
	pkg := h.tnbJSON("us-east-1", "GET", "/sol/nsd/v1/ns_descriptors/"+np, nil)
	if _, err := h.db.Exec(`UPDATE aws_catalog_resources SET tags='{"aws:old":"v"}' WHERE id=?`, np); err != nil {
		t.Fatal(err)
	}
	b := h.binding(tnbModel)
	req := httptest.NewRequest("DELETE", "/tags/"+url.PathEscape(str(pkg.body["arn"]))+"?tagKeys=aws%3Aold", nil)
	sign(req, b.signingName(), "us-east-1")
	expect(t, h.do(req), 200, "")
	expect(t, h.tnbJSON("us-east-1", "POST", "/tags/"+url.PathEscape(str(pkg.body["arn"])), map[string]any{"tags": map[string]any{"aws:new": "v"}}), 400, "ValidationException")
}

func TestTNBAuthorizationRegionsRestartAndQuota(t *testing.T) {
	h := tnbHarness(t)
	fp := h.tnbFunction(t, tnbTestVNFD)
	np := h.tnbNetwork(t, tnbTestVNFD, true)
	before := tnbRows(t, h)
	for _, deny := range []string{"tnb:PutSolFunctionPackageContent", "tnb:GetSolFunctionPackageDescriptor", "tnb:DeleteSolFunctionPackage",
		"tnb:CreateSolNetworkInstance arn:aws:tnb:us-east-1:000000000000:network-package/" + np} {
		h.policy.deny = map[string]bool{deny: true}
		var r reply
		switch {
		case strings.HasPrefix(deny, "tnb:Put"):
			r2 := h.tnbJSON("us-east-1", "POST", "/sol/vnfpkgm/v1/vnf_packages", map[string]any{})
			h.policy.deny = map[string]bool{deny: true}
			r = h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+str(r2.body["id"])+"/package_content", tnbFunctionZip(t, "11111111-2222-3333-4444-555555555555"), "application/zip")
			before = tnbRows(t, h)
		case strings.HasPrefix(deny, "tnb:GetSol"):
			r = h.tnbRaw("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/vnfd", nil, "")
		case strings.HasPrefix(deny, "tnb:Delete"):
			r = h.tnbJSON("us-east-1", "DELETE", "/sol/vnfpkgm/v1/vnf_packages/fp-00000000000000000", nil)
		default:
			r = h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": np, "nsName": "x"})
		}
		expect(t, r, 403, "AccessDeniedException")
		if after := tnbRows(t, h); after != before {
			t.Fatalf("denied %s changed state", deny)
		}
	}
	h.policy.deny = map[string]bool{}
	h.policy.calls = nil
	created := h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": np, "nsName": "x"})
	expect(t, created, 201, "")
	calls := strings.Join(h.policy.calls, "\n")
	if !strings.Contains(calls, "tnb:CreateSolNetworkInstance arn:aws:tnb:us-east-1:000000000000:network-instance/"+str(created.body["id"])) ||
		!strings.Contains(calls, "tnb:CreateSolNetworkInstance arn:aws:tnb:us-east-1:000000000000:network-package/"+np) {
		t.Fatalf("calls %s", calls)
	}
	// Another Region sees nothing and cannot use this Region's packages.
	expect(t, h.tnbJSON("ap-northeast-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp, nil), 404, "ResourceNotFoundException")
	expect(t, h.tnbJSON("ap-northeast-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": np, "nsName": "x"}), 404, "ResourceNotFoundException")
	if r := h.tnbJSON("ap-northeast-1", "GET", "/sol/nslcm/v1/ns_instances", nil); len(r.body["networkInstances"].([]any)) != 0 {
		t.Fatalf("instances leak %s", r.raw)
	}
	other := h.tnbJSON("ap-northeast-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{})
	expect(t, h.tnbRaw("ap-northeast-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+str(other.body["id"])+"/nsd_content", tnbNetworkZip(t, tnbTestVNFD), "application/zip"), 400, "ValidationException")
	// Restart keeps everything.
	before = tnbRows(t, h)
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{telcoNetworkBuilder})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if after := tnbRows(t, h); after != before {
		t.Fatal("restart changed rows")
	}
	if r := h.tnbRaw("us-east-1", "GET", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd", nil, ""); r.status != 200 || !strings.Contains(r.raw, tnbTestNSD) {
		t.Fatalf("after restart %s", r.raw)
	}
	// The documented quota of 800 network instances per Region.
	tx, _ := h.db.Begin()
	for i := 0; i < tnbNetworkInstances-1; i++ {
		id := fmt.Sprintf("ni-%017x", i+1)
		arn := "arn:aws:tnb:us-east-1:000000000000:network-instance/" + id
		if err := insertRow(tx, row{Service: tnbModel, Region: "us-east-1", Kind: tnbInstanceKind, ID: id, ARN: arn, Document: map[string]any{"id": id, "nsdInfoId": np, "nsState": "NOT_INSTANTIATED"}, Tags: map[string]string{}, Seq: int64(500000 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	_ = tx.Commit()
	expect(t, h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": np, "nsName": "full"}), 402, "ServiceQuotaExceededException")
	if r := h.tnbJSON("us-east-1", "GET", "/sol/nslcm/v1/ns_instances?max_results=100", nil); len(r.body["networkInstances"].([]any)) != 100 || str(r.body["nextToken"]) == "" {
		t.Fatalf("page %d %v", len(r.body["networkInstances"].([]any)), r.body["nextToken"])
	}
	// The documented quota of 40 network packages per Region; ap-northeast-1 holds one.
	for i := 1; i < tnbNetworkPackages; i++ {
		expect(t, h.tnbJSON("ap-northeast-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{}), 201, "")
	}
	expect(t, h.tnbJSON("ap-northeast-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{}), 402, "ServiceQuotaExceededException")
}

func TestTNBConcurrentInstanceCreationHasNo500(t *testing.T) {
	h := tnbHarness(t)
	h.tnbFunction(t, tnbTestVNFD)
	np := h.tnbNetwork(t, tnbTestVNFD, true)
	var wg sync.WaitGroup
	statuses := make(chan int, 30)
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses <- h.tnbJSON("us-east-1", "POST", "/sol/nslcm/v1/ns_instances", map[string]any{"nsdInfoId": np, "nsName": fmt.Sprintf("n%d", i)}).status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 201 && status != 400 {
			t.Fatalf("status %d", status)
		}
	}
}

// TestTNBNetworkOperationsEndAsFailed records an instantiation, an update and
// a termination: each has FAILED, because nothing is deployed, and the network
// instance stays NOT_INSTANTIATED.
func TestTNBNetworkOperationsEndAsFailed(t *testing.T) {
	h := tnbHarness(t)
	h.tnbFunction(t, tnbTestVNFD)
	np := h.tnbNetwork(t, tnbTestVNFD, true)
	disabled := h.tnbNetwork(t, tnbTestVNFD, false)
	const instances, operations = "/sol/nslcm/v1/ns_instances", "/sol/nslcm/v1/ns_lcm_op_occs"
	call := func(method, path string, input any) reply { return h.tnbJSON("us-east-1", method, path, input) }
	ni := str(call("POST", instances, map[string]any{"nsdInfoId": np, "nsName": "core"}).body["id"])
	other := str(call("POST", instances, map[string]any{"nsdInfoId": np, "nsName": "edge"}).body["id"])
	expect(t, call("POST", instances+"/"+other+"/terminate", map[string]any{}), 201, "")

	created := h.now
	h.now = h.now.Add(time.Minute)
	var last string
	for _, step := range []struct {
		path, operation, updateType, metadata string
		input                                 map[string]any
	}{
		{"/instantiate", "INSTANTIATE", "<nil>", "map[instantiateMetadata:map[additionalParamsForNs:map[cidr:10.0.0.0/24] nsdInfoId:" + np + "]]",
			map[string]any{"additionalParamsForNs": map[string]any{"cidr": "10.0.0.0/24"}, "tags": map[string]any{"env": "lab"}}},
		{"/update", "UPDATE", "UPDATE_NS", "map[updateNsMetadata:map[nsdInfoId:" + np + "]]",
			map[string]any{"updateType": "UPDATE_NS", "updateNs": map[string]any{"nsdInfoId": np}}},
		{"/terminate", "TERMINATE", "<nil>", "map[]", map[string]any{}},
	} {
		started := call("POST", instances+"/"+ni+step.path, step.input)
		expect(t, started, 201, "")
		last = str(started.body["nsLcmOpOccId"])
		got := call("GET", operations+"/"+last, nil)
		problem, _ := got.body["error"].(map[string]any)
		metadata, _ := got.body["metadata"].(map[string]any)
		if metadata["createdAt"] != "2026-11-06T12:01:00.345Z" || metadata["lastModified"] != metadata["createdAt"] {
			t.Fatalf("%s times %s", step.path, got.raw)
		}
		delete(metadata, "createdAt")
		delete(metadata, "lastModified")
		if got.body["arn"] != "arn:aws:tnb:us-east-1:000000000000:network-operation/"+last || got.body["nsInstanceId"] != ni ||
			got.body["operationState"] != "FAILED" || got.body["lcmOperationType"] != step.operation || fmt.Sprint(got.body["updateType"]) != step.updateType ||
			fmt.Sprint(got.body["tasks"]) != "[]" || !strings.Contains(str(problem["detail"]), "the simulator deploys no infrastructure") ||
			fmt.Sprint(metadata) != step.metadata || (step.input["tags"] != nil) != (fmt.Sprint(got.body["tags"]) == "map[env:lab]") {
			t.Fatalf("%s operation %s", step.path, got.raw)
		}
		instance := call("GET", instances+"/"+ni, nil)
		times, _ := instance.body["metadata"].(map[string]any)
		if instance.body["nsState"] != "NOT_INSTANTIATED" || fmt.Sprint(instance.body["lcmOpInfo"]) != "map[nsLcmOpOccId:"+last+"]" ||
			times["createdAt"] != tnbTime(created) || times["lastModified"] != "2026-11-06T12:01:00.345Z" {
			t.Fatalf("%s instance %s", step.path, instance.raw)
		}
	}
	listed := func(query string) []any { return call("GET", operations+query, nil).body["networkOperations"].([]any) }
	mine := listed("?nsInstanceId=" + ni)
	if len(mine) != 3 || len(listed("")) != 4 || mine[1].(map[string]any)["metadata"].(map[string]any)["nsdInfoId"] != np ||
		mine[1].(map[string]any)["updateType"] != "UPDATE_NS" || mine[1].(map[string]any)["error"] == nil {
		t.Fatalf("list %v", mine)
	}

	// Refusals write nothing: an ended operation, a dry run, a function
	// instance that no deployment created, and inputs the update type excludes.
	before := tnbRows(t, h)
	expect(t, call("POST", operations+"/"+last+"/cancel", nil), 400, "ValidationException")
	expect(t, call("POST", operations+"/no-00000000000000000/cancel", nil), 404, "ResourceNotFoundException")
	expect(t, call("POST", instances+"/"+ni+"/instantiate?dry_run=true", map[string]any{}), 400, "DryRunOperation")
	expect(t, call("POST", instances+"/ni-00000000000000000/terminate", map[string]any{}), 404, "ResourceNotFoundException")
	modify := map[string]any{"vnfInstanceId": "fi-00000000000000000", "vnfConfigurableProperties": map[string]any{}}
	for _, refused := range []struct {
		input  map[string]any
		status int
		code   string
	}{
		{map[string]any{"updateType": "MODIFY_VNF_INFORMATION", "modifyVnfInfoData": modify}, 404, "ResourceNotFoundException"},
		{map[string]any{"updateType": "UPDATE_NS"}, 400, "ValidationException"},
		{map[string]any{"updateType": "UPDATE_NS", "updateNs": map[string]any{"nsdInfoId": np}, "modifyVnfInfoData": modify}, 400, "ValidationException"},
		{map[string]any{"updateType": "UPDATE_NS", "updateNs": map[string]any{"nsdInfoId": disabled}}, 400, "ValidationException"},
		{map[string]any{"updateType": "UPDATE_NS", "updateNs": map[string]any{"nsdInfoId": "np-00000000000000000"}}, 404, "ResourceNotFoundException"},
	} {
		expect(t, call("POST", instances+"/"+ni+"/update", refused.input), refused.status, refused.code)
	}
	for _, denied := range []struct{ action, path, resource string }{
		{"InstantiateSolNetworkInstance", instances + "/" + ni + "/instantiate", "network-instance/" + ni},
		{"CancelSolNetworkOperation", operations + "/" + last + "/cancel", "network-operation/" + last},
	} {
		h.policy.deny = map[string]bool{"tnb:" + denied.action + " arn:aws:tnb:us-east-1:000000000000:" + denied.resource: true}
		expect(t, call("POST", denied.path, map[string]any{}), 403, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{"tnb:InstantiateSolNetworkInstance arn:aws:tnb:us-east-1:000000000000:network-instance/" + ni: true}
	expect(t, call("POST", instances+"/"+ni+"/instantiate?dry_run=true", map[string]any{}), 400, "UnauthorizedOperation")
	h.policy.deny = nil
	if after := tnbRows(t, h); after != before {
		t.Fatal("a refused request changed state")
	}
	// Records leave with their network instance; those of another one stay.
	expect(t, call("DELETE", instances+"/"+ni, nil), 204, "")
	expect(t, call("GET", operations+"/"+last, nil), 404, "ResourceNotFoundException")
	if left := listed(""); len(left) != 1 || left[0].(map[string]any)["nsInstanceId"] != other {
		t.Fatalf("operations after delete %v", left)
	}
}

func TestTNBUnboundOperationsAnswer501(t *testing.T) {
	h := tnbHarness(t)
	expect(t, h.tnbJSON("us-east-1", "GET", "/sol/vnflcm/v1/vnf_instances", nil), 501, "UnknownOperationException")
	expect(t, h.tnbJSON("us-east-1", "GET", "/sol/vnflcm/v1/vnf_instances/fi-00000000000000000", nil), 501, "UnknownOperationException")
}

func TestTNBMoreDescriptorRulesAndSharedFunctionPackages(t *testing.T) {
	h := tnbHarness(t)
	r := h.tnbJSON("us-east-1", "POST", "/sol/vnfpkgm/v1/vnf_packages", map[string]any{})
	fp := str(r.body["id"])
	vnfd := tnbVNFDText(tnbTestVNFD)
	many := map[string]string{"a.yaml": vnfd}
	for i := 0; i <= tnbArchiveEntries; i++ {
		many[fmt.Sprintf("vnf-helm/f%04d", i)] = "x"
	}
	cases := map[string][]byte{
		"too many entries": tnbZip(t, many),
		"large descriptor": tnbZip(t, map[string]string{"a.yaml": vnfd + "# " + strings.Repeat("x", tnbDescriptorBytes)}),
		"not utf8":         tnbZip(t, map[string]string{"a.yaml": vnfd + "# \xff\n"}),
		"no topology":      tnbZip(t, map[string]string{"a.yaml": "tosca_definitions_version: tnb_simple_yaml_1_0\n"}),
		"no templates":     tnbZip(t, map[string]string{"a.yaml": "tosca_definitions_version: tnb_simple_yaml_1_0\ntopology_template: {}\n"}),
		"input scalar":     tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, "    replicas:\n      type: String\n      default: 2\n", "    replicas: 2\n", 1)}),
		"no properties":    tnbZip(t, map[string]string{"a.yaml": strings.Replace(vnfd, "      properties:\n        descriptor_id", "      props:\n        descriptor_id", 1), "vnf-helm/x": "y"}),
		"helm only":        tnbZip(t, map[string]string{"a.yaml": "tosca_definitions_version: tnb_simple_yaml_1_0\ntopology_template:\n  node_templates:\n    H:\n      type: tosca.nodes.AWS.Artifacts.Helm\n      properties:\n        implementation: ./vnf-helm\n", "vnf-helm/x": "y"}),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/package_content", data, "application/zip"), 400, "ValidationException")
		})
	}
	// An explicit directory entry for the Helm chart is accepted.
	withDir := tnbZip(t, map[string]string{"a.yaml": vnfd, "vnf-helm/": ""})
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/vnfpkgm/v1/vnf_packages/"+fp+"/package_content", withDir, "application/zip"), 202, "")

	r = h.tnbJSON("us-east-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{})
	np := str(r.body["id"])
	nsd := tnbNSDText(tnbTestVNFD)
	twoNS := strings.Replace(nsd, "    SampleVPC:", "    Second:\n      type: tosca.nodes.AWS.NS\n      properties: {}\n    SampleVPC:", 1)
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content", tnbZip(t, map[string]string{"n.yaml": twoNS}), "application/zip"), 400, "ValidationException")
	scalarVnfds := strings.Replace(nsd, "vnfds:\n  - descriptor_id: \""+tnbTestVNFD+"\"\n    namespace: \"core\"\n", "vnfds: none\n", 1)
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content", tnbZip(t, map[string]string{"n.yaml": scalarVnfds}), "application/zip"), 400, "ValidationException")
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content", tnbZip(t, map[string]string{"n.yaml": "a: ["}), "application/zip"), 400, "ValidationException")
	v := h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content/validate", tnbNetworkZip(t, tnbTestVNFD), "application/zip")
	expect(t, v, 200, "")
	if fmt.Sprint(v.body["vnfPkgIds"]) != "["+fp+"]" || v.body["nsdId"] != tnbTestNSD || fmt.Sprint(v.body["metadata"]) != "map[nsd:map[overrides:[map[defaultValue:10.0.0.0/24 name:cidr_block]]]]" {
		t.Fatalf("validate %s", v.raw)
	}
	expect(t, h.tnbRaw("us-east-1", "GET", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content", nil, ""), 400, "ValidationException")
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content", tnbNetworkZip(t, tnbTestVNFD), "application/zip"), 200, "")
	content := h.tnbRaw("us-east-1", "GET", "/sol/nsd/v1/ns_descriptors/"+np+"/nsd_content", nil, "")
	if content.status != 200 || content.header.Get("Content-Type") != "application/zip" || !bytes.Equal([]byte(content.raw), tnbNetworkZip(t, tnbTestVNFD)[:0:0]) && !bytes.HasPrefix([]byte(content.raw), []byte("PK")) {
		t.Fatalf("content %d %v", content.status, content.header)
	}
	// A second network package shares the function package: it stays IN_USE until both are gone.
	r = h.tnbJSON("us-east-1", "POST", "/sol/nsd/v1/ns_descriptors", map[string]any{})
	np2 := str(r.body["id"])
	expect(t, h.tnbRaw("us-east-1", "PUT", "/sol/nsd/v1/ns_descriptors/"+np2+"/nsd_content", tnbNetworkZip(t, tnbTestVNFD), "application/zip"), 200, "")
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nsd/v1/ns_descriptors/"+np, nil), 204, "")
	if r := h.tnbJSON("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp, nil); r.body["usageState"] != "IN_USE" {
		t.Fatalf("usage with one network package left %s", r.raw)
	}
	expect(t, h.tnbJSON("us-east-1", "DELETE", "/sol/nsd/v1/ns_descriptors/"+np2, nil), 204, "")
	if r := h.tnbJSON("us-east-1", "GET", "/sol/vnfpkgm/v1/vnf_packages/"+fp, nil); r.body["usageState"] != "NOT_IN_USE" {
		t.Fatalf("usage with none left %s", r.raw)
	}
}

// TestTNBStorageFaultsAreAtomicAndRecoverable fails each storage operation of
// every TNB write in turn: a failed write leaves every table unchanged and a
// retry succeeds.
func TestTNBStorageFaultsAreAtomicAndRecoverable(t *testing.T) {
	type fixture struct{ fp, np, ni, free string }
	steps := []struct {
		name, method string
		path         func(f fixture) string
		body         func(t *testing.T) []byte
		contentType  string
		write        bool
	}{
		{"PutSolFunctionPackageContent", "PUT", func(f fixture) string { return "/sol/vnfpkgm/v1/vnf_packages/" + f.free + "/package_content" },
			func(t *testing.T) []byte { return tnbFunctionZip(t, "11111111-2222-3333-4444-555555555555") }, "application/zip", true},
		{"DeleteSolNetworkPackage", "DELETE", func(f fixture) string { return "/sol/nsd/v1/ns_descriptors/" + f.np }, nil, "", true},
		{"CreateSolNetworkInstance", "POST", func(f fixture) string { return "/sol/nslcm/v1/ns_instances" },
			func(t *testing.T) []byte { return nil }, "application/json", true},
		{"DeleteSolNetworkInstance", "DELETE", func(f fixture) string { return "/sol/nslcm/v1/ns_instances/" + f.ni }, nil, "", true},
		{"GetSolNetworkPackageDescriptor", "GET", func(f fixture) string { return "/sol/nsd/v1/ns_descriptors/" + f.np + "/nsd" }, nil, "", false},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}, []*Service{telcoNetworkBuilder})
				if err != nil {
					t.Fatal(err)
				}
				b := e.bindings[0]
				send := func(ctx context.Context, method, path string, body []byte, contentType string) (map[string]any, error) {
					req := httptest.NewRequest(method, path, bytes.NewReader(body)).WithContext(ctx)
					if contentType != "" {
						req.Header.Set("Content-Type", contentType)
					}
					if strings.HasSuffix(path, "/nsd") {
						req.Header.Set("Accept", "text/plain")
					}
					sign(req, b.signingName(), "us-east-1")
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					if w.Code >= 400 {
						return nil, fmt.Errorf("%d %s", w.Code, w.Body.String())
					}
					out := map[string]any{}
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					return out, nil
				}
				must := func(method, path string, body []byte, contentType string) map[string]any {
					out, err := send(context.Background(), method, path, body, contentType)
					if err != nil {
						t.Fatal(method, path, err)
					}
					return out
				}
				var f fixture
				f.fp = must("POST", "/sol/vnfpkgm/v1/vnf_packages", []byte("{}"), "application/json")["id"].(string)
				must("PUT", "/sol/vnfpkgm/v1/vnf_packages/"+f.fp+"/package_content", tnbFunctionZip(t, tnbTestVNFD), "application/zip")
				f.np = must("POST", "/sol/nsd/v1/ns_descriptors", []byte("{}"), "application/json")["id"].(string)
				must("PUT", "/sol/nsd/v1/ns_descriptors/"+f.np+"/nsd_content", tnbNetworkZip(t, tnbTestVNFD), "application/zip")
				enabled := must("POST", "/sol/nsd/v1/ns_descriptors", []byte("{}"), "application/json")["id"].(string)
				must("PUT", "/sol/nsd/v1/ns_descriptors/"+enabled+"/nsd_content", tnbNetworkZip(t, tnbTestVNFD), "application/zip")
				must("PATCH", "/sol/nsd/v1/ns_descriptors/"+enabled, []byte(`{"nsdOperationalState":"ENABLED"}`), "application/json")
				f.ni = must("POST", "/sol/nslcm/v1/ns_instances", []byte(`{"nsdInfoId":"`+enabled+`","nsName":"base"}`), "application/json")["id"].(string)
				f.free = must("POST", "/sol/vnfpkgm/v1/vnf_packages", []byte("{}"), "application/json")["id"].(string)
				var body []byte
				if s.name == "CreateSolNetworkInstance" {
					body = []byte(`{"nsdInfoId":"` + enabled + `","nsName":"new"}`)
				} else if s.body != nil {
					body = s.body(t)
				}
				return func(ctx context.Context) error {
					_, err := send(ctx, s.method, s.path(f), body, s.contentType)
					return err
				}
			}
			mode := faultReported
			if s.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, setup)
			if s.write {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
}
