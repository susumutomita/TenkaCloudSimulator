package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"strings"
	"sync"

	"github.com/sacloud/sacloud-sdk-go/api/iaas"
	"github.com/sacloud/sacloud-sdk-go/api/iaas/search"
	"github.com/sacloud/sacloud-sdk-go/api/iaas/types"
	"github.com/sacloud/sacloud-sdk-go/common/saclient"
)

const zone = "is1a"

// networkRoute keeps the network calls inside the IaaS resources that they are about.
func networkRoute(req *http.Request) bool {
	const base = "/cloud/zone/is1a/api/cloud/1.1/"
	tail, ok := strings.CutPrefix(req.URL.Path, base)
	kind, _, _ := strings.Cut(tail, "/")
	switch kind {
	case "switch", "interface", "packetfilter", "bridge", "note", "icon", "sshkey", "server", "disk":
		return ok && req.URL.User == nil && req.URL.Fragment == "" && req.URL.EscapedPath() == req.URL.Path
	}
	if req.Method == http.MethodGet {
		for _, path := range []string{"zone", "region", "product/disk", "product/server"} {
			if serverMetadataRoute(req, base+path) {
				return true
			}
		}
	}
	return false
}

func status(err error, code int) bool {
	var apiError iaas.APIError
	return errors.As(err, &apiError) && apiError.ResponseCode() == code
}

func named(name string) *iaas.FindCondition {
	return &iaas.FindCondition{Filter: search.Filter{search.Key("Name"): search.ExactMatch(name)}}
}

func directory(ctx context.Context, c iaas.APICaller) (*iaas.DiskPlan, *iaas.ServerPlan) {
	zones, regions := iaas.NewZoneOp(c), iaas.NewRegionOp(c)
	all, err := zones.Find(ctx, nil)
	require(err == nil && all.Total == len(types.ZoneIDs) && len(all.Zones) == all.Total, "zone list")
	seen := map[string]bool{}
	for _, z := range all.Zones {
		id, known := types.ZoneIDs[z.Name]
		require(known && !seen[z.Name] && id == z.ID && z.IsDummy == (id == types.ZoneTk1vID), "zone identity")
		seen[z.Name] = true
	}
	page, err := zones.Find(ctx, &iaas.FindCondition{
		Filter: search.Filter{search.Key("Name"): search.PartialMatch("is1")},
		Sort:   search.SortKeys{search.SortKeyDesc("Name")}, From: 2, Count: 1,
	})
	require(err == nil && page.Total == 3 && page.From == 2 && page.Count == 1 && len(page.Zones) == 1 && page.Zones[0].ID == types.ZoneIs1aID, "zone search and page")
	local, err := zones.Read(ctx, types.ZoneIs1aID)
	require(err == nil && local.ID == types.ZoneIs1aID && local.Name == zone && local.Region != nil && local.Region.ID == 310, "zone read")
	_, err = zones.Read(ctx, 999)
	require(status(err, 404), "missing zone")

	rs, err := regions.Find(ctx, named("石狩"))
	require(err == nil && rs.Total == 1 && len(rs.Regions) == 1 && rs.Regions[0].ID == local.Region.ID, "region list")
	region, err := regions.Read(ctx, local.Region.ID)
	require(err == nil && region.ID == 310 && region.Name == "石狩" && region.Name == rs.Regions[0].Name, "region read")
	_, err = regions.Read(ctx, 999)
	require(status(err, 404), "missing region")

	disks := iaas.NewDiskPlanOp(c)
	ds, err := disks.Find(ctx, zone, nil)
	require(err == nil && ds.Total == 1 && len(ds.DiskPlans) == 1 && ds.DiskPlans[0].ID == types.DiskPlans.SSD, "disk plan list")
	disk, err := disks.Read(ctx, zone, ds.DiskPlans[0].ID)
	require(err == nil && disk.ID == types.DiskPlans.SSD && disk.Availability == "" && len(disk.Size) == 1 && disk.Size[0].SizeMB == 20480 && disk.Size[0].Availability == "", "disk plan read")
	_, err = disks.Read(ctx, zone, 999)
	require(status(err, 404), "missing disk plan")

	servers := iaas.NewServerPlanOp(c)
	ss, err := servers.Find(ctx, zone, nil)
	require(err == nil && ss.Total == 1 && len(ss.ServerPlans) == 1 && ss.ServerPlans[0].ID == 1, "server plan list")
	server, err := servers.Read(ctx, zone, ss.ServerPlans[0].ID)
	require(err == nil && server.ID == 1 && server.CPU == 2 && server.MemoryMB == 4096 && server.Commitment == types.Commitments.Standard && server.Availability == "", "server plan read")
	_, err = servers.Read(ctx, zone, 999)
	require(status(err, 404), "missing server plan")
	return disk, server
}

