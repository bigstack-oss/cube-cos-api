package clones

import (
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/bigstack-oss/cube-cos-api/internal/definition/v1/clones"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/stretchr/testify/require"
)

// openstackError is the error gophercloud returns for an OpenStack refusal.
// The envelope keys are the ones Nova and Cinder use for their faults.
func openstackError(code int, kind, message string) error {
	body, _ := json.Marshal(map[string]any{kind: map[string]any{"code": code, "message": message}})
	return gophercloud.ErrUnexpectedResponseCode{Actual: code, Body: body}
}

// Refusals as a CubeCOS Epoxy node gave them (bigstack-oss/cubecos#2316).
var (
	// Nova snapshot of a running volume-backed server without a guest agent.
	quiesceRefused = openstackError(409, "conflictingRequest",
		"Failed to quiesce instance: Error from libvirt while quiescing instance-00000004: [Error Code 86] Guest agent is not responding: QEMU guest agent is not connected")
	// Snapshot quota at its use.
	snapshotQuotaNova   = openstackError(403, "forbidden", "Quota exceeded for resources: snapshots")
	snapshotQuotaCinder = openstackError(413, "overLimit", "SnapshotLimitExceeded: Maximum number of snapshots allowed (1) exceeded")
	// Volume quota at its use.
	volumeQuota = openstackError(413, "overLimit", "VolumeLimitExceeded: Maximum number of volumes allowed (10) exceeded for quota 'volumes'.")
)

type fakeCloud struct {
	mu sync.Mutex

	source      server
	rootDevice  string
	attachments []attachment
	ports       []port
	keypairs    []string
	rootDisk    int

	// fail makes a call fail, by call name, e.g. "createImage".
	fail map[string]error
	// failOnNth makes the nth call (1-based) of a name fail.
	failOnNth map[string]int
	// bootStatus is what the clone server turns into after booting.
	bootStatus string

	calls []string
	seq   int

	images    map[string]*image
	snapshots map[string]*snapshot
	volumes   map[string]string
	servers   map[string]string
	portIds   []string
	cleared   []string
	deleted   []string
	created   map[string][]string
	specs     []serverSpec
	sources   []volumeSource
	polled    map[string]int
	// snapshotOf keeps each snapshot's volume after the snapshot is deleted.
	snapshotOf map[string]string
	// snapshotNames are the snapshot names, as findSnapshots matches them.
	snapshotNames map[string]string
	// foreignSnapshot is a snapshot of another project that createImage's
	// image names, as an owner who edits block_device_mapping could.
	foreignSnapshot bool
	// novaFailsAfter makes createImage fail after Nova snapshotted that many
	// volumes, as Nova does when a later snapshot is refused.
	novaFailsAfter int
	novaFailure    error
}

func newFakeCloud() *fakeCloud {
	return &fakeCloud{
		source: server{
			id: "src", name: "web", status: "ACTIVE", projectId: "p-alpha",
			flavorId: "f-1", keyName: "alice-key", availabilityZone: "nova",
		},
		rootDevice: "/dev/sda",
		attachments: []attachment{
			{volumeId: "v-data", device: "/dev/sdb"},
			{volumeId: "v-root", device: "/dev/sda", deleteOnTermination: true},
		},
		ports: []port{
			{id: "p-1", networkId: "n-1", securityGroups: []string{"sg-a", "sg-b"}},
			{id: "p-2", networkId: "n-2", securityGroups: []string{"sg-b", "sg-c"}},
		},
		keypairs:      []string{"alice-key"},
		fail:          map[string]error{},
		failOnNth:     map[string]int{},
		bootStatus:    "ACTIVE",
		images:        map[string]*image{},
		snapshots:     map[string]*snapshot{},
		volumes:       map[string]string{},
		servers:       map[string]string{},
		created:       map[string][]string{},
		polled:        map[string]int{},
		snapshotOf:    map[string]string{},
		snapshotNames: map[string]string{},
	}
}

func (c *fakeCloud) call(name string) error {
	c.calls = append(c.calls, name)
	count := countCalls(c, name)

	if nth, ok := c.failOnNth[name]; ok && nth == count {
		return c.fail[name]
	}
	if _, ok := c.failOnNth[name]; ok {
		return nil
	}

	return c.fail[name]
}

func (c *fakeCloud) newId(kind string) string {
	c.seq++
	id := fmt.Sprintf("%s-%d", kind, c.seq)
	c.created[kind] = append(c.created[kind], id)
	return id
}

