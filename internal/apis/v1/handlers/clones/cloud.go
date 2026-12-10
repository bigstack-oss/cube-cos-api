package clones

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/bigstack-oss/bigstack-dependency-go/pkg/openstack/v2"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/snapshots"
	"github.com/gophercloud/gophercloud/v2/openstack/blockstorage/v3/volumes"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/keypairs"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/volumeattach"
	"github.com/gophercloud/gophercloud/v2/openstack/image/v2/images"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/ports"
)

var errNotFound = errors.New("not found")

type server struct {
	id               string
	name             string
	status           string
	projectId        string
	flavorId         string
	imageId          string // empty when the server boots from a volume
	keyName          string
	availabilityZone string
	rootDeviceName   string
	fault            string
}

type attachment struct {
	volumeId            string
	device              string
	deleteOnTermination bool
}

type port struct {
	id             string
	networkId      string
	securityGroups []string
}

type image struct {
	status  string
	minDisk int
	size    int64
	// snapshots are the volume snapshots a volume-backed server's image
	// refers to, from its block_device_mapping property.
	snapshots []string
}

type snapshot struct {
	status    string
	volumeId  string
	projectId string
	size      int
}

type volumeSource struct {
	name       string
	snapshotId string
	imageId    string
	size       int
}

type serverSpec struct {
	name             string
	flavorId         string
	availabilityZone string
	keyName          string
	ports            []string
	disks            []bootDisk
}

type bootDisk struct {
	volumeId            string
	bootIndex           int
	deleteOnTermination bool
}

// cloud is what a clone does on OpenStack. The calls marked user act with the
// caller's token: they create resources, so OpenStack checks the caller's
// rights and quota. The others act with the API's admin sign-in: they read
// status and remove what the task recorded, and keep working after the
// caller's token expires.
type cloud interface {
	getServer(id string) (*server, error)            // user
	adminServer(id string) (*server, error)          // admin
	listAttachments(id string) ([]attachment, error) // user
	listPorts(serverId string) ([]port, error)       // user
	hasKeypair(name string) (bool, error)            // user
	flavorDisk(id string) (int, error)               // user

	createImage(serverId, name string) (string, error)                          // user
	createSnapshot(volumeId, name string) (string, error)                       // user
	findSnapshots(name string) ([]string, error)                                // user
	createVolume(source volumeSource) (string, error)                           // user
	createPort(networkId, name string, securityGroups []string) (string, error) // user
	createServer(spec serverSpec) (string, error)                               // user

	getImage(id string) (*image, error)       // admin
	getSnapshot(id string) (*snapshot, error) // admin
	volumeStatus(id string) (string, error)   // admin
	clearAddresses(portId string) error       // admin

	deleteServer(id string) error   // admin
	deletePort(id string) error     // admin
	deleteVolume(id string) error   // admin
	deleteSnapshot(id string) error // admin
	deleteImage(id string) error    // admin
}

type openstackCloud struct {
	ctx   context.Context
	user  *userClients
	admin *openstack.Helper
}

// callTimeout bounds each call, so a service that stops answering fails the
// clone instead of holding it.
const callTimeout = 2 * time.Minute

func (o *openstackCloud) withTimeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(o.ctx, callTimeout)
}

func notFound(err error) error {
	if gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		return errNotFound
	}

	return err
}

func toServer(s *servers.Server) *server {
	converted := &server{
		id:               s.ID,
		name:             s.Name,
		status:           s.Status,
		projectId:        s.TenantID,
		keyName:          s.KeyName,
		availabilityZone: s.AvailabilityZone,
		fault:            s.Fault.Message,
	}

	if id, ok := s.Flavor["id"].(string); ok {
		converted.flavorId = id
	}

	if id, ok := s.Image["id"].(string); ok {
		converted.imageId = id
	}

	if s.RootDeviceName != nil {
		converted.rootDeviceName = *s.RootDeviceName
	}

	return converted
}

func (o *openstackCloud) getServer(id string) (*server, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	s, err := servers.Get(ctx, o.user.compute, id).Extract()
	if err != nil {
		return nil, notFound(err)
	}

	return toServer(s), nil
}