// network creates a small network, checks every relation and refusal, and leaves
// "kept-switch" with one interface of "kept-server" for networkAfterRestart.
func network(ctx context.Context, client *saclient.Client) {
	c := iaas.NewClientFromSaclient(client)
	diskPlan, serverPlan := directory(ctx, c)
	switches, interfaces, filters := iaas.NewSwitchOp(c), iaas.NewInterfaceOp(c), iaas.NewPacketFilterOp(c)
	bridges, notes, icons, keys := iaas.NewBridgeOp(c), iaas.NewNoteOp(c), iaas.NewIconOp(c), iaas.NewSSHKeyOp(c)
	servers, disks := iaas.NewServerOp(c), iaas.NewDiskOp(c)

	var picture bytes.Buffer
	require(png.Encode(&picture, image.NewNRGBA(image.Rect(0, 0, 8, 8))) == nil, "picture")
	icon, err := icons.Create(ctx, &iaas.IconCreateRequest{Name: "icon", Tags: types.Tags{"art"}, Image: base64.StdEncoding.EncodeToString(picture.Bytes())})
	require(err == nil && icon.ID > 0 && icon.Name == "icon", "icon create")

	kept, err := switches.Create(ctx, zone, &iaas.SwitchCreateRequest{Name: "kept-switch", NetworkMaskLen: 24, DefaultRoute: "192.168.10.1", Description: "lan", Tags: types.Tags{"lan", "prod"}, IconID: icon.ID})
	require(err == nil && kept.ID > 0 && kept.NetworkMaskLen == 24 && kept.DefaultRoute == "192.168.10.1" && len(kept.Tags) == 2 && kept.IconID == icon.ID && kept.ServerCount == 0 && kept.Scope == types.Scopes.User, "switch create")
	other, err := switches.Create(ctx, zone, &iaas.SwitchCreateRequest{Name: "other-switch", Tags: types.Tags{"lan"}})
	require(err == nil, "second switch create")
	other, err = switches.Update(ctx, zone, other.ID, &iaas.SwitchUpdateRequest{Name: "other-switch", Description: "renamed", Tags: types.Tags{"lan", "test"}})
	require(err == nil && other.Description == "renamed", "switch update")

	found, err := switches.Find(ctx, zone, &iaas.FindCondition{Filter: search.Filter{search.Key("Tags.Name"): search.TagsAndEqual("lan", "prod")}})
	require(err == nil && found.Total == 1 && len(found.Switches) == 1 && found.Switches[0].ID == kept.ID, "switch search by tags")
	found, err = switches.Find(ctx, zone, &iaas.FindCondition{Count: 1, From: 1, Sort: search.SortKeys{search.SortKeyDesc("Name")}, Filter: search.Filter{search.Key("Name"): search.PartialMatch("switch")}})
	require(err == nil && found.Total == 2 && found.From == 1 && found.Count == 1 && found.Switches[0].ID == kept.ID, "switch sort and page")

	server, err := servers.Create(ctx, zone, &iaas.ServerCreateRequest{CPU: serverPlan.CPU, MemoryMB: serverPlan.MemoryMB, Name: "kept-server", Tags: types.Tags{"web"}, ConnectedSwitches: []*iaas.ConnectedSwitch{{Scope: types.Scopes.Shared}, {ID: kept.ID}, nil}})
	require(err == nil && len(server.Interfaces) == 3 && server.Interfaces[0].SwitchScope == types.Scopes.Shared && server.Interfaces[1].SwitchID == kept.ID && server.Interfaces[2].SwitchID.IsEmpty() && len(server.Tags) == 1, "server with interfaces")
	require(server.Availability == "" && server.InstanceStatus == "" && server.Interfaces[0].IPAddress == "", "no invented power state or address")
	_, err = servers.Create(ctx, zone, &iaas.ServerCreateRequest{CPU: 2, MemoryMB: 4096, Name: "never", ConnectedSwitches: []*iaas.ConnectedSwitch{{ID: 999}}})
	require(status(err, 400), "server on a missing switch")
	require(status(servers.Boot(ctx, zone, server.ID), 400), "power refusal")

	spare := server.Interfaces[2].ID
	nic, err := interfaces.Create(ctx, zone, &iaas.InterfaceCreateRequest{ServerID: server.ID})
	require(err == nil && nic.ServerID == server.ID && nic.MACAddress != "" && nic.SwitchID.IsEmpty(), "interface create")
	nic, err = interfaces.Update(ctx, zone, nic.ID, &iaas.InterfaceUpdateRequest{UserIPAddress: "192.168.10.9"})
	require(err == nil && nic.UserIPAddress == "192.168.10.9" && nic.IPAddress == "", "interface address memo")
	require(status(interfaces.ConnectToSwitch(ctx, zone, nic.ID, 999), 404), "connect to a missing switch")
	require(interfaces.ConnectToSwitch(ctx, zone, nic.ID, other.ID) == nil, "interface connect")
	require(status(interfaces.ConnectToSharedSegment(ctx, zone, nic.ID), 409), "only the first interface is shared")
	nic, err = interfaces.Read(ctx, zone, nic.ID)
	require(err == nil && nic.SwitchID == other.ID, "interface read")
	require(status(switches.Delete(ctx, zone, other.ID), 409), "switch in use")
	onSwitch, err := switches.GetServers(ctx, zone, other.ID)
	require(err == nil && onSwitch.Total == 1 && onSwitch.Servers[0].ID == server.ID, "servers of a switch")
	_, err = interfaces.Monitor(ctx, zone, nic.ID, &iaas.MonitorCondition{})
	require(status(err, 501), "no invented traffic")

	filter, err := filters.Create(ctx, zone, &iaas.PacketFilterCreateRequest{Name: "filter", Expression: []*iaas.PacketFilterExpression{
		{Protocol: types.Protocols.TCP, SourceNetwork: "192.168.10.0/24", DestinationPort: "22", Action: types.Actions.Allow},
		{Protocol: types.Protocols.IP, Action: types.Actions.Deny}}})
	require(err == nil && len(filter.Expression) == 2 && filter.ExpressionHash != "", "packet filter create")
	require(interfaces.ConnectToPacketFilter(ctx, zone, nic.ID, filter.ID) == nil, "packet filter connect")
	require(status(filters.Delete(ctx, zone, filter.ID), 409), "packet filter in use")
	changed, err := filters.Update(ctx, zone, filter.ID, &iaas.PacketFilterUpdateRequest{Name: "filter"}, filter.ExpressionHash)
	require(err == nil && len(changed.Expression) == 0, "packet filter update")
	_, err = filters.Update(ctx, zone, filter.ID, &iaas.PacketFilterUpdateRequest{Name: "late"}, filter.ExpressionHash)
	require(status(err, 409), "packet filter lost update")
	require(interfaces.DisconnectFromPacketFilter(ctx, zone, nic.ID) == nil && filters.Delete(ctx, zone, filter.ID) == nil, "packet filter delete")

	// Of many attempts for the same free place, exactly one gets it.
	disk, err := disks.Create(ctx, zone, &iaas.DiskCreateRequest{DiskPlanID: diskPlan.ID, SizeMB: diskPlan.Size[0].SizeMB, Name: "data", Tags: types.Tags{"db"}, IconID: icon.ID}, nil, 0)
	require(err == nil && disk.ServerID.IsEmpty() && disk.IconID == icon.ID, "disk with labels")
	var won, lost int
	var mu sync.Mutex
	var wait sync.WaitGroup
	for range 6 {
		wait.Go(func() {
			err := disks.ConnectToServer(ctx, zone, disk.ID, server.ID)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won++
			} else if status(err, 409) {
				lost++
			}
		})
	}
	wait.Wait()
	require(won == 1 && lost == 5, "one winner")
	disk, err = disks.Read(ctx, zone, disk.ID)
	require(err == nil && disk.ServerID == server.ID, "disk names its server")
	require(status(disks.Delete(ctx, zone, disk.ID), 409), "disk in use")
	require(status(icons.Delete(ctx, icon.ID), 409), "icon in use")
	require(disks.DisconnectFromServer(ctx, zone, disk.ID) == nil && disks.Delete(ctx, zone, disk.ID) == nil, "disk delete")

	bridge, err := bridges.Create(ctx, zone, &iaas.BridgeCreateRequest{Name: "bridge"})
	require(err == nil && switches.ConnectToBridge(ctx, zone, other.ID, bridge.ID) == nil, "bridge connect")
	require(status(switches.ConnectToBridge(ctx, zone, kept.ID, bridge.ID), 409) && status(bridges.Delete(ctx, zone, bridge.ID), 409), "bridge holds one switch of a zone")
	bridge, err = bridges.Read(ctx, zone, bridge.ID)
	require(err == nil && bridge.SwitchInZone != nil && bridge.SwitchInZone.ID == other.ID, "bridge read")
	require(switches.DisconnectFromBridge(ctx, zone, other.ID) == nil && bridges.Delete(ctx, zone, bridge.ID) == nil, "bridge delete")

	require(interfaces.DisconnectFromSwitch(ctx, zone, nic.ID) == nil && switches.Delete(ctx, zone, other.ID) == nil, "free switch delete")
	require(interfaces.Delete(ctx, zone, nic.ID) == nil && interfaces.Delete(ctx, zone, spare) == nil, "interface delete")
	_, err = interfaces.Read(ctx, zone, nic.ID)
	require(iaas.IsNotFoundError(err), "deleted interface")

	note, err := notes.Create(ctx, &iaas.NoteCreateRequest{Name: "note", Class: "shell", Content: "#!/bin/sh\necho ready\n"})
	require(err == nil && note.Content == "#!/bin/sh\necho ready\n" && note.Class == "shell", "note create")
	note, err = notes.Update(ctx, note.ID, &iaas.NoteUpdateRequest{Name: "note", Class: "shell", Content: "#!/bin/sh\n"})
	require(err == nil && note.Content == "#!/bin/sh\n" && notes.Delete(ctx, note.ID) == nil, "note update and delete")

	public, _, err := ed25519.GenerateKey(rand.Reader)
	require(err == nil, "key")
	var encoded []byte
	for _, part := range [][]byte{[]byte("ssh-ed25519"), public} {
		encoded = append(binary.BigEndian.AppendUint32(encoded, uint32(len(part))), part...)
	}
	fingerprint := strings.ReplaceAll(fmt.Sprintf("% x", md5.Sum(encoded)), " ", ":")
	key, err := keys.Create(ctx, &iaas.SSHKeyCreateRequest{Name: "key", PublicKey: "ssh-ed25519 " + base64.StdEncoding.EncodeToString(encoded)})
	require(err == nil && key.Fingerprint == fingerprint && keys.Delete(ctx, key.ID) == nil, "SSH key")
}