// settle answers "creating" on the first poll of an id, then the final status.
func (c *fakeCloud) settle(id, creating, final string) string {
	c.polled[id]++
	if c.polled[id] == 1 {
		return creating
	}

	return final
}

func (c *fakeCloud) getServer(id string) (*server, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("getServer"); err != nil {
		return nil, err
	}

	s := c.source
	return &s, nil
}

func (c *fakeCloud) adminServer(id string) (*server, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("adminServer"); err != nil {
		return nil, err
	}

	if id == c.source.id {
		s := c.source
		s.rootDeviceName = c.rootDevice
		return &s, nil
	}

	status, found := c.servers[id]
	if !found {
		return nil, errNotFound
	}

	return &server{id: id, status: c.settle(id, "BUILD", status), fault: "No valid host was found."}, nil
}

func (c *fakeCloud) listAttachments(id string) ([]attachment, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("listAttachments"); err != nil {
		return nil, err
	}

	return slices.Clone(c.attachments), nil
}

func (c *fakeCloud) listPorts(serverId string) ([]port, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.ports), c.call("listPorts")
}

func (c *fakeCloud) hasKeypair(name string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.keypairs, name), c.call("hasKeypair")
}

func (c *fakeCloud) flavorDisk(id string) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rootDisk, c.call("flavorDisk")
}

// createImage snapshots every volume of a volume-backed server, as Nova does,
// naming each "snapshot for <image name>".
func (c *fakeCloud) createImage(serverId, name string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("createImage"); err != nil {
		return "", err
	}

	img := &image{status: "active", minDisk: 3, size: 2*gib + 1}
	if c.source.imageId == "" {
		for i, a := range c.attachments {
			if c.novaFailure != nil && i == c.novaFailsAfter {
				return "", c.novaFailure
			}

			id := c.newId("snapshot")
			c.snapshots[id] = &snapshot{status: "available", volumeId: a.volumeId, projectId: "p-alpha", size: 10}
			c.snapshotOf[id] = a.volumeId
			c.snapshotNames[id] = "snapshot for " + name
			img.snapshots = append(img.snapshots, id)
		}
	}

	if c.foreignSnapshot {
		c.snapshots["snap-foreign"] = &snapshot{status: "available", volumeId: "v-other", projectId: "p-beta", size: 10}
		img.snapshots = append(img.snapshots, "snap-foreign")
	}

	id := c.newId("image")
	c.images[id] = img
	return id, nil
}

func (c *fakeCloud) createSnapshot(volumeId, name string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("createSnapshot"); err != nil {
		return "", err
	}

	id := c.newId("snapshot")
	c.snapshots[id] = &snapshot{status: "available", volumeId: volumeId, projectId: "p-alpha", size: 20}
	c.snapshotOf[id] = volumeId
	c.snapshotNames[id] = name
	return id, nil
}

func (c *fakeCloud) findSnapshots(name string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("findSnapshots"); err != nil {
		return nil, err
	}

	ids := []string{}
	for _, id := range c.created["snapshot"] {
		if _, found := c.snapshots[id]; found && c.snapshotNames[id] == name {
			ids = append(ids, id)
		}
	}

	return ids, nil
}

func (c *fakeCloud) createVolume(source volumeSource) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("createVolume"); err != nil {
		return "", err
	}

	id := c.newId("volume")
	c.volumes[id] = "available"
	c.sources = append(c.sources, source)
	return id, nil
}

func (c *fakeCloud) createPort(networkId, name string, securityGroups []string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("createPort"); err != nil {
		return "", err
	}

	id := c.newId("port")
	groups := "default"
	if securityGroups != nil {
		groups = fmt.Sprint(securityGroups)
	}
	c.portIds = append(c.portIds, fmt.Sprintf("%s:%s:%s", id, networkId, groups))
	return id, nil
}

func (c *fakeCloud) createServer(spec serverSpec) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("createServer"); err != nil {
		return "", err
	}

	id := c.newId("server")
	c.servers[id] = c.bootStatus
	c.specs = append(c.specs, spec)
	return id, nil
}

func (c *fakeCloud) getImage(id string) (*image, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("getImage"); err != nil {
		return nil, err
	}

	img, found := c.images[id]
	if !found {
		return nil, errNotFound
	}

	copied := *img
	copied.status = c.settle(id, "queued", img.status)
	return &copied, nil
}