// adminServer asks for microversion 2.3, the first to show admins the root
// device name.
func (o *openstackCloud) adminServer(id string) (*server, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	compute := *o.admin.Compute
	compute.Microversion = "2.3"

	s, err := servers.Get(ctx, &compute, id).Extract()
	if err != nil {
		return nil, notFound(err)
	}

	return toServer(s), nil
}

// listAttachments asks for microversion 2.79, the first to tell whether a
// volume is deleted with the server.
func (o *openstackCloud) listAttachments(id string) ([]attachment, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	compute := *o.user.compute
	compute.Microversion = "2.79"

	pages, err := volumeattach.List(&compute, id).AllPages(ctx)
	if err != nil {
		return nil, err
	}

	list, err := volumeattach.ExtractVolumeAttachments(pages)
	if err != nil {
		return nil, err
	}

	attachments := []attachment{}
	for _, a := range list {
		attachments = append(attachments, attachment{
			volumeId:            a.VolumeID,
			device:              a.Device,
			deleteOnTermination: a.DeleteOnTermination != nil && *a.DeleteOnTermination,
		})
	}

	return attachments, nil
}

func (o *openstackCloud) listPorts(serverId string) ([]port, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	pages, err := ports.List(o.user.network, ports.ListOpts{DeviceID: serverId}).AllPages(ctx)
	if err != nil {
		return nil, err
	}

	list, err := ports.ExtractPorts(pages)
	if err != nil {
		return nil, err
	}

	result := []port{}
	for _, p := range list {
		result = append(result, port{id: p.ID, networkId: p.NetworkID, securityGroups: p.SecurityGroups})
	}

	return result, nil
}

func (o *openstackCloud) hasKeypair(name string) (bool, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	_, err := keypairs.Get(ctx, o.user.compute, name, nil).Extract()
	if gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		return false, nil
	}

	return err == nil, err
}

func (o *openstackCloud) flavorDisk(id string) (int, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	flavor, err := flavors.Get(ctx, o.user.compute, id).Extract()
	if err != nil {
		return 0, err
	}

	return flavor.Disk, nil
}

func (o *openstackCloud) createImage(serverId, name string) (string, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	return servers.CreateImage(ctx, o.user.compute, serverId, servers.CreateImageOpts{Name: name}).ExtractImageID()
}

// createSnapshot forces the snapshot, since the volumes are attached.
func (o *openstackCloud) createSnapshot(volumeId, name string) (string, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	s, err := snapshots.Create(ctx, o.user.storage, snapshots.CreateOpts{VolumeID: volumeId, Name: name, Force: true}).Extract()
	if err != nil {
		return "", err
	}

	return s.ID, nil
}

// findSnapshots lists the snapshots of the caller's project with the name.
func (o *openstackCloud) findSnapshots(name string) ([]string, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	pages, err := snapshots.List(o.user.storage, snapshots.ListOpts{Name: name}).AllPages(ctx)
	if err != nil {
		return nil, err
	}

	list, err := snapshots.ExtractSnapshots(pages)
	if err != nil {
		return nil, err
	}

	ids := []string{}
	for _, s := range list {
		ids = append(ids, s.ID)
	}

	return ids, nil
}

func (o *openstackCloud) createVolume(source volumeSource) (string, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	opts := volumes.CreateOpts{
		Name:       source.name,
		Size:       source.size,
		SnapshotID: source.snapshotId,
		ImageID:    source.imageId,
	}

	v, err := volumes.Create(ctx, o.user.storage, opts, nil).Extract()
	if err != nil {
		return "", err
	}

	return v.ID, nil
}

func (o *openstackCloud) createPort(networkId, name string, securityGroups []string) (string, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	opts := ports.CreateOpts{NetworkID: networkId, Name: name}
	if securityGroups != nil {
		opts.SecurityGroups = &securityGroups
	}

	p, err := ports.Create(ctx, o.user.network, opts).Extract()
	if err != nil {
		return "", err
	}

	return p.ID, nil
}