// networkAfterRestart reads what network left, from a new process on the same state, and removes it.
func networkAfterRestart(ctx context.Context, client *saclient.Client) {
	c := iaas.NewClientFromSaclient(client)
	switches, servers, icons := iaas.NewSwitchOp(c), iaas.NewServerOp(c), iaas.NewIconOp(c)
	kept, err := switches.Find(ctx, zone, named("kept-switch"))
	require(err == nil && kept.Total == 1 && kept.Switches[0].ServerCount == 1 && kept.Switches[0].DefaultRoute == "192.168.10.1", "saved switch")
	server, err := servers.Find(ctx, zone, named("kept-server"))
	require(err == nil && server.Total == 1 && len(server.Servers[0].Interfaces) == 2 && server.Servers[0].Interfaces[1].SwitchID == kept.Switches[0].ID, "saved connection")
	require(servers.Delete(ctx, zone, server.Servers[0].ID) == nil && switches.Delete(ctx, zone, kept.Switches[0].ID) == nil, "a deleted server frees its switch")
	require(icons.Delete(ctx, kept.Switches[0].IconID) == nil, "a deleted switch frees its icon")
	left, err := iaas.NewInterfaceOp(c).Find(ctx, zone, nil)
	require(err == nil && left.Total == 0, "a deleted server takes its interfaces")
}