func (c *fakeCloud) getSnapshot(id string) (*snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("getSnapshot"); err != nil {
		return nil, err
	}

	s, found := c.snapshots[id]
	if !found {
		return nil, errNotFound
	}

	copied := *s
	copied.status = c.settle(id, "creating", s.status)
	return &copied, nil
}

func (c *fakeCloud) volumeStatus(id string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("volumeStatus"); err != nil {
		return "", err
	}

	status, found := c.volumes[id]
	if !found {
		return "", errNotFound
	}

	return c.settle(id, "creating", status), nil
}

func (c *fakeCloud) clearAddresses(portId string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.call("clearAddresses"); err != nil {
		return err
	}

	c.cleared = append(c.cleared, portId)
	return nil
}

func (c *fakeCloud) remove(kind, id string) error {
	if err := c.call("delete" + kind); err != nil {
		return err
	}

	c.deleted = append(c.deleted, id)
	delete(c.servers, id)
	delete(c.volumes, id)
	delete(c.snapshots, id)
	delete(c.images, id)
	return nil
}

func (c *fakeCloud) deleteServer(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remove("Server", id)
}

func (c *fakeCloud) deletePort(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remove("Port", id)
}

func (c *fakeCloud) deleteVolume(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remove("Volume", id)
}

func (c *fakeCloud) deleteSnapshot(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remove("Snapshot", id)
}

func (c *fakeCloud) deleteImage(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remove("Image", id)
}

type memoryStore struct {
	mu    sync.Mutex
	tasks map[string]clones.Task
	steps []clones.Step
}

func newMemoryStore() *memoryStore {
	return &memoryStore{tasks: map[string]clones.Task{}}
}

func (s *memoryStore) save(task *clones.Task) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := *task
	copied.Created.Images = slices.Clone(task.Created.Images)
	copied.Created.Snapshots = slices.Clone(task.Created.Snapshots)
	copied.Created.Volumes = slices.Clone(task.Created.Volumes)
	copied.Created.Ports = slices.Clone(task.Created.Ports)
	s.tasks[task.Id] = copied
	if len(s.steps) == 0 || s.steps[len(s.steps)-1] != task.Step {
		s.steps = append(s.steps, task.Step)
	}

	return nil
}

func (s *memoryStore) get(id string) (*clones.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	task, found := s.tasks[id]
	if !found {
		return nil, errNotFound
	}

	return &task, nil
}

func runFlow(t *testing.T, c *fakeCloud) (*clones.Task, *memoryStore) {
	t.Helper()
	return runFlowOn(t, c, []string{"n-2", "n-1"})
}

func runFlowOn(t *testing.T, c *fakeCloud, networks []string) (*clones.Task, *memoryStore) {
	t.Helper()
	s := newMemoryStore()
	task := &clones.Task{
		Id: "task-1", SourceServerId: c.source.id, Name: "web-clone",
		Networks: networks, ProjectId: "p-alpha",
		State: clones.Processing, Step: clones.Accepted,
	}
	source := c.source
	f := newFlow(task, &source, c, s, "test")
	f.sleep = func(time.Duration) {}
	f.run()

	saved, err := s.get(task.Id)
	require.NoError(t, err)
	return saved, s
}

func requireNothingLeft(t *testing.T, c *fakeCloud) {
	t.Helper()
	for kind, ids := range c.created {
		for _, id := range ids {
			require.Contains(t, c.deleted, id, "%s %s is left", kind, id)
		}
	}
}