func (o *openstackCloud) createServer(spec serverSpec) (string, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	networks := []servers.Network{}
	for _, p := range spec.ports {
		networks = append(networks, servers.Network{Port: p})
	}

	devices := []servers.BlockDevice{}
	for _, d := range spec.disks {
		devices = append(devices, servers.BlockDevice{
			SourceType:          servers.SourceVolume,
			DestinationType:     servers.DestinationVolume,
			UUID:                d.volumeId,
			BootIndex:           d.bootIndex,
			DeleteOnTermination: d.deleteOnTermination,
		})
	}

	opts := keypairs.CreateOptsExt{
		CreateOptsBuilder: servers.CreateOpts{
			Name:             spec.name,
			FlavorRef:        spec.flavorId,
			AvailabilityZone: spec.availabilityZone,
			Networks:         networks,
			BlockDevice:      devices,
		},
		KeyName: spec.keyName,
	}

	s, err := servers.Create(ctx, o.user.compute, opts, nil).Extract()
	if err != nil {
		return "", err
	}

	return s.ID, nil
}

// snapshotsOf reads the volume snapshots Nova lists in a volume-backed
// server's image.
func snapshotsOf(properties map[string]any) ([]string, error) {
	raw, ok := properties["block_device_mapping"].(string)
	if !ok {
		return nil, nil
	}

	mappings := []struct {
		SnapshotId string `json:"snapshot_id"`
	}{}
	err := json.Unmarshal([]byte(raw), &mappings)
	if err != nil {
		return nil, fmt.Errorf("cannot read the image's block_device_mapping(%v)", err)
	}

	ids := []string{}
	for _, m := range mappings {
		if m.SnapshotId != "" {
			ids = append(ids, m.SnapshotId)
		}
	}

	return ids, nil
}

func (o *openstackCloud) getImage(id string) (*image, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	i, err := images.Get(ctx, o.admin.Image, id).Extract()
	if err != nil {
		return nil, notFound(err)
	}

	ids, err := snapshotsOf(i.Properties)
	if err != nil {
		return nil, err
	}

	return &image{status: string(i.Status), minDisk: i.MinDiskGigabytes, size: i.SizeBytes, snapshots: ids}, nil
}

func (o *openstackCloud) getSnapshot(id string) (*snapshot, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	s, err := snapshots.Get(ctx, o.admin.Storage, id).Extract()
	if err != nil {
		return nil, notFound(err)
	}

	return &snapshot{status: s.Status, volumeId: s.VolumeID, projectId: s.ProjectID, size: s.Size}, nil
}

func (o *openstackCloud) volumeStatus(id string) (string, error) {
	ctx, cancel := o.withTimeout()
	defer cancel()

	v, err := volumes.Get(ctx, o.admin.Storage, id).Extract()
	if err != nil {
		return "", notFound(err)
	}

	return v.Status, nil
}

func (o *openstackCloud) clearAddresses(portId string) error {
	ctx, cancel := o.withTimeout()
	defer cancel()

	_, err := ports.Update(ctx, o.admin.Network, portId, ports.UpdateOpts{FixedIPs: []ports.IP{}}).Extract()
	return err
}

func (o *openstackCloud) deleteServer(id string) error {
	ctx, cancel := o.withTimeout()
	defer cancel()

	return notFound(servers.Delete(ctx, o.admin.Compute, id).ExtractErr())
}

func (o *openstackCloud) deletePort(id string) error {
	ctx, cancel := o.withTimeout()
	defer cancel()

	return notFound(ports.Delete(ctx, o.admin.Network, id).ExtractErr())
}

func (o *openstackCloud) deleteVolume(id string) error {
	ctx, cancel := o.withTimeout()
	defer cancel()

	return notFound(volumes.Delete(ctx, o.admin.Storage, id, nil).ExtractErr())
}

func (o *openstackCloud) deleteSnapshot(id string) error {
	ctx, cancel := o.withTimeout()
	defer cancel()

	return notFound(snapshots.Delete(ctx, o.admin.Storage, id).ExtractErr())
}

func (o *openstackCloud) deleteImage(id string) error {
	ctx, cancel := o.withTimeout()
	defer cancel()

	return notFound(images.Delete(ctx, o.admin.Image, id).ExtractErr())
}