func TestCloneVolumeBackedServerWithNovaSnapshot(t *testing.T) {
	c := newFakeCloud()
	task, s := runFlow(t, c)

	require.Equal(t, clones.Succeeded, task.State, task.Error)
	require.Equal(t, clones.Done, task.Step)
	require.Empty(t, task.Error)
	require.Empty(t, task.CleanupError)
	require.Equal(t, []clones.Step{
		clones.Snapshotting, clones.CreatingVolumes, clones.CreatingPorts,
		clones.Booting, clones.RemovingAddresses, clones.RemovingTemporaries, clones.Done,
	}, s.steps)

	require.NotContains(t, c.calls, "createSnapshot")
	require.Equal(t, []volumeSource{
		{name: "web-clone-root", snapshotId: "snapshot-2", size: 10},
		{name: "web-clone-data-1", snapshotId: "snapshot-1", size: 10},
	}, c.sources)

	require.Len(t, c.specs, 1)
	spec := c.specs[0]
	require.Equal(t, "web-clone", spec.name)
	require.Equal(t, "f-1", spec.flavorId)
	require.Equal(t, "nova", spec.availabilityZone)
	require.Equal(t, "alice-key", spec.keyName)
	require.Equal(t, []bootDisk{
		{volumeId: "volume-4", bootIndex: 0, deleteOnTermination: true},
		{volumeId: "volume-5", bootIndex: -1},
	}, spec.disks)

	// One port per chosen network, in the chosen order, with the source's
	// security groups; every port loses its address.
	require.Equal(t, []string{"port-6:n-2:[sg-b sg-c]", "port-7:n-1:[sg-a sg-b]"}, c.portIds)
	require.Equal(t, spec.ports, c.cleared)

	// The temporaries go; the clone's volumes, ports and server stay.
	require.ElementsMatch(t, []string{"snapshot-1", "snapshot-2", "image-3"}, c.deleted)
	require.Equal(t, "server-8", task.ServerId)
}

func TestCloneFallsBackToVolumeSnapshotsWhenTheGuestCannotQuiesce(t *testing.T) {
	c := newFakeCloud()
	c.fail["createImage"] = quiesceRefused
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Succeeded, task.State, task.Error)
	require.Equal(t, 2, countCalls(c, "createSnapshot"))
	require.Equal(t, []volumeSource{
		{name: "web-clone-root", snapshotId: "snapshot-1", size: 20},
		{name: "web-clone-data-1", snapshotId: "snapshot-2", size: 20},
	}, c.sources)
	require.ElementsMatch(t, []string{"snapshot-1", "snapshot-2"}, c.deleted)
}

func TestCloneFallsBackOnEveryQuiesceRefusal(t *testing.T) {
	// exception.py InstanceAgentNotEnabled / QemuGuestAgentNotEnabled /
	// InstanceQuiesceNotSupported, which Nova answers with 400.
	for _, message := range []string{
		"Guest agent is not enabled for the instance",
		"QEMU guest agent is not enabled",
		"Quiescing is not supported in instance src",
	} {
		c := newFakeCloud()
		c.fail["createImage"] = openstackError(400, "badRequest", message)
		task, _ := runFlow(t, c)

		require.Equal(t, clones.Succeeded, task.State, message)
		require.Equal(t, 2, countCalls(c, "createSnapshot"), message)
	}
}

func TestCloneDoesNotFallBackOnOtherConflicts(t *testing.T) {
	c := newFakeCloud()
	c.fail["createImage"] = openstackError(409, "conflictingRequest",
		"Cannot 'createImage' instance src while it is in task_state image_snapshot")
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Equal(t, clones.Snapshotting, task.Step)
	require.NotContains(t, c.calls, "createSnapshot")
}

func TestCloneImageBackedServer(t *testing.T) {
	c := newFakeCloud()
	c.source.imageId = "img-cirros"
	c.attachments = []attachment{{volumeId: "v-data", device: "/dev/vdb"}}
	c.rootDisk = 5
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Succeeded, task.State, task.Error)
	require.Equal(t, []volumeSource{
		{name: "web-clone-root", imageId: "image-1", size: 5},
		{name: "web-clone-data-1", snapshotId: "snapshot-2", size: 20},
	}, c.sources)
	require.Equal(t, []bootDisk{
		{volumeId: "volume-3", bootIndex: 0, deleteOnTermination: true},
		{volumeId: "volume-4", bootIndex: -1},
	}, c.specs[0].disks)
	require.ElementsMatch(t, []string{"image-1", "snapshot-2"}, c.deleted)
}

func TestImageBackedRootSizeFallsBackToTheImage(t *testing.T) {
	c := newFakeCloud()
	f := newFlow(&clones.Task{}, &c.source, c, newMemoryStore(), "test")

	size, err := f.rootSize(&image{minDisk: 3, size: 2*gib + 1})
	require.NoError(t, err)
	require.Equal(t, 3, size)

	size, err = f.rootSize(&image{size: 2*gib + 1})
	require.NoError(t, err)
	require.Equal(t, 3, size)
}

func TestCloneKeepsDataVolumeOrder(t *testing.T) {
	c := newFakeCloud()
	c.attachments = []attachment{
		{volumeId: "v-d10", device: "/dev/sdaa"},
		{volumeId: "v-d3", device: "/dev/sdd"},
		{volumeId: "v-root", device: "/dev/sda"},
		{volumeId: "v-d1", device: "/dev/sdb"},
	}
	c.fail["createImage"] = quiesceRefused
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Succeeded, task.State, task.Error)
	snapshotted := []string{}
	for _, source := range c.sources {
		snapshotted = append(snapshotted, c.snapshotOf[source.snapshotId])
	}
	require.Equal(t, []string{"v-root", "v-d1", "v-d3", "v-d10"}, snapshotted)
}

func TestCloneOmitsAKeyPairTheCallerDoesNotHold(t *testing.T) {
	c := newFakeCloud()
	c.keypairs = nil
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Succeeded, task.State, task.Error)
	require.Empty(t, c.specs[0].keyName)
}

func TestCloneKeepsEachNetworksSecurityGroups(t *testing.T) {
	c := newFakeCloud()
	c.ports = []port{
		{id: "p-1", networkId: "n-1", securityGroups: []string{"sg-a"}},
		{id: "p-2", networkId: "n-2", securityGroups: []string{"sg-b"}},
		{id: "p-3", networkId: "n-1", securityGroups: []string{"sg-c", "sg-a"}},
		{id: "p-4", networkId: "n-4", securityGroups: []string{}},
	}
	task, _ := runFlowOn(t, c, []string{"n-1", "n-2", "n-3", "n-4"})

	require.Equal(t, clones.Succeeded, task.State, task.Error)
	require.Equal(t, []string{
		"port-6:n-1:[sg-a sg-c]",
		"port-7:n-2:[sg-b]",
		"port-8:n-3:default",
		"port-9:n-4:[]",
	}, c.portIds)
}

func TestCloneOfServerWithoutPortsUsesTheDefaultSecurityGroup(t *testing.T) {
	c := newFakeCloud()
	c.ports = nil
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Succeeded, task.State, task.Error)
	require.Equal(t, []string{"port-6:n-2:default", "port-7:n-1:default"}, c.portIds)
}

func TestCloneFailsWithNovasQuotaMessageAndLeavesNothing(t *testing.T) {
	c := newFakeCloud()
	c.fail["createImage"] = snapshotQuotaNova
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Equal(t, clones.Snapshotting, task.Step)
	require.Equal(t, "Quota exceeded for resources: snapshots", task.Error)
	require.Empty(t, task.CleanupError)
	require.Empty(t, c.created)
}

func TestCloneFailsWithCindersSnapshotQuotaAndRemovesTheFirstSnapshot(t *testing.T) {
	c := newFakeCloud()
	c.fail["createImage"] = quiesceRefused
	c.fail["createSnapshot"] = snapshotQuotaCinder
	c.failOnNth["createSnapshot"] = 2
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Contains(t, task.Error, "SnapshotLimitExceeded")
	require.Equal(t, []string{"snapshot-1"}, c.created["snapshot"])
	requireNothingLeft(t, c)
}

func TestCloneNeverRecordsASnapshotTheImageNamesFromElsewhere(t *testing.T) {
	c := newFakeCloud()
	c.foreignSnapshot = true
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Contains(t, task.Error, "snapshot snap-foreign in the image of server src is not a snapshot of its volumes")
	require.NotContains(t, c.deleted, "snap-foreign")
	requireNothingLeft(t, c)
}

func TestCloneRemovesTheSnapshotsNovaLeftWhenItsSnapshotFails(t *testing.T) {
	// compute/api.py snapshot_volume_backed snapshots the volumes one by one
	// and deletes none of them when a later one fails.
	c := newFakeCloud()
	c.novaFailsAfter = 1
	c.novaFailure = snapshotQuotaCinder
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Contains(t, task.Error, "SnapshotLimitExceeded")
	require.Equal(t, []string{"snapshot-1"}, c.created["snapshot"])
	requireNothingLeft(t, c)
}

func TestCloneRemovesTheImagesSnapshotsWhenTheImageCannotBeRead(t *testing.T) {
	c := newFakeCloud()
	c.fail["getImage"] = openstackError(503, "error", "glance is down")
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Len(t, c.created["snapshot"], 2)
	require.ElementsMatch(t, []string{"snapshot-1", "snapshot-2"}, c.deleted[:2])
}

func TestTemporaryNamesKeepTwoClonesOfTheSameNameApart(t *testing.T) {
	c := newFakeCloud()
	a := newFlow(&clones.Task{Id: "3f0e9a52-8b1c", Name: "web-clone"}, &c.source, c, newMemoryStore(), "test")
	b := newFlow(&clones.Task{Id: "77aa01cd-1234", Name: "web-clone"}, &c.source, c, newMemoryStore(), "test")

	require.Equal(t, "web-clone-clone-3f0e9a52", a.temporaryName())
	require.NotEqual(t, a.temporaryName(), b.temporaryName())
}

func TestCloneFailingAtVolumesRemovesSnapshotsAndImage(t *testing.T) {
	c := newFakeCloud()
	c.fail["createVolume"] = volumeQuota
	c.failOnNth["createVolume"] = 2
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Equal(t, clones.CreatingVolumes, task.Step)
	require.Contains(t, task.Error, "quota 'volumes'")
	require.Empty(t, task.CleanupError)
	requireNothingLeft(t, c)
}

func TestCloneFailingToBootRemovesEverythingNewestFirst(t *testing.T) {
	c := newFakeCloud()
	c.bootStatus = "ERROR"
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Equal(t, clones.Booting, task.Step)
	require.Contains(t, task.Error, "No valid host was found.")
	require.Empty(t, task.ServerId)
	requireNothingLeft(t, c)
	require.Equal(t, []string{"server-8", "port-7", "port-6", "volume-5", "volume-4", "snapshot-2", "snapshot-1", "image-3"}, c.deleted)
}

func TestCloneReportsWhatItCannotRemove(t *testing.T) {
	c := newFakeCloud()
	c.fail["createPort"] = openstackError(409, "NeutronError", "No more IP addresses available on network n-2.")
	c.fail["deleteSnapshot"] = openstackError(400, "badRequest", "Invalid snapshot: busy")
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Failed, task.State)
	require.Equal(t, "No more IP addresses available on network n-2.", task.Error)
	require.Contains(t, task.CleanupError, "snapshot snapshot-2(Invalid snapshot: busy)")
	require.Contains(t, task.CleanupError, "snapshot snapshot-1(Invalid snapshot: busy)")
	require.Contains(t, c.deleted, "volume-4")
	require.Contains(t, c.deleted, "image-3")
}

func TestCloneThatSucceedsReportsATemporaryItCannotRemove(t *testing.T) {
	c := newFakeCloud()
	c.fail["deleteImage"] = openstackError(409, "conflict", "Image is in use")
	task, _ := runFlow(t, c)

	require.Equal(t, clones.Succeeded, task.State)
	require.Equal(t, "cannot remove image image-3(Image is in use)", task.CleanupError)
}

func TestCloneRecoversFromAPanic(t *testing.T) {
	c := newFakeCloud()
	c.attachments = nil
	c.source.imageId = "img-cirros"
	c.rootDisk = 1
	// The second save panics, after the temporary image is recorded.
	s := &panickyStore{memoryStore: newMemoryStore()}
	task := &clones.Task{Id: "task-1", Name: "web-clone", Networks: []string{"n-1"}, State: clones.Processing}
	f := newFlow(task, &c.source, c, s, "test")
	f.sleep = func(time.Duration) {}
	f.run()

	saved, err := s.get(task.Id)
	require.NoError(t, err)
	require.Equal(t, clones.Failed, saved.State)
	require.Contains(t, saved.Error, "stopped unexpectedly")
	requireNothingLeft(t, c)
}

type panickyStore struct {
	*memoryStore
	saves int
}

func (s *panickyStore) save(task *clones.Task) error {
	s.saves++
	if s.saves == 2 {
		panic("boom")
	}

	return s.memoryStore.save(task)
}

func TestWaitGivesUpAfterTheTimeout(t *testing.T) {
	c := newFakeCloud()
	f := newFlow(&clones.Task{}, &c.source, c, newMemoryStore(), "test")
	now := time.Unix(0, 0)
	f.now = func() time.Time { return now }
	f.sleep = func(d time.Duration) { now = now.Add(d) }

	err := f.waitFor("volume v", time.Minute, func() (bool, error) { return false, nil })
	require.ErrorContains(t, err, "volume v is not ready after 1m0s")
}

func countCalls(c *fakeCloud, name string) int {
	count := 0
	for _, call := range c.calls {
		if call == name {
			count++
		}
	}

	return count
}
